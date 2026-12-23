package agentjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/francisrath/pdb-print/internal/partdb"
	"github.com/francisrath/pdb-print/internal/printing"
	"github.com/francisrath/pdb-print/internal/remotemessenger"
)

const uuid = "3f6c0d2e-1b7a-4c1e-9f00-000000000001"

// fakePartDB serves the Remote Messenger endpoints for one client.
type fakePartDB struct {
	mu        sync.Mutex
	queue     []string // message JSON objects, delivered one per fetch
	approved  bool
	longPoll  int
	redeliver int
	fail      map[string]int // path suffix → status to answer (e.g. "/ack": 500); a 0 entry is removed
	failType  string         // problem type for fail answers
	calls     []string       // "METHOD /suffix body"
	extended  chan string
}

func newFake(t *testing.T) (*fakePartDB, *Loop) {
	t.Helper()
	f := &fakePartDB{approved: true, longPoll: 20, redeliver: 120, fail: map[string]int{}, extended: make(chan string, 10)}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := partdb.New(srv.URL, "tcp_test")
	l := &Loop{Client: c.RemoteMessenger(uuid), Name: "bench", Version: "1.2.3",
		Printers: func() []partdb.AgentPrinter { return []partdb.AgentPrinter{{ID: "ql", Model: "QL-810W", Online: true}} },
		Print: func(context.Context, partdb.PrintLabels) (partdb.PrintResult, error) {
			return partdb.PrintResult{Printer: "ql", Pages: 1, Message: "1 page(s) on DK-22210"}, nil
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return f, l
}

func (f *fakePartDB) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	prefix := partdb.RemoteMessengerPath + "/clients/" + uuid
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get(remotemessenger.Header) != "1" || r.Header.Get("Authorization") != "Bearer tcp_test" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, prefix)
	f.calls = append(f.calls, strings.TrimSpace(r.Method+" "+sub+" "+string(body)))
	for suffix, status := range f.fail {
		if strings.HasSuffix(sub, suffix) && (suffix != "" || sub == "") {
			delete(f.fail, suffix)
			if f.failType != "" {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(status)
				_, _ = fmt.Fprintf(w, `{"type": "urn:remote-messenger:error:%s", "title": "x", "status": %d}`, f.failType, status)
				return
			}
			if status == http.StatusServiceUnavailable {
				w.Header().Set("Retry-After", "7")
			}
			w.WriteHeader(status)
			return
		}
	}
	switch {
	case r.Method == http.MethodPut && sub == "":
		_, _ = fmt.Fprintf(w, `{"client": {"uuid": %q, "approved": %t}, "fetch": {"long_poll_max_seconds": %d,
			"suggested_interval_seconds": 30, "max_messages": 100, "redeliver_after_seconds": %d}, "heartbeat_seconds": 60}`,
			uuid, f.approved, f.longPoll, f.redeliver)
	case sub == "/fetch":
		msgs := "[]"
		if len(f.queue) > 0 {
			msgs = "[" + f.queue[0] + "]"
			f.queue = f.queue[1:]
		}
		_, _ = fmt.Fprintf(w, `{"messages": %s}`, msgs)
	case strings.HasSuffix(sub, "/extend"):
		f.extended <- sub
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(sub, "/ack"), strings.HasSuffix(sub, "/reject"):
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakePartDB) push(msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue = append(f.queue, msg)
}

func (f *fakePartDB) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// only returns the calls whose method and path start with prefix.
func (f *fakePartDB) only(prefix string) []string {
	var out []string
	for _, c := range f.log() {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func printMsg(id string) string {
	return fmt.Sprintf(`{"id": %q, "type": "print_labels", "body": {"printer": "ql", "profile_id": 2, "element_type": "part",
		"element_ids": "32"}, "created_at": "2026-12-09T10:00:00Z", "expires_at": null, "attempt": 1, "reply_to": null}`, id)
}

func TestPrintsAndAcknowledges(t *testing.T) {
	f, l := newFake(t)
	var got []partdb.PrintLabels
	orig := l.Print
	l.Print = func(ctx context.Context, job partdb.PrintLabels) (partdb.PrintResult, error) {
		got = append(got, job)
		return orig(ctx, job)
	}
	f.push(printMsg("981"))
	if wait := l.round(context.Background()); wait != 0 {
		t.Errorf("wait after a message = %v, want 0 (fetch again)", wait)
	}
	want := partdb.PrintLabels{Printer: "ql", ProfileID: 2, ElementType: "part", ElementIDs: "32"}
	if len(got) != 1 || got[0] != want {
		t.Errorf("printed %+v", got)
	}
	calls := f.log()
	if len(calls) != 3 {
		t.Fatalf("calls: %q", calls)
	}
	var reg struct {
		Name         string
		Software     remotemessenger.Software
		Capabilities []string
		Metadata     struct{ Printers []partdb.AgentPrinter }
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(calls[0], "PUT ")), &reg); err != nil {
		t.Fatalf("register %q: %v", calls[0], err)
	}
	if reg.Name != "bench" || reg.Software.Name != "pdb-print" || reg.Software.Version != "1.2.3" ||
		len(reg.Capabilities) != 1 || reg.Capabilities[0] != "print_labels" || len(reg.Metadata.Printers) != 1 || !reg.Metadata.Printers[0].Online {
		t.Errorf("registration: %+v", reg)
	}
	if calls[1] != `POST /fetch {"wait_seconds":20,"max_messages":1,"holding":[]}` {
		t.Errorf("fetch: %q", calls[1])
	}
	if calls[2] != `POST /messages/981/ack {"result":{"printer":"ql","pages":1,"message":"1 page(s) on DK-22210"}}` {
		t.Errorf("ack: %q", calls[2])
	}
	if !l.HasAPI() {
		t.Error("HasAPI false after a registration")
	}
}

func TestRejectsWhatItCantPrint(t *testing.T) {
	for _, tc := range []struct {
		name, msg, reason string
		printErr          error
	}{
		{"unknown type", `{"id": "5", "type": "locate_bin", "body": {"bin_id": 4}, "attempt": 1}`, `pdb-print doesn't handle \"locate_bin\" messages`, nil},
		{"expired", `{"id": "5", "type": "print_labels", "body": {"profile_id": 2, "element_ids": "1"}, "expires_at": "2026-01-01T00:00:00Z", "attempt": 1}`, "expired before it could be printed", nil},
		{"bad body", `{"id": "5", "type": "print_labels", "body": {"element_ids": "1"}, "attempt": 1}`, "profile_id missing", nil},
		{"print fails", printMsg("5"), "cover open", errors.New("cover open")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, l := newFake(t)
			printed := false
			l.Print = func(context.Context, partdb.PrintLabels) (partdb.PrintResult, error) {
				printed = true
				return partdb.PrintResult{}, tc.printErr
			}
			f.push(tc.msg)
			l.round(context.Background())
			if printed != (tc.printErr != nil) {
				t.Errorf("printed = %v", printed)
			}
			rej := f.only("POST /messages/5/reject")
			if len(rej) != 1 || !strings.Contains(rej[0], tc.reason) || !strings.HasSuffix(rej[0], `"retry":false}`) {
				t.Errorf("reject: %q", rej)
			}
		})
	}
}

// A message whose ack got lost is delivered again with the same id: it isn't printed again, only acknowledged.
func TestRedeliveryIsNotPrintedTwice(t *testing.T) {
	f, l := newFake(t)
	prints := 0
	l.Print = func(context.Context, partdb.PrintLabels) (partdb.PrintResult, error) {
		prints++
		return partdb.PrintResult{Printer: "ql", Pages: 1}, nil
	}
	f.fail["/ack"] = http.StatusBadGateway
	f.push(printMsg("7"))
	l.round(context.Background())
	if len(l.unreported) != 1 {
		t.Fatalf("unreported: %+v", l.unreported)
	}
	f.push(printMsg("7")) // the reservation ran out
	l.round(context.Background())
	if prints != 1 {
		t.Errorf("printed %d times", prints)
	}
	if acks := f.only("POST /messages/7/ack"); len(acks) != 3 { // failed, retried at the start of the round, again on redelivery
		t.Errorf("acks: %q", acks)
	}
	if len(l.unreported) != 0 {
		t.Errorf("still unreported: %+v", l.unreported)
	}
}

// A fetch names the messages whose ack didn't get through, so Part-DB keeps them reserved and releases the rest.
func TestFetchHoldsUnreportedMessages(t *testing.T) {
	f, l := newFake(t)
	f.fail["/7/ack"] = http.StatusBadGateway
	f.push(printMsg("7"))
	l.round(context.Background())
	f.fail["/7/ack"] = http.StatusBadGateway // the retry at the start of the round fails too
	l.round(context.Background())
	l.round(context.Background())
	want := []string{`"holding":[]}`, `"holding":["7"]}`, `"holding":[]}`}
	fetches := f.only("POST /fetch")
	if len(fetches) != len(want) {
		t.Fatalf("fetches: %q", fetches)
	}
	for i := range want {
		if !strings.HasSuffix(fetches[i], want[i]) {
			t.Errorf("fetch %d: %q, want …%s", i, fetches[i], want[i])
		}
	}
}

// With as many unreported messages as a fetch can name, nothing new is fetched until one got through.
func TestFullHoldingStopsFetching(t *testing.T) {
	f, l := newFake(t)
	for i := range remotemessenger.MaxHolding {
		l.unreported = append(l.unreported, outcome{id: strconv.Itoa(i), ok: true})
	}
	f.fail["/0/ack"] = http.StatusBadGateway
	if wait := l.round(context.Background()); wait <= 0 || wait > retryWait {
		t.Errorf("wait %v", wait)
	}
	if got := f.only("POST /fetch"); len(got) != 0 {
		t.Errorf("fetched with a full holding list: %d", len(got))
	}
	l.round(context.Background()) // the reports get through again
	if got := f.only("POST /fetch"); len(got) != 1 || len(l.unreported) != 0 {
		t.Errorf("fetches %d, unreported %d", len(got), len(l.unreported))
	}
}

func TestErrorsBackOff(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		typ    string
		want   time.Duration
	}{
		{"no Remote Messenger", http.StatusNotFound, "", noAPIRetry},
		{"token rejected", http.StatusUnauthorized, "", authRetry},
		{"not allowed", http.StatusForbidden, "forbidden", authRetry},
		{"busy", http.StatusServiceUnavailable, "", 7 * time.Second},
		{"other protocol", http.StatusBadRequest, "unsupported-protocol", protocolRetry},
		{"server error", http.StatusInternalServerError, "server-error", retryWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, l := newFake(t)
			f.fail[""], f.failType = tc.status, tc.typ
			if wait := l.round(context.Background()); wait != tc.want {
				t.Errorf("wait %v, want %v", wait, tc.want)
			}
			if l.HasAPI() || l.reg != nil {
				t.Error("registered after a failed registration")
			}
			if f.only("POST /fetch") != nil {
				t.Error("fetched without a registration")
			}
		})
	}
}

