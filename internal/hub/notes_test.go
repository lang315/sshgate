package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/broker"
)

// queued lists what waits in n.
func queued(n *noteQueue) (methods []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, m := range n.q {
		methods = append(methods, m.method)
	}
	return methods
}

func wantQueued(t *testing.T, n *noteQueue, want ...string) {
	t.Helper()
	if got := queued(n); !reflect.DeepEqual(got, want) {
		t.Fatalf("queued %v, want %v", got, want)
	}
}

func TestNotesAroundALock(t *testing.T) {
	n := newNoteQueue(false)
	n.add("audit.appended", nil)
	n.add("autoAllow.off", nil)
	n.add("autoAllow.ran", nil)
	n.lock("idle")
	wantQueued(t, n, "autoAllow.off", "locked") // no command leaves after the lock
	n.add("autoAllow.ran", nil)
	n.add("audit.appended", nil)
	n.add("autoAllow.off", nil)
	wantQueued(t, n, "autoAllow.off", "locked", "autoAllow.off") // nor one added behind it
	n.lock("grantsEnded")
	wantQueued(t, n, "autoAllow.off", "locked", "autoAllow.off", "locked")
	n.unlock() // a "locked" that did not go out yet is no longer true
	n.add("audit.appended", nil)
	wantQueued(t, n, "autoAllow.off", "autoAllow.off", "audit.appended")
}

func TestNotesDropOnlyCommandsBehindASlowReader(t *testing.T) {
	n := newNoteQueue(false)
	for range maxCommandNotes + 10 {
		n.add("audit.appended", nil)
		n.add("autoAllow.off", nil)
	}
	n.lock("manual")
	if got := len(queued(n)); got != maxCommandNotes+10+1 {
		t.Fatalf("%d notes left", got)
	}
	n.unlock()
	for range maxCommandNotes + 10 {
		n.add("audit.appended", nil)
	}
	if got := len(queued(n)); got != 2*maxCommandNotes+10 {
		t.Fatalf("%d notes after the unlock", got)
	}
}

// flush returns once what was added before it is written, and no later.
func TestNotesFlush(t *testing.T) {
	n := newNoteQueue(false)
	sending, release := make(chan string), make(chan struct{})
	go n.run(func(method string, _ any) { sending <- method; <-release })
	n.add("a", nil)
	<-sending // being written now, no longer in q
	flushed := make(chan struct{})
	go func() { n.flush(); close(flushed) }()
	select {
	case <-flushed:
		t.Fatal("flush did not wait for the note being written")
	case <-time.After(50 * time.Millisecond):
	}
	release <- struct{}{}
	<-flushed

	n.add("b", nil)
	<-sending
	done := make(chan struct{})
	go func() { n.flush(); close(done) }()
	n.close() // the door is gone: nobody will write b
	<-done
	release <- struct{}{}
}

// An unlock drops a "locked" that a flush waits for: the flush must notice.
func TestNotesUnlockWakesAFlush(t *testing.T) {
	n := newNoteQueue(false)
	n.lock("idle")
	done := make(chan struct{})
	go func() { n.flush(); close(done) }()
	time.Sleep(20 * time.Millisecond) // let it wait; done early, the test still holds
	n.unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("flush waits for a note that is gone")
	}
}

