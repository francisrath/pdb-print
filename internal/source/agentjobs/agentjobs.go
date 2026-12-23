// Package agentjobs receives print jobs that Part-DB sends to this agent through the Remote Messenger
// bundle (architecture §4.2): register with our printers, fetch messages (long poll), print them, and
// acknowledge or reject each one.
package agentjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/francisrath/pdb-print/internal/partdb"
	"github.com/francisrath/pdb-print/internal/printing"
	"github.com/francisrath/pdb-print/internal/remotemessenger"
)

const (
	retryWait     = 30 * time.Second // after a network or server error
	noAPIRetry    = 5 * time.Minute  // a 404: Part-DB without Remote Messenger, or a proxy while Part-DB restarts
	authRetry     = 5 * time.Minute  // token rejected or not allowed: asking again soon won't change that
	protocolRetry = time.Hour        // Part-DB speaks another protocol version: pdb-print needs an update
	maxLongPoll   = 45 * time.Second // the Part-DB client's HTTP timeout is 60 s
	minRound      = time.Second      // an empty fetch that answered at once doesn't start the next one at once
	printTimeout  = 2 * time.Minute  // a fetched job finishes even during shutdown, like the HTTP server's prints
	reportTimeout = 30 * time.Second
	rememberIDs   = 1000 // handled message ids kept against redelivery
	maxReason     = 1000 // characters; the bundle refuses longer reject reasons
)

// Loop fetches print jobs from one Part-DB.
type Loop struct {
	Client        *remotemessenger.Client
	Name, Version string
	Printers      func() []partdb.AgentPrinter
	// Print prints a print_labels message and returns what to acknowledge it with.
	Print func(ctx context.Context, job partdb.PrintLabels) (partdb.PrintResult, error)
	// Paused (pdb-print updating itself): no messages are fetched, so they wait in Part-DB; nil = never.
	Paused func() bool
	Log    *slog.Logger

	connected     atomic.Bool                          // a registration got through (approved or not): this Part-DB has Remote Messenger
	reg           *remotemessenger.Registered          // the last registration; nil = register before fetching
	nextHeartbeat time.Time                            // when to register again (with fresh printer states)
	noAPILogged   bool                                 // logged that Part-DB has no Remote Messenger
	waitLogged    bool                                 // logged that the client waits for approval
	handled       map[string]outcome                   // by message id, so a redelivered message isn't printed twice
	order         []string                             // handled ids, oldest first
	unreported    []outcome                            // acks and rejects Part-DB didn't take yet; retried every round
	reportAfter   time.Time                            // Part-DB asked (Retry-After) not to retry them before this
	now           func() time.Time                     // tests
	sleep         func(context.Context, time.Duration) // tests
}

// outcome is how a message ended here: acknowledged with result, or rejected with reason.
type outcome struct {
	id     string
	ok     bool
	result partdb.PrintResult
	reason string
}

// Run fetches and prints until ctx is done.
func (l *Loop) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		if wait := l.round(ctx); wait > 0 {
			l.wait(ctx, wait)
		}
	}
	return nil
}

