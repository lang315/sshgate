package broker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

const testWait = 2 * time.Second

func newTestBroker(expiry time.Duration) (*Broker, *[]Event, *sync.Mutex) {
	var events []Event
	var mu sync.Mutex
	b := New(Options{MaxPending: 5, Expiry: expiry, OnEvent: func(e Event) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}})
	return b, &events, &mu
}

// waitForPending polls until at least n requests are pending, failing the
// test (instead of hanging forever) if that doesn't happen within testWait.
func waitForPending(t *testing.T, b *Broker, n int) []Request {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		if p := b.Pending(); len(p) >= n {
			return p
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d pending request(s), got %d", n, len(b.Pending()))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitForEvents polls until at least n events have been recorded, failing
// the test (instead of hanging forever) if that doesn't happen within
// testWait. Returns a snapshot copy, safe to inspect without the lock.
func waitForEvents(t *testing.T, mu *sync.Mutex, events *[]Event, n int) []Event {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		mu.Lock()
		got := len(*events)
		if got >= n {
			out := append([]Event(nil), (*events)...)
			mu.Unlock()
			return out
		}
		mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d event(s), got %d", n, got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSubmitBlocksUntilDecided(t *testing.T) {
	b, _, _ := newTestBroker(time.Minute)
	done := make(chan Decision, 1)
	go func() {
		d, err := b.Submit(context.Background(), Request{Server: "s", Command: "ls"})
		if err != nil {
			t.Error(err)
		}
		done <- d
	}()
	pending := waitForPending(t, b, 1)
	if len(pending) != 1 || pending[0].ID == "" {
		t.Fatalf("pending = %+v", pending)
	}
	if err := b.Decide(pending[0].ID, Decision{Outcome: Denied, Reason: "no"}); err != nil {
		t.Fatal(err)
	}
	d := <-done
	if d.Outcome != Denied || d.Reason != "no" {
		t.Fatalf("got %+v", d)
	}
	if len(b.Pending()) != 0 {
		t.Fatal("request should be removed after decision")
	}
}

func TestExpiryIsExpiredNotDenied(t *testing.T) {
	b, _, _ := newTestBroker(50 * time.Millisecond)
	d, err := b.Submit(context.Background(), Request{Server: "s", Command: "ls"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Outcome != Expired {
		t.Fatalf("got %+v", d)
	}
}

func TestExpiryEmitsDecidedEvent(t *testing.T) {
	b, events, mu := newTestBroker(50 * time.Millisecond)
	go b.Submit(context.Background(), Request{Server: "s", Command: "ls"})
	// No waitForPending: with a 50 ms expiry the request may already be gone.
	got := waitForEvents(t, mu, events, 2)
	if len(got) != 2 || got[0].Kind != "pending" || got[1].Kind != "decided" || got[1].Decision.Outcome != Expired {
		t.Fatalf("events = %+v", got)
	}
}

func TestCancelWhilePendingRemovesRequest(t *testing.T) {
	b, _, _ := newTestBroker(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := b.Submit(ctx, Request{Server: "s", Command: "ls"}); errc <- err }()
	pending := waitForPending(t, b, 1)
	id := pending[0].ID
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if len(b.Pending()) != 0 {
		t.Fatal("cancelled request still pending")
	}
	if err := b.Decide(id, Decision{Outcome: Allowed}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("approve after cancel must be ErrNotFound, got %v", err)
	}
}

func TestCancelEmitsWithdrawnEvent(t *testing.T) {
	b, events, mu := newTestBroker(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := b.Submit(ctx, Request{Server: "s", Command: "ls"}); errc <- err }()
	waitForPending(t, b, 1)
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	got := waitForEvents(t, mu, events, 2)
	if len(got) != 2 || got[0].Kind != "pending" || got[1].Kind != "decided" ||
		got[1].Decision.Outcome != Withdrawn || got[1].Decision.Reason != "cancelled by client" {
		t.Fatalf("events = %+v", got)
	}
}

func TestSixthRequestRefusedUntilOneDecided(t *testing.T) {
	b, _, _ := newTestBroker(time.Minute)
	for i := 0; i < 5; i++ {
		go b.Submit(context.Background(), Request{Server: "s", Command: "ls"})
	}
	waitForPending(t, b, 5)
	if _, err := b.Submit(context.Background(), Request{Server: "s", Command: "ls"}); !errors.Is(err, ErrTooManyPending) {
		t.Fatalf("want ErrTooManyPending, got %v", err)
	}
	b.Decide(b.Pending()[0].ID, Decision{Outcome: Denied})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := b.Submit(ctx, Request{Server: "s", Command: "ls"}); errors.Is(err, ErrTooManyPending) {
		t.Fatal("slot freed but still refused")
	}
}

func TestDenyAllResolvesEverything(t *testing.T) {
	b, _, _ := newTestBroker(time.Minute)
	results := make(chan Decision, 3)
	for i := 0; i < 3; i++ {
		go func() { d, _ := b.Submit(context.Background(), Request{Server: "s", Command: "ls"}); results <- d }()
	}
	waitForPending(t, b, 3)
	b.DenyAll("cleared")
	for i := 0; i < 3; i++ {
		d := <-results
		if d.Outcome != Denied || d.Reason != "cleared" {
			t.Fatalf("got %+v", d)
		}
	}
}

func TestEventsEmitted(t *testing.T) {
	b, events, mu := newTestBroker(time.Minute)
	go b.Submit(context.Background(), Request{Server: "s", Command: "ls"})
	pending := waitForPending(t, b, 1)
	b.Decide(pending[0].ID, Decision{Outcome: Allowed})
	got := waitForEvents(t, mu, events, 2)
	if len(got) != 2 || got[0].Kind != "pending" || got[1].Kind != "decided" {
		t.Fatalf("events = %+v", got)
	}
}

// TestPendingEventAlwaysBeforeDecided is the regression test for the fix
// round 1 ordering bug: a request became visible to Pending()/Decide()/
// DenyAll() the instant Submit unlocked b.mu, which was before Submit's own
// "pending" OnEvent call had run, so a fast concurrent decision could emit
// "decided" first. OnEvent here blocks on the "pending" call until released;
// while blocked, DenyAll runs concurrently. The fix (an "announced" gate that
// every "decided" emitter waits on) must still yield events in the order
// [pending, decided].
func TestPendingEventAlwaysBeforeDecided(t *testing.T) {
	var mu sync.Mutex
	var events []Event
	release := make(chan struct{})
	blocked := make(chan struct{})

	b := New(Options{MaxPending: 5, Expiry: time.Minute, OnEvent: func(e Event) {
		if e.Kind == "pending" {
			close(blocked)
			<-release
		}
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}})

	done := make(chan Decision, 1)
	go func() {
		d, _ := b.Submit(context.Background(), Request{Server: "s", Command: "ls"})
		done <- d
	}()

	select {
	case <-blocked:
	case <-time.After(testWait):
		t.Fatal("timed out waiting for the pending OnEvent to block")
	}

	denyDone := make(chan struct{})
	go func() {
		b.DenyAll("cleared")
		close(denyDone)
	}()

	// Give DenyAll a chance to reach its announced-wait before releasing the
	// hook, so this actually exercises the race window rather than just
	// running DenyAll after the pending event has already landed.
	time.Sleep(20 * time.Millisecond)
	close(release)

	select {
	case <-denyDone:
	case <-time.After(testWait):
		t.Fatal("timed out waiting for DenyAll to finish")
	}
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0].Kind != "pending" || events[1].Kind != "decided" {
		t.Fatalf("events = %+v", events)
	}
}

func TestSubmitAlwaysAssignsFreshID(t *testing.T) {
	b, _, _ := newTestBroker(time.Minute)
	go b.Submit(context.Background(), Request{ID: "caller-supplied", Server: "s", Command: "ls"})
	pending := waitForPending(t, b, 1)
	if pending[0].ID == "caller-supplied" || pending[0].ID == "" {
		t.Fatalf("want a fresh ID, got %q", pending[0].ID)
	}
	b.Decide(pending[0].ID, Decision{Outcome: Denied})
}

func TestJSONTags(t *testing.T) {
	rb, err := json.Marshal(Request{ID: "x", TimeoutSec: 5, Target: "u@h:22"})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(rb); !strings.Contains(s, `"id":"x"`) || !strings.Contains(s, `"timeoutSec":5`) || !strings.Contains(s, `"target":"u@h:22"`) {
		t.Fatalf("Request tags: %s", s)
	}

	db, err := json.Marshal(Decision{Outcome: Denied, Reason: "no"})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(db); !strings.Contains(s, `"outcome":"denied"`) || !strings.Contains(s, `"reason":"no"`) {
		t.Fatalf("Decision tags: %s", s)
	}

	eb, err := json.Marshal(Event{Kind: "pending", Request: Request{ID: "x"}, Decision: Decision{Outcome: Allowed}})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(eb); !strings.Contains(s, `"kind":"pending"`) || !strings.Contains(s, `"request":{`) || !strings.Contains(s, `"decision":{`) {
		t.Fatalf("Event tags: %s", s)
	}
}

// Pasting only the command into a terminal would run a different command
// than the one approved: Send to tab is refused, and the request stays.
func TestSendToTabRefusedWithStdin(t *testing.T) {
	b, _, _ := newTestBroker(time.Minute)
	done := make(chan Decision, 1)
	go func() {
		d, _ := b.Submit(context.Background(), Request{Server: "s", Command: "cat > f", Stdin: "a\n"})
		done <- d
	}()
	r := waitForPending(t, b, 1)[0]
	if r.Stdin != "a\n" {
		t.Fatalf("pending request lost stdin: %+v", r)
	}
	if err := b.Decide(r.ID, Decision{Outcome: SentToTab}); !errors.Is(err, ErrSendToTabStdin) {
		t.Fatalf("got %v", err)
	}
	if len(b.Pending()) != 1 {
		t.Fatal("refused send-to-tab removed the request")
	}
	if err := b.Decide(r.ID, Decision{Outcome: Denied}); err != nil {
		t.Fatal(err)
	}
	if d := <-done; d.Outcome != Denied {
		t.Fatalf("outcome %v", d.Outcome)
	}
	b2, _ := json.Marshal(Request{Command: "ls"})
	if strings.Contains(string(b2), "stdin") {
		t.Fatalf("empty stdin not omitted: %s", b2)
	}
}

func TestDecideRefusesSendToTabForTransfer(t *testing.T) {
	b, _, _ := newTestBroker(time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.Submit(context.Background(), Request{Server: "s", Command: "upload 1 path to /srv", Transfer: &Transfer{Op: "upload", Root: "/p", Local: []string{"a"}, Remote: []string{"/srv"}}})
	}()
	r := waitForPending(t, b, 1)[0]
	if err := b.Decide(r.ID, Decision{Outcome: SentToTab}); !errors.Is(err, ErrSendToTabTransfer) {
		t.Fatalf("err = %v", err)
	}
	b.Decide(r.ID, Decision{Outcome: Denied})
	<-done
}

func secretsRequest() Request {
	return Request{Server: "s", Secrets: &Secrets{Path: "/srv/.env", Keys: []string{"A", "B"}}}
}

func TestRequestExpiryOverridesTheBrokers(t *testing.T) {
	b, _, _ := newTestBroker(50 * time.Millisecond)
	long := secretsRequest()
	long.Expiry = time.Minute
	done := make(chan Decision, 1)
	go func() { d, _ := b.Submit(context.Background(), long); done <- d }()
	id := waitForPending(t, b, 1)[0].ID
	if d, err := b.Submit(context.Background(), Request{Server: "s"}); err != nil || d.Outcome != Expired {
		t.Fatalf("a request with no expiry of its own: %+v %v", d, err)
	}
	if p := b.Pending(); len(p) != 1 || p[0].ID != id {
		t.Fatalf("the longer request is gone: %+v", p)
	}
	if err := b.Decide(id, Decision{Outcome: Denied}); err != nil {
		t.Fatal(err)
	}
	<-done
	// and the other way round
	short := secretsRequest()
	short.Expiry = 20 * time.Millisecond
	b, _, _ = newTestBroker(time.Minute)
	if d, err := b.Submit(context.Background(), short); err != nil || d.Outcome != Expired {
		t.Fatalf("%+v %v", d, err)
	}
	if raw, _ := json.Marshal(short); strings.Contains(strings.ToLower(string(raw)), "expiry") {
		t.Fatalf("the UI would see %s", raw)
	}
}

func TestValuesReachSubmitAndNotTheEvent(t *testing.T) {
	b, events, mu := newTestBroker(time.Minute)
	done := make(chan Decision, 1)
	go func() { d, _ := b.Submit(context.Background(), secretsRequest()); done <- d }()
	id := waitForPending(t, b, 1)[0].ID
	d := Decision{Outcome: Allowed, Values: map[string]string{"A": "marker-1", "B": "marker-2"}}
	if err := b.Decide(id, d); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.Outcome != Allowed || got.Values["A"] != "marker-1" || got.Values["B"] != "marker-2" {
		t.Fatalf("Submit got %+v", got)
	}
	for _, e := range waitForEvents(t, mu, events, 2) {
		if e.Decision.Values != nil {
			t.Fatalf("event %s carries values", e.Kind)
		}
	}
	if raw, _ := json.Marshal(d); strings.Contains(string(raw), "marker") {
		t.Fatalf("a decision marshals its values: %s", raw)
	}
}

func TestBadSecretsDecisionsLeaveTheRequestPending(t *testing.T) {
	b, events, mu := newTestBroker(time.Minute)
	done := make(chan Decision, 1)
	go func() { d, _ := b.Submit(context.Background(), secretsRequest()); done <- d }()
	id := waitForPending(t, b, 1)[0].ID
	for name, d := range map[string]Decision{
		"none":        {Outcome: Allowed},
		"missing":     {Outcome: Allowed, Values: map[string]string{"A": "marker"}},
		"extra":       {Outcome: Allowed, Values: map[string]string{"A": "marker", "B": "marker", "C": "marker"}},
		"wrong key":   {Outcome: Allowed, Values: map[string]string{"A": "marker", "C": "marker"}},
		"empty":       {Outcome: Allowed, Values: map[string]string{"A": "marker", "B": ""}},
		"line break":  {Outcome: Allowed, Values: map[string]string{"A": "marker", "B": "marker\nC=1"}},
		"send to tab": {Outcome: SentToTab},
		"unknown":     {Outcome: "bogus"},
	} {
		if err := b.Decide(id, d); err == nil || strings.Contains(err.Error(), "marker") {
			t.Errorf("%s: err = %v", name, err)
		}
		if len(b.Pending()) != 1 {
			t.Fatalf("%s: the request is gone", name)
		}
	}
	// A denial always works, and its values go nowhere.
	if err := b.Decide(id, Decision{Outcome: Denied, Values: map[string]string{"A": "marker"}}); err != nil {
		t.Fatal(err)
	}
	if d := <-done; d.Outcome != Denied || d.Values != nil {
		t.Fatalf("%+v", d)
	}
	if n := len(waitForEvents(t, mu, events, 2)); n != 2 {
		t.Fatalf("%d events", n)
	}
}

func TestValuesOnAnotherRequestAreRefused(t *testing.T) {
	b, _, _ := newTestBroker(time.Minute)
	done := make(chan Decision, 1)
	go func() { d, _ := b.Submit(context.Background(), Request{Server: "s", Command: "ls"}); done <- d }()
	id := waitForPending(t, b, 1)[0].ID
	for _, v := range []map[string]string{{"A": "x"}, {}} {
		if err := b.Decide(id, Decision{Outcome: Allowed, Values: v}); !errors.Is(err, ErrValuesNotAsked) {
			t.Fatalf("err = %v", err)
		}
	}
	if err := b.Decide(id, Decision{Outcome: Allowed}); err != nil {
		t.Fatal(err)
	}
	<-done
}
