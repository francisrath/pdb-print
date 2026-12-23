// Package remotemessenger is a client for the Remote Messenger wire protocol v1
// (github.com/francisrath/remote-messenger-bundle, README "Wire protocol"): a Symfony application queues
// Messenger messages for this client, which registers, fetches, acknowledges, rejects and replies over
// HTTPS. The package knows the protocol only, nothing about Part-DB or printing. It covers what
// pdb-print uses: sending messages to the application and unregistering are left out until something needs them.
package remotemessenger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Version is the protocol version this client speaks.
const Version = "1"

// Header carries the protocol version on every request and answer.
const Header = "Remote-Messenger-Protocol"

const problemPrefix = "urn:remote-messenger:error:"

// Problem types from the protocol's status code table (without the urn prefix).
const (
	UnsupportedProtocol = "unsupported-protocol"
	ClientNotFound      = "client-not-found"
	MessageNotFound     = "message-not-found"
	ClientNotApproved   = "client-not-approved"
)

// ErrNoEndpoint means the server has no Remote Messenger endpoints at the base URL: a 404 that isn't a
// protocol problem (an application without the bundle, or a proxy while it restarts).
var ErrNoEndpoint = errors.New("no Remote Messenger endpoint")

// Client talks to one application. Request builds an authenticated request for an absolute URL path
// (the application's authentication is not part of the protocol); HTTP sends it.
type Client struct {
	Path    string // the endpoints' prefix, e.g. /remote-messenger (the version is in the header)
	UUID    string // this client's identity, generated once and kept
	Request func(ctx context.Context, method, path string, body io.Reader) (*http.Request, error)
	HTTP    *http.Client
}

// Software names the client program.
type Software struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Registration is the body of PUT /clients/{uuid}.
type Registration struct {
	Name         string   `json:"name"`
	Software     Software `json:"software"`
	Capabilities []string `json:"capabilities"`
	Metadata     any      `json:"metadata,omitempty"`
}

// Registered is the server's answer to a registration.
type Registered struct {
	Client struct {
		UUID     string `json:"uuid"`
		Approved bool   `json:"approved"`
	} `json:"client"`
	Fetch struct {
		LongPollMaxSeconds       int `json:"long_poll_max_seconds"`
		SuggestedIntervalSeconds int `json:"suggested_interval_seconds"`
		MaxMessages              int `json:"max_messages"`
		RedeliverAfterSeconds    int `json:"redeliver_after_seconds"`
	} `json:"fetch"`
	HeartbeatSeconds int `json:"heartbeat_seconds"`
}

// Message is one delivery from a fetch.
type Message struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Body      json.RawMessage `json:"body"`
	CreatedAt time.Time       `json:"created_at"`
	ExpiresAt *time.Time      `json:"expires_at"`
	Attempt   int             `json:"attempt"` // how often it was delivered, this time included
	ReplyTo   *string         `json:"reply_to"`
}

// Expired: the message expired before now.
func (m Message) Expired(now time.Time) bool { return m.ExpiresAt != nil && !now.Before(*m.ExpiresAt) }

// Error is an answer other than 2xx.
type Error struct {
	Status     int
	Type       string        // problem type without the urn prefix; "" if the answer wasn't a protocol problem
	Detail     string        // the problem's detail or title, or the start of a body that isn't one
	RetryAfter time.Duration // from a Retry-After header (seconds or an HTTP date); 0 if none or past
}

func (e *Error) Error() string {
	s := fmt.Sprintf("HTTP %d", e.Status)
	if e.Type != "" {
		s += " " + e.Type
	}
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	return s
}

// IsProblem reports whether err is a protocol problem of the given type.
func IsProblem(err error, typ string) bool {
	var e *Error
	return errors.As(err, &e) && e.Type == typ
}

