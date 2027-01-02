package hub

import (
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fastRetry shortens the reconnect loop's clock for one test. Call it before
// tunnelsHub, which reads the clock once.
func fastRetry(t *testing.T) { retryAfter(t, 10*time.Millisecond) }

func retryAfter(t *testing.T, wait time.Duration) {
	tick, first := tunnelTick, tunnelRetryFirst
	tunnelTick, tunnelRetryFirst = 10*time.Millisecond, wait
	t.Cleanup(func() { tunnelTick, tunnelRetryFirst = tick, first })
}

// waitTunnel waits for id's tunnels.state to say status, and returns it.
func waitTunnel(t *testing.T, fx filesFixture, id, status string) map[string]any {
	t.Helper()
	for {
		if st := waitNote(t, fx.notes, "tunnels.state", id); st["status"] == status {
			return st
		}
	}
}

// startEcho saves and starts a tunnel of kind to an echo server and returns
// its id and the port to reach it on.
func startEcho(t *testing.T, fx filesFixture, kind string) (string, int) {
	t.Helper()
	lp := tunnelFreePort(t)
	id := saveTunnel(t, fx, "fs", map[string]any{"id": "", "kind": kind, "listenPort": lp, "targetHost": "127.0.0.1", "targetPort": tunnelEcho(t)})
	if err := fx.c.Call(context.Background(), "tunnels.start", map[string]any{"server": "fs", "id": id}, nil); err != nil {
		t.Fatal(err)
	}
	waitTunnel(t, fx, id, "running")
	echoThrough(t, lp)
	return id, lp
}

func listening(port int) bool {
	c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err == nil {
		c.Close()
	}
	return err == nil
}

func TestTunnelReconnects(t *testing.T) {
	for _, kind := range []string{"local", "remote"} {
		t.Run(kind, func(t *testing.T) {
			fastRetry(t)
			fx := tunnelsHub(t)
			id, lp := startEcho(t, fx, kind)
			for range 2 {
				fx.srv.DropConns()
				waitTunnel(t, fx, id, "reconnecting")
				waitTunnel(t, fx, id, "running")
				echoThrough(t, lp)
			}
			_, recs := readAudit(t, fx.store)
			var got []string
			for _, r := range recs {
				if r["kind"] == "tunnel" {
					reason, _ := r["reason"].(string)
					got = append(got, strings.TrimSuffix(r["phase"].(string)+":"+reason, ":"))
				}
			}
			if s := strings.Join(got, "|"); s != "start|end:connection lost, reconnecting|start|end:connection lost, reconnecting|start" {
				t.Fatalf("audit %s", s)
			}
		})
	}
}

// While the vault is locked the hub holds no secret to dial with, so it must
// not try; the unlock brings the tunnel back.
func TestTunnelReconnectWaitsForUnlock(t *testing.T) {
	fastRetry(t)
	fx := tunnelsHub(t)
	id, lp := startEcho(t, fx, "local")
	fx.h.Lock()
	before := fx.srv.Conns()
	fx.srv.DropConns()
	for st := waitTunnel(t, fx, id, "reconnecting"); st["error"] != "reconnects after unlock"; st = waitTunnel(t, fx, id, "reconnecting") {
	}
	time.Sleep(100 * time.Millisecond) // ten ticks
	if n := fx.srv.Conns(); n != before || listening(lp) {
		t.Fatalf("dialled while locked: %d connections, were %d", n, before)
	}
	if rows := listTunnels(t, fx); rows[0].Status != "reconnecting" {
		t.Fatalf("%+v", rows)
	}
	unlockForTest(fx.h)
	waitTunnel(t, fx, id, "running")
	echoThrough(t, lp)
}

func TestTunnelStopWhileReconnecting(t *testing.T) {
	fastRetry(t)
	fx := tunnelsHub(t)
	id, lp := startEcho(t, fx, "local")
	fx.h.Lock()
	fx.srv.DropConns()
	waitTunnel(t, fx, id, "reconnecting")
	// Stop works behind the lock, and an unlock does not bring it back.
	sendNote(t, fx.w, "tunnels.stop", map[string]any{"server": "fs", "id": id})
	waitTunnel(t, fx, id, "stopped")
	unlockForTest(fx.h)
	time.Sleep(100 * time.Millisecond)
	if listening(lp) {
		t.Fatal("listening after stop")
	}
}

// A reconnecting tunnel counts as running for start, save and delete.
func TestTunnelGuardsWhileReconnecting(t *testing.T) {
	retryAfter(t, time.Hour)
	fx := tunnelsHub(t)
	ctx := context.Background()
	id, lp := startEcho(t, fx, "local")
	fx.srv.DropConns()
	waitTunnel(t, fx, id, "reconnecting")
	refused := func(method string, params map[string]any, want string) {
		t.Helper()
		if err := fx.c.Call(ctx, method, params, nil); err == nil || err.Error() != want {
			t.Fatalf("%s while reconnecting: %v", method, err)
		}
	}
	refused("tunnels.start", map[string]any{"server": "fs", "id": id}, "the tunnel is already running")
	refused("tunnels.save", map[string]any{"server": "fs", "tunnel": map[string]any{"id": id, "kind": "dynamic", "listenPort": lp}}, "stop the tunnel first")
	if err := fx.c.Call(ctx, "tunnels.delete", map[string]any{"server": "fs", "id": id}, nil); err != nil {
		t.Fatal(err)
	}
	waitTunnel(t, fx, id, "stopped")
}

// A stop that lands after the reconnect's dial must close what it goes on to bind.
func TestTunnelStopDuringReconnectDial(t *testing.T) {
	fastRetry(t)
	fx := tunnelsHub(t)
	id, lp := startEcho(t, fx, "local")
	dialed := make(chan struct{})
	afterTunnelDialed = func() { fx.h.StopTunnel("fs", id); close(dialed) }
	t.Cleanup(func() { afterTunnelDialed = nil })
	fx.srv.DropConns()
	select {
	case <-dialed:
	case <-time.After(10 * time.Second):
		t.Fatal("no reconnect")
	}
	waitTunnel(t, fx, id, "stopped")
	time.Sleep(50 * time.Millisecond)
	if listening(lp) {
		t.Fatal("listening after a stop that raced the reconnect")
	}
	fx.h.Close() // the loop is gone before the seam is reset
}

func TestTunnelReconnectGivesUp(t *testing.T) {
	t.Run("login refused", func(t *testing.T) {
		fastRetry(t)
		fx := tunnelsHub(t)
		ids := make([]string, 3) // one connection, so one login between them
		for i := range ids {
			ids[i], _ = startEcho(t, fx, "local")
		}
		fx.srv.RefuseAuth()
		fx.srv.DropConns()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			failed := 0
			for _, r := range listTunnels(t, fx) {
				if r.Status == "error" && r.Error == "connection failed" {
					failed++
				}
			}
			if failed == len(ids) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%+v", listTunnels(t, fx))
			}
		}
		time.Sleep(100 * time.Millisecond)
		if n := fx.srv.AuthTries(); n != 1 {
			t.Fatalf("%d login attempts, want 1: more could lock the account", n)
		}
	})
	// A server may hang up on a bad login instead of refusing it.
	t.Run("hangs up on the login", func(t *testing.T) {
		fastRetry(t)
		fx := tunnelsHub(t)
		id, _ := startEcho(t, fx, "local")
		fx.srv.HangUpOnAuth()
		fx.srv.DropConns()
		if st := waitTunnel(t, fx, id, "error"); st["error"] != "connection failed" {
			t.Fatalf("%v", st)
		}
		if n := fx.srv.AuthTries(); n != 1 {
			t.Fatalf("%d login attempts, want 1", n)
		}
	})
	t.Run("host key changed", func(t *testing.T) {
		fastRetry(t)
		fx := tunnelsHub(t)
		id, _ := startEcho(t, fx, "local")
		fx.srv.RotateHostKey(t)
		fx.srv.DropConns()
		if st := waitTunnel(t, fx, id, "error"); st["error"] != "host key changed" {
			t.Fatalf("%v", st)
		}
	})
	t.Run("port taken", func(t *testing.T) {
		fastRetry(t)
		fx := tunnelsHub(t)
		id, lp := startEcho(t, fx, "local")
		fx.h.Lock()
		fx.srv.DropConns()
		waitTunnel(t, fx, id, "reconnecting")
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(lp))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		unlockForTest(fx.h)
		if st := waitTunnel(t, fx, id, "error"); st["error"] != "port "+strconv.Itoa(lp)+" is already in use" {
			t.Fatalf("%v", st)
		}
	})
	t.Run("server edited", func(t *testing.T) {
		retryAfter(t, time.Hour)
		fx := tunnelsHub(t)
		id, _ := startEcho(t, fx, "local")
		fx.srv.DropConns()
		waitTunnel(t, fx, id, "reconnecting")
		if err := fx.c.Call(context.Background(), "servers.forgetHostKey", map[string]any{"name": "fs"}, nil); err != nil {
			t.Fatal(err)
		}
		if st := waitTunnel(t, fx, id, "error"); st["error"] != "server changed" {
			t.Fatalf("%v", st)
		}
	})
}