func TestFetchErrors(t *testing.T) {
	f, l := newFake(t)
	f.fail["/fetch"], f.failType = http.StatusNotFound, "client-not-found"
	if wait := l.round(context.Background()); wait != 0 || l.reg != nil {
		t.Errorf("client-not-found: wait %v, reg %v; want to register again at once", wait, l.reg)
	}
	f.fail["/fetch"], f.failType = http.StatusConflict, "client-not-approved"
	if wait := l.round(context.Background()); wait < 50*time.Second || l.reg.Client.Approved {
		t.Errorf("client-not-approved: wait %v; want the next heartbeat", wait)
	}
	if len(f.only("PUT")) != 2 {
		t.Errorf("calls: %q", f.log())
	}
}

// Without approval (or while pdb-print updates itself) only heartbeats are sent; nothing is fetched.
func TestWaitsWithoutFetching(t *testing.T) {
	for _, name := range []string{"not approved", "paused"} {
		t.Run(name, func(t *testing.T) {
			f, l := newFake(t)
			if name == "paused" {
				l.Paused = func() bool { return true }
			} else {
				f.approved = false
			}
			now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
			l.now = func() time.Time { return now }
			if wait := l.round(context.Background()); wait != time.Minute {
				t.Errorf("wait %v, want the heartbeat interval", wait)
			}
			now = now.Add(time.Minute)
			l.round(context.Background())
			if calls := f.log(); len(calls) != 2 || !strings.HasPrefix(calls[1], "PUT") {
				t.Errorf("calls: %q", calls)
			}
		})
	}
}

