package view

import (
	"context"
	"testing"

	"github.com/lang315/sshgate/app/hubapi"
	"github.com/lang315/sshgate/app/model"
)

// hold makes method's next calls wait; the returned func lets new calls
// through, and release answers the waiting ones.
func hold(d *fakeDoor, method string) (pass, release func()) {
	gate := make(chan struct{})
	d.set(func() { d.gates = map[string]chan struct{}{method: gate} })
	return func() { d.set(func() { d.gates = nil }) }, func() { close(gate) }
}

func lockThenUnlock(t *testing.T, a *App, tt *tester, d *fakeDoor) {
	t.Helper()
	st := d.status
	d.set(func() { d.status.Locked = true })
	note(t, a, tt, "locked", map[string]string{"reason": "manual"})
	if a.Screen() != model.ScreenLocked {
		t.Fatal(a.Screen())
	}
	d.set(func() { d.status = st })
	a.Update(a.refresh)
	tt.flush()
	if a.Screen() != model.ScreenReady {
		t.Fatal(a.Screen())
	}
}

// The hub answers each request on its own goroutine, so an older host list
// may land last.
func TestOlderHostListLandingLastIsDropped(t *testing.T) {
	d := &fakeDoor{status: hubapi.Status{HasVault: true}, servers: []hubapi.Server{{Name: "old"}}}
	a, tt, _, _ := newApp(t, d)
	tt.flush()
	pass, release := hold(d, "servers")
	a.Update(a.reloadServers)
	tt.flush()
	pass()
	d.set(func() { d.servers = []hubapi.Server{{Name: "new"}} })
	a.Update(a.reloadServers)
	tt.flush()
	release()
	tt.flush()
	if s := a.Servers(); len(s) != 1 || s[0].Name != "new" {
		t.Fatalf("%+v", s)
	}
}

// A lock drops what was asked before it, even when the answer comes after
// the unlock: here it would end the busy state of a newer write.
func TestAnswerFromBeforeALockIsDroppedAfterTheUnlock(t *testing.T) {
	a, tt, _, d := inboundApp(t, devPhone)
	enterInbound(t, tt)
	write := func(h *hubapi.Client) error { return h.InboundDelete(context.Background(), "nobody") }
	_, release := hold(d, "inbound.delete")
	oldDone, newDone := false, false
	a.Update(func() { a.inboundWrite(write, func() { oldDone = true }) })
	tt.flush()
	lockThenUnlock(t, a, tt, d)
	_, releaseNew := hold(d, "inbound.delete")
	a.Update(func() { a.inboundWrite(write, func() { newDone = true }) })
	tt.flush()
	release()
	tt.flush()
	if oldDone || !a.inbound.busy {
		t.Fatalf("old answer applied: done %v, busy %v", oldDone, a.inbound.busy)
	}
	releaseNew()
	tt.flush()
	if !newDone || a.inbound.busy {
		t.Fatalf("new answer lost: done %v, busy %v", newDone, a.inbound.busy)
	}
}

// Adding a device answers only its own dialog, not one opened since.
func TestLateDeviceAnswerLeavesANewDialogOpen(t *testing.T) {
	a, tt, _, d := inboundApp(t)
	enterInbound(t, tt)
	first := &newDeviceState{name: "a", key: "ssh-ed25519 AAAAA", ip: "100.64.0.5"}
	_, release := hold(d, "inbound.add")
	a.Update(func() { a.newDev = first; a.addDevice(first) })
	tt.flush()
	second := &newDeviceState{name: "typing"}
	a.Update(func() { a.newDev = second })
	tt.flush()
	release()
	tt.flush()
	if a.newDev != second {
		t.Fatal("the new dialog was closed")
	}
}

func TestWhileScreenEndsWithAHubStopToo(t *testing.T) {
	a, tt, _, _ := newApp(t, &fakeDoor{status: hubapi.Status{HasVault: true}})
	tt.flush()
	hub, screen := a.whileHub(), a.whileScreen()
	if !hub() || !screen() {
		t.Fatal("late at once")
	}
	a.hubGen++
	if hub() || screen() {
		t.Fatal("an answer from a stopped hub still counts")
	}
}