// The server can hold the old port until it notices the dead session, so a
// refused remote forward is retried, but only on a reconnect.
func TestTunnelRemoteRefusedOnReconnect(t *testing.T) {
	fastRetry(t)
	fx := tunnelsHub(t)
	id, lp := startEcho(t, fx, "remote")
	fx.h.Lock()
	fx.srv.DropConns()
	waitTunnel(t, fx, id, "reconnecting")
	for listening(lp) { // the server side closes its listener in its own time
		time.Sleep(5 * time.Millisecond)
	}
	held, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(lp))
	if err != nil {
		t.Fatal(err)
	}
	before := fx.srv.Conns()
	unlockForTest(fx.h)
	for deadline := time.Now().Add(5 * time.Second); fx.srv.Conns() == before; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no reconnect")
		}
	}
	time.Sleep(50 * time.Millisecond)
	if rows := listTunnels(t, fx); rows[0].Status != "reconnecting" {
		t.Fatalf("%+v", rows)
	}
	held.Close()
	waitTunnel(t, fx, id, "running")
	echoThrough(t, lp)
}

// A host that accepts connections and never answers must not hold up the
// others: an edit or a delete of it cuts the reconnect's dial short.
func TestTunnelReconnectToASilentHost(t *testing.T) {
	fastRetry(t)
	fx := tunnelsHub(t)
	id, _ := startEcho(t, fx, "local")
	fx.srv.Silence()
	fx.srv.DropConns()
	waitTunnel(t, fx, id, "reconnecting")
	select {
	case <-fx.srv.Silenced: // the reconnect is waiting for the handshake
	case <-time.After(10 * time.Second):
		t.Fatal("no reconnect")
	}
	done := make(chan error, 1)
	go func() { done <- fx.h.DeleteServer("fs") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the delete waits for the silent host")
	}
}