// Registering again is the heartbeat: it sends fresh printer states; the long poll ends before it is due.
func TestHeartbeatAndLongPoll(t *testing.T) {
	f, l := newFake(t)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	l.round(context.Background())
	now = now.Add(50 * time.Second)
	l.round(context.Background())
	now = now.Add(10 * time.Second)
	l.round(context.Background())
	want := []string{"PUT", `POST /fetch {"wait_seconds":20,`, `POST /fetch {"wait_seconds":10,`, "PUT", `POST /fetch {"wait_seconds":20,`}
	calls := f.log()
	if len(calls) != len(want) {
		t.Fatalf("calls: %q", calls)
	}
	for i := range want {
		if !strings.HasPrefix(calls[i], want[i]) {
			t.Errorf("call %d: %q, want %q…", i, calls[i], want[i])
		}
	}
	// without long polling, the client polls at the suggested interval
	f.longPoll = 0
	now = now.Add(time.Minute)
	if wait := l.round(context.Background()); wait != 30*time.Second {
		t.Errorf("short poll wait %v", wait)
	}
}

// pdb-print updating itself: the message stays reserved in Part-DB and comes again to the new version.
func TestUpdatingLeavesMessageReserved(t *testing.T) {
	f, l := newFake(t)
	l.Print = func(context.Context, partdb.PrintLabels) (partdb.PrintResult, error) {
		return partdb.PrintResult{}, printing.ErrUpdating
	}
	f.push(printMsg("3"))
	l.round(context.Background())
	if got := f.only("POST /messages/3"); got != nil {
		t.Errorf("reported: %q", got)
	}
	if _, ok := l.handled["3"]; ok {
		t.Error("remembered as handled")
	}
}

