package partdb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/francisrath/pdb-print/internal/remotemessenger"
)

// RemoteMessengerPath is where Part-DB serves the Remote Messenger endpoints (the bundle's routes
// imported with the /remote-messenger prefix its README uses).
const RemoteMessengerPath = "/remote-messenger/v1"

// PrintLabelsType is the wire name of Part-DB's print message.
const PrintLabelsType = "print_labels"

// RemoteMessenger is a Remote Messenger client for this Part-DB with the given client UUID; it
// authenticates with the API token like every other call.
func (c *Client) RemoteMessenger(uuid string) *remotemessenger.Client {
	return &remotemessenger.Client{Path: RemoteMessengerPath, UUID: uuid, Request: c.request, HTTP: c.HTTP}
}

// HasRemoteMessenger reports whether this Part-DB can send print jobs to agents (has the Remote
// Messenger endpoints), without registering a client.
func (c *Client) HasRemoteMessenger(ctx context.Context) (bool, error) {
	return c.RemoteMessenger("00000000-0000-4000-8000-000000000000").Available(ctx)
}

// AgentPrinter is what Part-DB shows about a printer (in the client's metadata); it stores the
// fields without interpreting them.
type AgentPrinter struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	Model string `json:"model,omitempty"`
	Media string `json:"media,omitempty"`
	// Online: the agent can reach the printer right now (USB device present, network printer
	// accepting connections, or busy printing).
	Online bool `json:"online"`
}

// PrintLabels asks the agent to print labels that Part-DB generates: the body of a print_labels
// message, e.g. {"printer": "ql810", "profile_id": 2, "element_type": "part", "element_ids": "1,5-7"}.
type PrintLabels struct {
	Printer     string // one of the printers in the client's metadata; "" for the agent's route for the profile
	ProfileID   int
	ElementType string // part, part_lot or storelocation; "" for the profile's
	ElementIDs  string // Part-DB's range syntax, e.g. "1,5-7"
}

// PrintResult is the result the agent acknowledges a print_labels message with.
type PrintResult struct {
	Printer string `json:"printer"` // the printer it printed on (the routed one if the message named none)
	Pages   int    `json:"pages"`
	Message string `json:"message"` // e.g. "2 page(s) on DK-22210"
}

var rangesRe = regexp.MustCompile(`^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$`)

// ParsePrintLabels reads a print_labels body. Part-DB's side of the message isn't written yet, so it
// is lenient where that costs nothing: ids and the profile may come as numbers or strings, ids also as
// a list, and unknown fields are ignored.
func ParsePrintLabels(body []byte) (PrintLabels, error) {
	var raw struct {
		Printer     string          `json:"printer"`
		ProfileID   json.RawMessage `json:"profile_id"`
		ElementType string          `json:"element_type"`
		ElementIDs  json.RawMessage `json:"element_ids"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return PrintLabels{}, fmt.Errorf("invalid print_labels body: %w", err)
	}
	p := PrintLabels{Printer: raw.Printer, ElementType: raw.ElementType}
	id, err := jsonInt(raw.ProfileID)
	if err != nil || id <= 0 {
		return p, errors.New("print_labels: profile_id missing or not a positive number")
	}
	p.ProfileID = id
	if p.ElementIDs, err = jsonRanges(raw.ElementIDs); err != nil {
		return p, fmt.Errorf("print_labels: element_ids: %w", err)
	}
	switch p.ElementType {
	case "", "part", "part_lot", "storelocation":
	default:
		return p, fmt.Errorf("print_labels: unknown element_type %q", p.ElementType)
	}
	return p, nil
}

// jsonInt reads 2 or "2".
func jsonInt(b json.RawMessage) (int, error) {
	var s string
	if json.Unmarshal(b, &s) == nil {
		return strconv.Atoi(strings.TrimSpace(s))
	}
	var n int
	err := json.Unmarshal(b, &n)
	return n, err
}

// jsonRanges reads "1,5-7", 3 or [1, "5-7"] into Part-DB's range syntax.
func jsonRanges(b json.RawMessage) (string, error) {
	var s string
	switch {
	case len(bytes.TrimSpace(b)) == 0 || string(bytes.TrimSpace(b)) == "null":
		return "", errors.New("missing")
	case json.Unmarshal(b, &s) == nil:
	default:
		var list []json.RawMessage
		if json.Unmarshal(b, &list) != nil {
			list = []json.RawMessage{b}
		}
		parts := make([]string, 0, len(list))
		for _, e := range list {
			var one string
			if json.Unmarshal(e, &one) != nil {
				n, err := jsonInt(e)
				if err != nil {
					return "", fmt.Errorf("not a number or range: %s", e)
				}
				one = strconv.Itoa(n)
			}
			parts = append(parts, one)
		}
		s = strings.Join(parts, ",")
	}
	s = strings.ReplaceAll(s, " ", "")
	if !rangesRe.MatchString(s) {
		return "", fmt.Errorf("%q is not a list of ids or ranges", s)
	}
	return s, nil
}