func (l *Loop) wait(ctx context.Context, d time.Duration) {
	if l.sleep != nil {
		l.sleep(ctx, d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (l *Loop) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

// HasAPI: a registration got through since the loop started, approved or not (this Part-DB has Remote Messenger).
func (l *Loop) HasAPI() bool { return l.connected.Load() }

// round registers if needed, fetches once and handles what came; it returns how long to wait before
// the next round.
func (l *Loop) round(ctx context.Context) time.Duration {
	if l.reg == nil || !l.clock().Before(l.nextHeartbeat) {
		if wait, ok := l.register(ctx); !ok {
			return wait
		}
	}
	l.retryReports(ctx)
	untilHeartbeat := l.nextHeartbeat.Sub(l.clock())
	if !l.reg.Client.Approved || l.Paused != nil && l.Paused() {
		return untilHeartbeat // keep sending heartbeats; nothing to fetch
	}
	if len(l.unreported) >= remotemessenger.MaxHolding {
		return min(retryWait, untilHeartbeat) // holding can't name more: report these before taking new messages
	}
	long := min(time.Duration(l.reg.Fetch.LongPollMaxSeconds)*time.Second, untilHeartbeat, maxLongPoll)
	start := l.clock()
	// One message at a time: a fetched message is reserved, and one that waited behind others or behind
	// a shutdown would only be redelivered after the reservation ran out.
	msgs, err := l.Client.Fetch(ctx, max(long, 0), 1, l.holding())
	switch {
	case err != nil && ctx.Err() != nil:
		return 0 // shutting down; a message that did arrive is handled below: it is reserved for us already
	case remotemessenger.IsProblem(err, remotemessenger.ClientNotFound):
		l.reg = nil // removed in Part-DB meanwhile: register again
		return 0
	case remotemessenger.IsProblem(err, remotemessenger.ClientNotApproved):
		l.reg.Client.Approved = false
		l.logWaiting()
		return untilHeartbeat
	case err != nil:
		return l.failed("fetch", err)
	}
	for _, m := range msgs {
		l.handle(ctx, m)
	}
	if len(msgs) > 0 {
		return 0
	}
	if l.reg.Fetch.LongPollMaxSeconds <= 0 {
		return max(min(time.Duration(max(l.reg.Fetch.SuggestedIntervalSeconds, 1))*time.Second, l.nextHeartbeat.Sub(l.clock())), 0)
	}
	if l.clock().Sub(start) < minRound {
		return minRound
	}
	return 0
}

// holding are the messages Part-DB must not deliver again: the ones whose ack or reject hasn't got through.
// Nothing else is in work between two rounds, so any other message Part-DB gave us (before a restart, or in
// an answer that got lost) comes back at once instead of after its reservation.
func (l *Loop) holding() []string {
	ids := []string{} // not nil: "none" is what lets Part-DB release the others
	for _, o := range l.unreported {
		ids = append(ids, o.id)
	}
	return ids
}

// register registers or updates this agent with its printers; false with the time to wait if it failed.
func (l *Loop) register(ctx context.Context) (time.Duration, bool) {
	reg, err := l.Client.Register(ctx, remotemessenger.Registration{
		Name:         l.Name,
		Software:     remotemessenger.Software{Name: "pdb-print", Version: l.Version},
		Capabilities: []string{partdb.PrintLabelsType},
		Metadata:     map[string]any{"printers": l.Printers()},
	})
	if err != nil {
		l.reg = nil
		if ctx.Err() != nil {
			return 0, false
		}
		return l.failed("register", err), false
	}
	first := l.reg == nil
	l.reg = reg
	l.nextHeartbeat = l.clock().Add(time.Duration(max(reg.HeartbeatSeconds, 5)) * time.Second)
	l.connected.Store(true)
	if l.noAPILogged {
		l.Log.Info("Part-DB can send print jobs now")
		l.noAPILogged = false
	}
	switch {
	case !reg.Client.Approved:
		l.logWaiting()
	case first || l.waitLogged:
		l.Log.Info("receiving print jobs from Part-DB")
		l.waitLogged = false
	}
	return 0, true
}

func (l *Loop) logWaiting() {
	if !l.waitLogged {
		l.Log.Info("Part-DB knows this agent but hasn't approved it yet; waiting for an administrator")
		l.waitLogged = true
	}
}

// failed logs a failed request and returns how long to wait before trying again.
func (l *Loop) failed(op string, err error) time.Duration {
	var e *remotemessenger.Error
	errors.As(err, &e)
	switch status := remotemessenger.StatusOf(err); {
	case errors.Is(err, remotemessenger.ErrNoEndpoint):
		l.reg = nil
		if !l.noAPILogged {
			l.Log.Info("Part-DB can't send print jobs to agents (no Remote Messenger, or it is restarting); checking again later", "retry", noAPIRetry)
			l.noAPILogged = true
		}
		return noAPIRetry
	case remotemessenger.IsProblem(err, remotemessenger.UnsupportedProtocol):
		l.Log.Error("print jobs: Part-DB speaks another Remote Messenger protocol version; update pdb-print", "err", err)
		return protocolRetry
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		l.Log.Warn("print jobs: Part-DB refused the token, or this user may not run a print agent", "op", op, "err", err, "retry", authRetry)
		return authRetry
	case e != nil && e.RetryAfter > 0:
		l.Log.Warn("print jobs: Part-DB asked to wait", "op", op, "err", err, "retry", e.RetryAfter)
		return e.RetryAfter
	}
	l.Log.Warn("print jobs: request failed", "op", op, "err", err)
	return retryWait
}

// handle prints one message (or refuses it) and reports the outcome.
func (l *Loop) handle(ctx context.Context, m remotemessenger.Message) {
	if o, ok := l.handled[m.ID]; ok {
		// delivered again: our ack or reject didn't arrive. Don't print twice; report again.
		l.Log.Info("print job delivered again; already handled", "message", m.ID)
		l.report(ctx, o)
		return
	}
	o := outcome{id: m.ID}
	var job partdb.PrintLabels
	var err error
	switch {
	case m.Type != partdb.PrintLabelsType:
		err = fmt.Errorf("pdb-print doesn't handle %q messages", m.Type)
	case m.Expired(l.clock()):
		err = errors.New("expired before it could be printed")
	default:
		job, err = partdb.ParsePrintLabels(m.Body)
	}
	// From here on the message is ours: finish it even if we're shutting down, or a printed label could be
	// redelivered and printed again.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), printTimeout)
	defer cancel()
	if err == nil {
		if l.Paused != nil && l.Paused() {
			return // updating: leave it reserved; it is delivered again (to the new version) with the same id
		}
		stop := l.keepReserved(pctx, m.ID)
		o.result, err = l.Print(pctx, job)
		stop()
		if errors.Is(err, printing.ErrUpdating) {
			l.Log.Info("print job held back while pdb-print updates", "message", m.ID)
			return
		}
	}
	if err != nil {
		l.Log.Error("print job failed", "message", m.ID, "type", m.Type, "err", err)
		o.reason = truncate(err.Error(), maxReason)
	} else {
		o.ok = true
		l.Log.Info("print job done", "message", m.ID, "result", o.result.Message)
	}
	l.remember(o)
	l.report(pctx, o)
}

// keepReserved extends the message's reservation while a print runs, so a slow print isn't delivered
// again meanwhile. The returned func stops it.
func (l *Loop) keepReserved(ctx context.Context, id string) (stop func()) {
	every := time.Duration(max(l.reg.Fetch.RedeliverAfterSeconds, 1)) * time.Second / 2
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := l.Client.Extend(ctx, id); err != nil && ctx.Err() == nil {
					l.Log.Warn("print jobs: couldn't extend the reservation", "message", id, "err", err)
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}

func (l *Loop) remember(o outcome) {
	if l.handled == nil {
		l.handled = map[string]outcome{}
	}
	l.handled[o.id] = o
	l.order = append(l.order, o.id)
	if len(l.order) > rememberIDs {
		delete(l.handled, l.order[0])
		l.order = l.order[1:]
	}
}

// report acknowledges or rejects; what fails, or what Part-DB asked to hold back (Retry-After), is
// retried with a later round.
func (l *Loop) report(ctx context.Context, o outcome) {
	if !l.clock().Before(l.reportAfter) {
		err := l.send(ctx, o)
		if err == nil {
			return
		}
		l.Log.Warn("print jobs: reporting the result failed, will retry", "message", o.id, "err", err)
		l.noteRetryAfter(err)
	}
	for _, u := range l.unreported {
		if u.id == o.id {
			return
		}
	}
	l.unreported = append(l.unreported, o)
}

// send acknowledges or rejects. A message or client that is gone counts as done: there is nobody to tell.
func (l *Loop) send(ctx context.Context, o outcome) error {
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	var err error
	if o.ok {
		err = l.Client.Ack(ctx, o.id, o.result)
	} else {
		// No retry: a label printed minutes later surprises more than a failed job the user can send again.
		err = l.Client.Reject(ctx, o.id, o.reason, false)
	}
	if remotemessenger.IsProblem(err, remotemessenger.MessageNotFound) || remotemessenger.IsProblem(err, remotemessenger.ClientNotFound) {
		return nil
	}
	return err
}

// noteRetryAfter holds back retries of acks and rejects for as long as Part-DB asked.
func (l *Loop) noteRetryAfter(err error) {
	var e *remotemessenger.Error
	if errors.As(err, &e) && e.RetryAfter > 0 {
		l.reportAfter = l.clock().Add(e.RetryAfter)
	}
}

// retryReports sends the acks and rejects Part-DB hasn't taken yet, within one shared timeout. It stops at
// the first failure, on shutdown or when the time is up, and keeps the rest for the next round.
// They are kept in memory only: after a restart such a message is delivered again and printed again.
func (l *Loop) retryReports(ctx context.Context) {
	if l.clock().Before(l.reportAfter) || len(l.unreported) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	for len(l.unreported) > 0 && ctx.Err() == nil {
		o := l.unreported[0]
		if err := l.send(ctx, o); err != nil {
			l.Log.Warn("print jobs: reporting the result failed, will retry", "message", o.id, "err", err)
			l.noteRetryAfter(err)
			return
		}
		l.unreported = l.unreported[1:]
	}
}

// truncate cuts s to at most n characters.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// HandOver gives next what l still has to report and the ids it handled, for a new token for the same
// Part-DB. Call it only after l.Run has returned.
func (l *Loop) HandOver(next *Loop) {
	next.unreported = append(l.unreported, next.unreported...)
	for _, id := range l.order {
		next.remember(l.handled[id])
	}
	l.unreported, l.handled, l.order = nil, nil, nil
}

// FlushReports tries once more to send the acks and rejects Part-DB hasn't taken yet, then drops the
// ones that still fail (logged). For a loop replaced by one for another Part-DB; call it only after Run
// has returned.
func (l *Loop) FlushReports(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportTimeout)
	defer cancel()
	for _, o := range l.unreported {
		if err := l.send(ctx, o); err != nil {
			l.Log.Warn("print jobs: giving up reporting a result to the previous Part-DB", "message", o.id, "err", err)
		}
	}
	l.unreported = nil
}