// A fetched message is printed and acknowledged even if pdb-print shuts down meanwhile.
func TestShutdownFinishesFetchedJob(t *testing.T) {
	f, l := newFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	l.Print = func(pctx context.Context, _ partdb.PrintLabels) (partdb.PrintResult, error) {
		cancel()
		if pctx.Err() != nil {
			t.Error("print context cancelled with the loop")
		}
		return partdb.PrintResult{Printer: "ql", Pages: 1}, nil
	}
	f.push(printMsg("4"))
	l.round(ctx)
	if len(f.only("POST /messages/4/ack")) != 1 {
		t.Errorf("calls: %q", f.log())
	}
}

// A print that takes longer than half the reservation extends it.
func TestSlowPrintExtendsReservation(t *testing.T) {
	f, l := newFake(t)
	f.redeliver = 2 // extend every second
	l.Print = func(context.Context, partdb.PrintLabels) (partdb.PrintResult, error) {
		select {
		case sub := <-f.extended:
			if sub != "/messages/8/extend" {
				t.Errorf("extended %q", sub)
			}
		case <-time.After(5 * time.Second):
			t.Error("not extended")
		}
		return partdb.PrintResult{Printer: "ql", Pages: 1}, nil
	}
	f.push(printMsg("8"))
	l.round(context.Background())
	if len(f.only("POST /messages/8/ack")) != 1 {
		t.Errorf("calls: %q", f.log())
	}
}

func TestRunStopsWithContext(t *testing.T) {
	_, l := newFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = l.Run(ctx); close(done) }()
	time.Sleep(100 * time.Millisecond) // inside the long poll
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't return")
	}
}

func TestHandOver(t *testing.T) {
	_, old := newFake(t)
	old.remember(outcome{id: "1", ok: true})
	old.unreported = []outcome{{id: "1", ok: true}}
	f, next := newFake(t)
	old.HandOver(next)
	f.push(printMsg("1")) // redelivered to the new loop (a new token for the same Part-DB)
	printed := false
	next.Print = func(context.Context, partdb.PrintLabels) (partdb.PrintResult, error) {
		printed = true
		return partdb.PrintResult{}, nil
	}
	next.round(context.Background())
	if printed || len(next.unreported) != 0 || len(f.only("POST /messages/1/ack")) != 2 {
		t.Errorf("printed %v, unreported %+v, calls %q", printed, next.unreported, f.log())
	}
	if len(old.unreported) != 0 || len(old.handled) != 0 {
		t.Error("old loop kept its state")
	}
}

