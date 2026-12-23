package remotemessenger

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func client(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{Path: "/rm", UUID: "u-1", HTTP: srv.Client(),
		Request: func(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, method, srv.URL+path, body)
		}}
}

func TestRequests(t *testing.T) {
	var got []string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+string(body))
		if r.Header.Get(Header) != "1" {
			t.Errorf("%s without the protocol header", r.URL.Path)
		}
		if len(body) > 0 && r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s: Content-Type %q", r.URL.Path, r.Header.Get("Content-Type"))
		}
		switch r.URL.Path {
		case "/rm/clients/u-1":
			_, _ = io.WriteString(w, `{"client": {"uuid": "u-1", "approved": true}, "fetch": {"long_poll_max_seconds": 20,
				"suggested_interval_seconds": 30, "max_messages": 100, "redeliver_after_seconds": 120}, "heartbeat_seconds": 60, "new_field": 1}`)
		case "/rm/clients/u-1/fetch":
			_, _ = io.WriteString(w, `{"messages": [{"id": "981", "type": "locate_bin", "body": {"bin_id": 42},
				"created_at": "2026-12-08T13:00:00Z", "expires_at": "2026-12-08T13:01:00Z", "attempt": 1, "reply_to": null}]}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	ctx := context.Background()
	reg, err := c.Register(ctx, Registration{Name: "n", Software: Software{"pdb-print", "1"}, Capabilities: []string{"locate_bin"}})
	if err != nil || !reg.Client.Approved || reg.Fetch.LongPollMaxSeconds != 20 || reg.HeartbeatSeconds != 60 {
		t.Fatalf("register: %+v %v", reg, err)
	}
	msgs, err := c.Fetch(ctx, 20*time.Second, 1, nil)
	if err != nil || len(msgs) != 1 || msgs[0].ID != "981" || string(msgs[0].Body) != `{"bin_id": 42}` || msgs[0].ReplyTo != nil {
		t.Fatalf("fetch: %+v %v", msgs, err)
	}
	if msgs[0].Expired(time.Date(2026, 12, 8, 13, 0, 59, 0, time.UTC)) || !msgs[0].Expired(time.Date(2026, 12, 8, 13, 1, 0, 0, time.UTC)) {
		t.Error("Expired")
	}
	for _, holding := range [][]string{{}, {"981", "982"}} {
		if _, err := c.Fetch(ctx, 0, 1, holding); err != nil {
			t.Error(err)
		}
	}
	for _, err := range []error{c.Ack(ctx, "981", nil), c.Ack(ctx, "982", map[string]int{"printed": 3}),
		c.Reject(ctx, "983", "out of labels", true), c.Extend(ctx, "984")} {
		if err != nil {
			t.Error(err)
		}
	}
	want := []string{
		`PUT /rm/clients/u-1 {"name":"n","software":{"name":"pdb-print","version":"1"},"capabilities":["locate_bin"]}`,
		`POST /rm/clients/u-1/fetch {"wait_seconds":20,"max_messages":1}`,
		`POST /rm/clients/u-1/fetch {"wait_seconds":0,"max_messages":1,"holding":[]}`,
		`POST /rm/clients/u-1/fetch {"wait_seconds":0,"max_messages":1,"holding":["981","982"]}`,
		`POST /rm/clients/u-1/messages/981/ack {}`,
		`POST /rm/clients/u-1/messages/982/ack {"result":{"printed":3}}`,
		`POST /rm/clients/u-1/messages/983/reject {"reason":"out of labels","retry":true}`,
		`POST /rm/clients/u-1/messages/984/extend `,
	}
	if len(got) != len(want) {
		t.Fatalf("requests: %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("request %d:\n got %s\nwant %s", i, got[i], want[i])
		}
	}
}

func TestErrors(t *testing.T) {
	retryDate := time.Now().Add(time.Minute).UTC().Truncate(time.Second) // an HTTP date has whole seconds
	for _, tc := range []struct {
		name, ctype, body string
		status            int
		retryAfter        string
		check             func(error) bool
	}{
		{"problem", "application/problem+json", `{"type": "urn:remote-messenger:error:client-not-approved", "title": "Not approved", "status": 409}`, 409, "",
			func(err error) bool {
				return IsProblem(err, ClientNotApproved) && err.Error() == "HTTP 409 client-not-approved: Not approved"
			}},
		{"no endpoint", "text/html", "<h1>Not found</h1>", 404, "",
			func(err error) bool { return errors.Is(err, ErrNoEndpoint) && StatusOf(err) == 0 }},
		{"firewall", "application/json", `{"title": "Invalid token"}`, 401, "",
			func(err error) bool { return StatusOf(err) == 401 && err.Error() == "HTTP 401: Invalid token" }},
		{"retry after date", "text/plain", "busy", 429, retryDate.Format(http.TimeFormat),
			func(err error) bool {
				var e *Error
				// measured after the answer was parsed, so waiting RetryAfter from now must reach the date
				return errors.As(err, &e) && !time.Now().Add(e.RetryAfter).Before(retryDate) && e.RetryAfter <= time.Minute
			}},
		{"retry after", "text/plain", "busy", 503, "12",
			func(err error) bool {
				var e *Error
				return errors.As(err, &e) && e.RetryAfter == 12*time.Second && e.Detail == "busy"
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := client(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ctype)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			if _, err := c.Fetch(context.Background(), 0, 1, nil); !tc.check(err) {
				t.Errorf("error %v (%#v)", err, err)
			}
		})
	}
}

// Available asks without registering: GET on the register route is 405 where it exists, 404 where not.
func TestAvailable(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   bool
		err    bool
	}{
		{http.StatusMethodNotAllowed, true, false},
		{http.StatusNotFound, false, false},
		{http.StatusInternalServerError, false, true},
	} {
		c := client(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/rm/clients/u-1" {
				t.Errorf("%s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(tc.status)
		})
		if got, err := c.Available(context.Background()); got != tc.want || (err != nil) != tc.err {
			t.Errorf("status %d: %v %v", tc.status, got, err)
		}
	}
}
