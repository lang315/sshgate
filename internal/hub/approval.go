package hub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/sshx"
)

// ask is an AI request that a human must decide, resolved and validated.
type ask struct {
	req     broker.Request
	dc      sshx.DialConfig // the server the card shows
	expired error           // the AI's answer when nobody decides in time
	tab     bool            // Send to tab is an answer: errSentToTab
	hold    time.Duration   // the work holds the idle lock off for at most this long; 0: until release

	// prepare runs once it is allowed, before the server is read again; an
	// error cancels it.
	prepare func() error

	// audit records a request that ends without running; reason is redacted.
	audit func(outcome, reason string, waitMs int64)
}

// approval is a human's yes, for a server that is still the one they saw.
type approval struct {
	dc      sshx.DialConfig   // the server as it is now: the same address and pin
	red     *config.Redactor  // masks its secrets from before and after the wait
	waitMs  int64             // how long the decision took
	values  map[string]string // broker.Decision.Values
	release func()            // ends the hold on the idle lock; call it when the work is done
}

// errSentToTab is approve's answer to Send to tab: nothing may run here.
var errSentToTab = errors.New("sent to tab")

// approve waits for a human to decide a. Only Allow returns an approval, and
// only when the call still wants it and the server is still AI-visible,
// unlocked, and at the address and pin the card showed: state can change
// during the wait. Any other decision is audited and returned as what the AI
// sees. A request the broker never queued, or that was withdrawn while it
// waited, is only returned: nobody decided it.
func (h *Hub) approve(ctx context.Context, a ask) (*approval, error) {
	red := redactorFor(a.dc)
	submitted := time.Now()
	d, err := h.broker.Submit(ctx, a.req)
	if err != nil {
		return nil, err // ErrTooManyPending, or ctx.Err() when withdrawn
	}
	waitMs := time.Since(submitted).Milliseconds()
	end := func(outcome, reason string, aiErr error) (*approval, error) {
		a.audit(outcome, red.Redact(reason), waitMs)
		return nil, aiErr
	}
	switch {
	case d.Outcome == broker.Allowed: // the only outcome that runs
	case d.Outcome == broker.Expired:
		return end(string(broker.Expired), "", a.expired)
	case d.Outcome == broker.Denied:
		return end(string(broker.Denied), d.Reason, &DeniedError{Reason: d.Reason})
	case d.Outcome == broker.SentToTab && a.tab:
		return end(string(broker.SentToTab), "", errSentToTab)
	default: // the broker refuses anything else
		return end("error", "unexpected decision", errors.New("unexpected decision"))
	}

	// Count as running so the idle auto-lock waits for it. AI traffic never
	// touches lastActivity: the idle clock is UI input only.
	h.mu.Lock()
	h.running++
	h.mu.Unlock()
	release := sync.OnceFunc(func() {
		h.mu.Lock()
		h.running--
		h.mu.Unlock()
	})
	if a.hold > 0 {
		timer := time.AfterFunc(a.hold, release)
		once := release
		release = func() { timer.Stop(); once() }
	}
	stop := func(outcome, reason string, aiErr error) (*approval, error) {
		release()
		return end(outcome, reason, aiErr)
	}

	if ctx.Err() != nil {
		return stop(string(broker.ApprovedButCancelled), "", ctx.Err())
	}
	if a.prepare != nil {
		if err := a.prepare(); err != nil {
			return stop(string(broker.ApprovedButCancelled), "", err)
		}
	}
	dc, err := h.resolveForAI(a.req.Server)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hub: resolve %q: %s\n", a.req.Server, red.Redact(detail(err)))
		return stop("error", detail(err), err)
	}
	// Secrets may have changed on a reload during the wait; mask both sets.
	red = redactorFor(a.dc, dc)
	if target(dc) != target(a.dc) || dc.HostKey != a.dc.HostKey {
		return stop("error", fmt.Sprintf("server changed: approved %s %s, now %s %s", target(a.dc), a.dc.HostKey, target(dc), dc.HostKey), ErrServerChanged)
	}
	return &approval{dc: dc, red: red, waitMs: waitMs, values: d.Values, release: release}, nil
}