// A reconnect loop is not UI activity: the vault still locks on idle.
func TestTunnelReconnectDoesNotHoldIdleLock(t *testing.T) {
	fastRetry(t)
	fx := tunnelsHub(t)
	id, _ := startEcho(t, fx, "local")
	fx.h.mu.Lock()
	fx.h.lastActivity = time.Now().Add(-time.Hour)
	at := fx.h.lastActivity
	fx.h.mu.Unlock()
	fx.srv.DropConns()
	waitTunnel(t, fx, id, "reconnecting")
	waitTunnel(t, fx, id, "running")
	fx.h.mu.Lock()
	same := fx.h.lastActivity.Equal(at)
	fx.h.mu.Unlock()
	if !same {
		t.Fatal("a reconnect counted as activity")
	}
	fx.h.lockIfIdle(15 * time.Minute)
	if !fx.h.Locked() {
		t.Fatal("did not lock")
	}
}

// Binding 127.0.0.1:P succeeds on macOS while another program holds P on
// every address, or on ::1, and then the two answer "localhost" in turns.
func TestTunnelPortClash(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", "[::]:0", "[::1]:0"} {
		t.Run(addr, func(t *testing.T) {
			fx := tunnelsHub(t)
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				t.Skip(err) // no IPv6 here
			}
			defer ln.Close()
			p := ln.Addr().(*net.TCPAddr).Port
			for _, kind := range []string{"local", "dynamic"} {
				tn := map[string]any{"id": "", "kind": kind, "listenPort": p}
				if kind == "local" {
					tn["targetHost"], tn["targetPort"] = "127.0.0.1", 1
				}
				id := saveTunnel(t, fx, "fs", tn)
				err := fx.c.Call(context.Background(), "tunnels.start", map[string]any{"server": "fs", "id": id}, nil)
				if err == nil || err.Error() != "port "+strconv.Itoa(p)+" is already in use" {
					t.Errorf("%s: %v", kind, err)
				}
			}
		})
	}
}
