package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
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

// A request keeps its place in the broker until the app was told of it, so an
// AI client cannot fill the hub's memory behind an app that stopped reading.
func TestAStalledAppBoundsTheRequestsWaiting(t *testing.T) {
	h, _ := newHub(t, &fakeExec{})
	uiR, hubW := io.Pipe()
	hubR, uiW := io.Pipe()
	go ServeUIDoor(context.Background(), h, hubR, hubW)
	t.Cleanup(func() { uiR.Close(); uiW.Close(); hubW.Close() })
	waitAuditSink(t, h)
	go io.WriteString(uiW, `{"jsonrpc":"2.0","id":1,"method":"hello"}`+"\n") // its reply is never read: the pipe is stuck
	refused := 0
	for range 20 {
		done := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			_, err := h.Exec(ctx, ExecRequest{Client: "c", Server: "vis", Command: "id"})
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, broker.ErrTooManyPending) {
				t.Fatalf("a request ended untold: %v", err)
			}
			refused++
		case <-time.After(200 * time.Millisecond): // cancelled long ago, and still in its place
		}
	}
	if refused != 15 {
		t.Fatalf("%d of 20 refused, want all but the broker's 5", refused)
	}
	h.notes.Load().mu.Lock()
	defer h.notes.Load().mu.Unlock()
	if n := len(h.notes.Load().q); n > 6 {
		t.Fatalf("%d notes wait", n)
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