// StatusOf is err's HTTP status, or 0 if err isn't an answer from the server.
func StatusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// Register registers this client or updates it; it also counts as a heartbeat.
func (c *Client) Register(ctx context.Context, r Registration) (*Registered, error) {
	var out Registered
	if err := c.call(ctx, http.MethodPut, "", r, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MaxHolding is the most ids the server takes in a fetch's holding.
const MaxHolding = 1000

// Fetch returns pending messages, waiting up to wait (whole seconds) for one to arrive. holding are the ids
// of the messages this client hasn't answered yet: the server keeps them reserved and delivers every other
// one it gave this client again at once, so make one such fetch at a time. An empty list means none (after a
// restart, say); nil leaves the reservations as they are.
func (c *Client) Fetch(ctx context.Context, wait time.Duration, maxMessages int, holding []string) ([]Message, error) {
	body := struct {
		WaitSeconds int      `json:"wait_seconds"`
		MaxMessages int      `json:"max_messages,omitempty"`
		Holding     []string `json:"holding,omitzero"`
	}{int(wait / time.Second), maxMessages, holding}
	var out struct {
		Messages []Message `json:"messages"`
	}
	if err := c.call(ctx, http.MethodPost, "/fetch", body, &out); err != nil {
		return nil, err
	}
	return out.Messages, nil
}

// Ack acknowledges a message with an optional result (nil for none). Acknowledging a message that is
// already gone succeeds.
func (c *Client) Ack(ctx context.Context, id string, result any) error {
	body := struct {
		Result any `json:"result,omitempty"`
	}{result}
	return c.call(ctx, http.MethodPost, "/messages/"+url.PathEscape(id)+"/ack", body, nil)
}

// Reject rejects a message; retry asks the server to deliver it again later (with
// the same id). A message that is already finished answers a message-not-found problem.
func (c *Client) Reject(ctx context.Context, id, reason string, retry bool) error {
	body := struct {
		Reason string `json:"reason,omitempty"`
		Retry  bool   `json:"retry"`
	}{reason, retry}
	return c.call(ctx, http.MethodPost, "/messages/"+url.PathEscape(id)+"/reject", body, nil)
}

// Extend keeps a message reserved for another redelivery interval.
func (c *Client) Extend(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodPost, "/messages/"+url.PathEscape(id)+"/extend", nil, nil)
}

// Available reports whether the server has the endpoints, without registering: GET on the register
// route (PUT and DELETE only) answers 405 where the route exists and 404 where it doesn't.
func (c *Client) Available(ctx context.Context) (bool, error) {
	err := c.call(ctx, http.MethodGet, "", nil, nil)
	switch status := StatusOf(err); {
	case status == http.StatusMethodNotAllowed:
		return true, nil
	case errors.Is(err, ErrNoEndpoint):
		return false, nil
	case err == nil:
		return false, errors.New("unexpected success of GET on the register endpoint")
	}
	return false, err
}

// maxAnswer bounds answers: a fetch returns at most 100 messages with bodies of at most the server's
// max_body_bytes (64 KiB by default) each.
const maxAnswer = 8 << 20

// call sends in as JSON (if not nil) to the client's path plus sub and decodes a 2xx answer into out
// (if not nil).
func (c *Client) call(ctx context.Context, method, sub string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	path := strings.TrimRight(c.Path, "/") + "/clients/" + url.PathEscape(c.UUID) + sub
	req, err := c.Request(ctx, method, path, body)
	if err != nil {
		return err
	}
	req.Header.Set(Header, Version)
	req.Header.Set("Accept", "application/json, application/problem+json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return answerError(resp, data)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("invalid answer to %s %s: %w", method, path, err)
	}
	return nil
}

func answerError(resp *http.Response, data []byte) error {
	e := &Error{Status: resp.StatusCode}
	ra := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if s, err := strconv.Atoi(ra); err == nil && s > 0 {
		e.RetryAfter = time.Duration(s) * time.Second
	} else if t, err := http.ParseTime(ra); err == nil && time.Until(t) > 0 {
		e.RetryAfter = time.Until(t)
	}
	var p struct {
		Type   string `json:"type"`
		Title  string `json:"title"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(data, &p) == nil && strings.HasPrefix(p.Type, problemPrefix) {
		e.Type = strings.TrimPrefix(p.Type, problemPrefix)
		e.Detail = p.Detail
		if e.Detail == "" {
			e.Detail = p.Title
		}
		return e
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w (HTTP 404)", ErrNoEndpoint)
	}
	e.Detail = strings.TrimSpace(string(data))
	if json.Unmarshal(data, &p) == nil && (p.Detail != "" || p.Title != "") {
		e.Detail = p.Detail // a problem from the application or its firewall, e.g. a 401
		if e.Detail == "" {
			e.Detail = p.Title
		}
	}
	if len(e.Detail) > 200 {
		e.Detail = e.Detail[:200] + "…"
	}
	return e
}