// The cap is on what waits, not on what was ever sent.
func TestNotesCapCountsOnlyWaitingCommands(t *testing.T) {
	n := newNoteQueue(false)
	sent := 0
	go n.run(func(string, any) { sent++ })
	defer n.close()
	for range 3 * maxCommandNotes {
		n.add("autoAllow.ran", nil)
		n.flush()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if sent != 3*maxCommandNotes {
		t.Fatalf("%d of %d sent", sent, 3*maxCommandNotes)
	}
}

// An app that stopped reading keeps no cancelled request pending, which would
// hold off the idle lock, and leaves no command of theirs in the hub's memory.
func TestAStalledAppKeepsNoRequestAndNoKey(t *testing.T) {
	h, _ := newHub(t, &fakeExec{})
	uiR, hubW := io.Pipe()
	hubR, uiW := io.Pipe()
	go ServeUIDoor(context.Background(), h, hubR, hubW)
	t.Cleanup(func() { uiR.Close(); uiW.Close(); hubW.Close() })
	// The write returns once the door serves; its reply is never read, so the pipe is stuck.
	if _, err := io.WriteString(uiW, `{"jsonrpc":"2.0","id":1,"method":"hello"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			if _, err := h.Exec(ctx, ExecRequest{Client: "c", Server: "vis", Command: "marker-command"}); err == nil || errors.Is(err, broker.ErrTooManyPending) {
				t.Errorf("want a cancelled request, got %v", err)
			}
			cancel()
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a cancelled request waits for the app")
	}
	n := h.notes.Load()
	n.mu.Lock()
	b, err := json.Marshal(func() (params []any) {
		for _, m := range n.q {
			params = append(params, m.params)
		}
		return params
	}())
	n.mu.Unlock()
	// The first request's "pending" may be the note being written, so its "decided" is whole.
	if c := strings.Count(string(b), "marker-command"); err != nil || c > 1 {
		t.Fatalf("%d commands wait, %v", c, err)
	}
	if h.lockIfIdle(0); !h.Locked() {
		t.Fatal("the idle lock did not zero the key")
	}
}

// A request the app read from the pending method, and decided before its note
// went out, must still be reported decided: else its card never goes away.
func TestNotesDecidedOutlivesItsPending(t *testing.T) {
	n := newNoteQueue(false)
	r := broker.Request{ID: "r1", Command: "id"}
	n.approval(broker.Event{Kind: "pending", Request: r})
	n.add("autoAllow.off", nil)
	n.approval(broker.Event{Kind: "decided", Request: r})
	wantQueued(t, n, "autoAllow.off", "decided")
	if b, _ := json.Marshal(n.q[1].params); !strings.Contains(string(b), `"id":"r1"`) {
		t.Fatalf("%s", b)
	}
}

// The record of a soft lock is on disk before the app is told of the lock.
func TestSoftLockIsAuditedBeforeItsNote(t *testing.T) {
	h, _ := newHub(t, &fakeExec{})
	if err := h.SetAutoAllow("vis", "15m"); err != nil {
		t.Fatal(err)
	}
	n, release := h.openNotes() // nobody writes its notes
	defer release()
	records := 0
	h.o.Audit.OnAppend(func(int, json.RawMessage) { records++; wantQueued(t, n) })
	h.LockKeepAuto()
	if wantQueued(t, n, "locked"); records != 1 {
		t.Fatalf("%d records", records)
	}
}

// A reader that stopped reading holds up no lock and no grant change, and
// hears of them in order once it reads again.
func TestAStalledReaderBlocksNoLock(t *testing.T) {
	h, _ := newHub(t, &fakeExec{})
	got, stalled := make(chan string, 64), make(chan struct{})
	defer watchNotes(h, func(method string, params any) {
		<-stalled
		if !commandNote(method) {
			got <- fmt.Sprint(method, params)
		}
	})()
	done := make(chan error, 1)
	go func() {
		for _, mode := range []string{"15m", "off", "forever"} {
			if err := h.SetAutoAllow("vis", mode); err != nil {
				done <- err
				return
			}
		}
		h.LockKeepAuto()
		h.Lock()
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the hub waits for the reader")
	}
	close(stalled)
	for _, want := range []string{
		"autoAllow.offmap[reason:turned off server:vis]",
		"lockedmap[reason:manual]", // soft
		"lockedmap[reason:manual]", // hard
		"autoAllow.offmap[reason:locked server:vis]",
	} {
		select {
		case g := <-got:
			if g != want {
				t.Fatalf("got %q, want %q", g, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %q", want)
		}
	}
}

// What a request causes reaches the app before the request's reply: else a
// late "auto-allow is off" could follow the list that shows it on.
func TestNotesPrecedeTheReply(t *testing.T) {
	h, _ := newHub(t, &fakeExec{})
	c, notes := startUIRaw(t, h)
	if err := c.Call(context.Background(), "status", nil, nil); err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		if err := c.Call(context.Background(), "servers.setAutoAllow", map[string]string{"server": "vis", "mode": "15m"}, nil); err != nil {
			t.Fatal(err)
		}
		if err := c.Call(context.Background(), "servers.setAutoAllow", map[string]string{"server": "vis", "mode": "off"}, nil); err != nil {
			t.Fatal(err)
		}
		off := 0
		for len(notes) > 0 {
			if n := <-notes; n.method == "autoAllow.off" {
				off++
			}
		}
		if off != 1 {
			t.Fatalf("round %d: %d off notes before the reply", i, off)
		}
	}
}
