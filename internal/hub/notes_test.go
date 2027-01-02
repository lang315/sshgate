package hub

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"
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