func TestFlushReports(t *testing.T) {
	f, l := newFake(t)
	l.unreported = []outcome{{id: "1", ok: true}, {id: "2", reason: "jam"}}
	f.fail["/1/ack"] = http.StatusBadGateway
	l.FlushReports(context.Background())
	if len(l.unreported) != 0 || len(f.log()) != 2 {
		t.Errorf("unreported %+v, calls %q", l.unreported, f.log())
	}
}

func TestRemembersBoundedIDs(t *testing.T) {
	var l Loop
	for i := range rememberIDs + 5 {
		l.remember(outcome{id: fmt.Sprint(i)})
	}
	if len(l.handled) != rememberIDs || len(l.order) != rememberIDs {
		t.Errorf("%d ids, %d in order", len(l.handled), len(l.order))
	}
	if _, ok := l.handled["0"]; ok {
		t.Error("oldest id kept")
	}
}

// Retrying reports stops at the first failure and waits as long as Part-DB asks with Retry-After.
func TestReportRetriesAreBounded(t *testing.T) {
	f, l := newFake(t)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	l.unreported = []outcome{{id: "1", ok: true}, {id: "2", ok: true}}
	f.fail["/1/ack"] = http.StatusServiceUnavailable // Retry-After: 7
	l.retryReports(context.Background())
	if len(l.unreported) != 2 || len(f.log()) != 1 {
		t.Fatalf("unreported %+v, calls %q", l.unreported, f.log())
	}
	now = now.Add(5 * time.Second)
	l.retryReports(context.Background())
	l.report(context.Background(), outcome{id: "1", ok: true}) // delivered again meanwhile
	if len(f.log()) != 1 || len(l.unreported) != 2 {
		t.Errorf("retried before Retry-After: %q, unreported %+v", f.log(), l.unreported)
	}
	now = now.Add(2 * time.Second)
	l.retryReports(context.Background())
	if len(l.unreported) != 0 || len(f.log()) != 3 {
		t.Errorf("unreported %+v, calls %q", l.unreported, f.log())
	}
	// shutting down: nothing is sent, everything is kept
	l.unreported = []outcome{{id: "3", ok: true}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l.retryReports(ctx)
	if len(l.unreported) != 1 || len(f.log()) != 3 {
		t.Errorf("after cancel: unreported %+v, calls %q", l.unreported, f.log())
	}
}

// The bundle refuses reasons over 1000 characters; a long error is cut.
func TestLongRejectReasonIsCut(t *testing.T) {
	f, l := newFake(t)
	l.Print = func(context.Context, partdb.PrintLabels) (partdb.PrintResult, error) {
		return partdb.PrintResult{}, errors.New(strings.Repeat("ä", 1500))
	}
	f.push(printMsg("6"))
	l.round(context.Background())
	rej := f.only("POST /messages/6/reject")
	if len(rej) != 1 {
		t.Fatalf("calls: %q", f.log())
	}
	var body struct{ Reason string }
	if err := json.Unmarshal([]byte(strings.TrimPrefix(rej[0], "POST /messages/6/reject ")), &body); err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(body.Reason)); n != maxReason || !strings.HasSuffix(body.Reason, "…") {
		t.Errorf("reason of %d characters", n)
	}
}

// A message that arrived just as shutdown began is reserved for us: it is printed, not left to redelivery.
func TestFetchedMessageIsHandledDuringShutdown(t *testing.T) {
	f, l := newFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	l.Client.HTTP = &http.Client{Transport: cancelAfter{http.DefaultTransport, cancel}}
	f.push(printMsg("9"))
	l.reg = &remotemessenger.Registered{HeartbeatSeconds: 60}
	l.reg.Client.Approved = true
	l.nextHeartbeat = time.Now().Add(time.Minute)
	l.round(ctx)
	if len(f.only("POST /messages/9/ack")) != 1 {
		t.Errorf("calls: %q", f.log())
	}
}

// cancelAfter cancels a context once the first response has arrived.
type cancelAfter struct {
	rt     http.RoundTripper
	cancel context.CancelFunc
}

func (c cancelAfter) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.rt.RoundTrip(r)
	if err == nil && strings.HasSuffix(r.URL.Path, "/fetch") {
		body, _ := io.ReadAll(resp.Body)
		resp.Body = io.NopCloser(strings.NewReader(string(body)))
		c.cancel()
	}
	return resp, err
}
