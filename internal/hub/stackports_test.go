package hub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/rpc"
)

const stackDir = "/home/me/dev/app"

// portsFixture is an AI-visible "fs" with a client on each door.
type portsFixture struct {
	filesFixture
	mcp *rpc.Client
}

func portsHub(t *testing.T) portsFixture {
	t.Helper()
	fx, _ := aiFiles(t)
	t.Cleanup(fx.h.Close)
	return portsFixture{fx, startDoor(t, fx.h)}
}

func (fx portsFixture) params(ports ...string) map[string]any {
	return map[string]any{"requestId": "", "client": "agent", "server": "fs", "dir": stackDir, "ports": ports, "description": "the database"}
}

// ask sends openPorts and returns once it is pending.
func (fx portsFixture) ask(t *testing.T, p map[string]any) (broker.Request, chan error) {
	t.Helper()
	c := make(chan error, 1)
	go func() { c <- fx.mcp.Call(context.Background(), "openPorts", p, nil) }()
	waitPending(t, fx.h.Broker(), 1)
	return fx.h.Broker().Pending()[0], c
}

func (fx portsFixture) allow(t *testing.T, ports ...string) error {
	t.Helper()
	req, c := fx.ask(t, fx.params(ports...))
	if err := fx.c.Call(context.Background(), "decide", map[string]any{"id": req.ID, "outcome": "allowed"}, nil); err != nil {
		t.Fatal(err)
	}
	return portsReply(t, c)
}

func portsReply(t *testing.T, c chan error) error {
	t.Helper()
	select {
	case err := <-c:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("openPorts did not return")
		return nil
	}
}

func (fx portsFixture) edit(t *testing.T, fn func(s *config.Server)) {
	t.Helper()
	if err := config.Update(fx.store, fx.h.deps.MasterKey, func(f *config.File) error { fn(&f.Servers[0]); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := fx.h.Reload(); err != nil {
		t.Fatal(err)
	}
}

func pair(local, remote int) string { return strconv.Itoa(local) + ":" + strconv.Itoa(remote) }

// requests are the outcomes of the audited port requests.
func (fx portsFixture) requests(t *testing.T) (out []string) {
	t.Helper()
	_, recs := readAudit(t, fx.store)
	for _, r := range recs {
		if r["kind"] == "tunnel" && r["phase"] == "request" {
			out = append(out, r["outcome"].(string))
		}
	}
	return out
}

func TestOpenPorts(t *testing.T) {
	fx := portsHub(t)
	ctx := context.Background()
	a, b, echo := tunnelFreePort(t), tunnelFreePort(t), tunnelEcho(t)
	// A grant on the host does not answer it: ask returns only once it waits.
	if err := fx.h.SetAutoAllow("fs", "forever"); err != nil {
		t.Fatal(err)
	}
	req, c := fx.ask(t, fx.params(pair(a, echo), pair(b, echo)))
	if req.Ports == nil || req.Ports.Dir != stackDir || !reflect.DeepEqual(req.Ports.Ports, []config.PortForward{{Local: a, Remote: echo}, {Local: b, Remote: echo}}) {
		t.Fatalf("pending %+v", req)
	}
	if listening(a) {
		t.Fatal("open before the decision")
	}
	if err := fx.c.Call(ctx, "decide", map[string]any{"id": req.ID, "outcome": "sent_to_tab"}, nil); err == nil || err.Error() != broker.ErrSendToTabPorts.Error() {
		t.Fatalf("send to tab: %v", err)
	}
	if err := fx.c.Call(ctx, "decide", map[string]any{"id": req.ID, "outcome": "allowed"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := portsReply(t, c); err != nil {
		t.Fatal(err)
	}
	echoThrough(t, a)
	echoThrough(t, b)

	// The app lists them with their folder; the vault does not hold them.
	var rows []tunnelView
	if err := fx.c.Call(ctx, "tunnels.list", map[string]any{}, &rows); err != nil || len(rows) != 2 {
		t.Fatalf("%+v %v", rows, err)
	}
	for _, r := range rows {
		if r.Stack != stackDir || r.Status != "running" || r.Kind != "local" || r.TargetHost != "127.0.0.1" {
			t.Fatalf("%+v", r)
		}
	}
	if f, err := config.Load(fx.store); err != nil || len(f.Servers[0].Tunnels) != 0 {
		t.Fatalf("saved: %+v %v", f.Servers[0].Tunnels, err)
	}
	// A state note names the whole tunnel, since the app may not list it yet.
	for {
		st := waitNote(t, fx.notes, "tunnels.state", rows[0].ID)
		tn, _ := st["tunnel"].(map[string]any)
		if st["stack"] != stackDir || tn["kind"] != "local" || tn["targetPort"] != float64(echo) {
			t.Fatalf("%v", st)
		}
		if st["status"] == "running" {
			break
		}
	}

	// The same ports again need no card; the AI closes them, also while locked.
	if err := fx.mcp.Call(ctx, "openPorts", fx.params(pair(b, echo), pair(a, echo)), nil); err != nil {
		t.Fatal(err)
	}
	fx.h.Lock()
	echoThrough(t, a)
	var closed struct{ Closed int }
	if err := fx.mcp.Call(ctx, "closePorts", map[string]any{"server": "fs", "dir": "/home/me/dev/other"}, &closed); err != nil || closed.Closed != 0 {
		t.Fatalf("another stack: %+v %v", closed, err)
	}
	if err := fx.mcp.Call(ctx, "closePorts", map[string]any{"server": "fs", "dir": stackDir}, &closed); err != nil || closed.Closed != 2 {
		t.Fatalf("%+v %v", closed, err)
	}
	if listening(a) || listening(b) {
		t.Fatal("still open")
	}
	if rows := listTunnels(t, fx.filesFixture); len(rows) != 0 {
		t.Fatalf("%+v", rows)
	}
	if got := fx.requests(t); !reflect.DeepEqual(got, []string{"allowed"}) {
		t.Fatalf("audit %v", got)
	}
}

// A new list opens and closes only the difference.
func TestOpenPortsChangesTheStack(t *testing.T) {
	fx := portsHub(t)
	a, b, c, echo := tunnelFreePort(t), tunnelFreePort(t), tunnelFreePort(t), tunnelEcho(t)
	if err := fx.allow(t, pair(a, echo), pair(b, echo)); err != nil {
		t.Fatal(err)
	}
	keep, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(a)) // stays up across the change
	if err != nil {
		t.Fatal(err)
	}
	defer keep.Close()
	other := tunnelEcho(t)
	if err := fx.allow(t, pair(a, echo), pair(b, other), pair(c, echo)); err != nil {
		t.Fatal(err)
	}
	keep.Write([]byte("x"))
	keep.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := keep.Read(make([]byte, 1)); err != nil {
		t.Fatalf("a port that stays was reopened: %v", err)
	}
	for _, r := range listTunnels(t, fx.filesFixture) {
		if r.Status != "running" {
			t.Fatalf("%+v", r)
		}
	}
	echoThrough(t, b)
	echoThrough(t, c)
}

func TestOpenPortsAllOrNothing(t *testing.T) {
	fx := portsHub(t)
	a, echo := tunnelFreePort(t), tunnelEcho(t)
	busy, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	bp := busy.Addr().(*net.TCPAddr).Port
	want := "could not open 127.0.0.1:" + strconv.Itoa(bp) + ": port " + strconv.Itoa(bp) + " is already in use"
	if err := fx.allow(t, pair(a, echo), pair(bp, echo)); err == nil || err.Error() != want {
		t.Fatalf("%v", err)
	}
	if listening(a) {
		t.Fatal("half open")
	}
	if rows := listTunnels(t, fx.filesFixture); len(rows) != 0 {
		t.Fatalf("%+v", rows)
	}
	if got := fx.requests(t); !reflect.DeepEqual(got, []string{"error"}) {
		t.Fatalf("audit %v", got)
	}
}

// Refused before the broker: no card, no audit record.
func TestOpenPortsRefusedBeforeApproval(t *testing.T) {
	fx := portsHub(t)
	call := func(mod func(p map[string]any)) error {
		p := fx.params("5432")
		mod(p)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := fx.mcp.Call(ctx, "openPorts", p, nil)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil // it was accepted and waits
		}
		return err
	}
	for name, mod := range map[string]func(map[string]any){
		"bind address":   func(p map[string]any) { p["ports"] = []string{"0.0.0.0:5432:5432"} },
		"target host":    func(p map[string]any) { p["targetHost"] = "10.0.0.1" },
		"target in port": func(p map[string]any) { p["ports"] = []string{"5432:db:5432"} },
		"low port":       func(p map[string]any) { p["ports"] = []string{"80"} },
		"no ports":       func(p map[string]any) { p["ports"] = []string{} },
		"relative dir":   func(p map[string]any) { p["dir"] = "dev/app" },
		"bidi in dir":    func(p map[string]any) { p["dir"] = "/home/a\u202eb" },
		"no dir":         func(p map[string]any) { delete(p, "dir") },
		"description":    func(p map[string]any) { p["description"] = strings.Repeat("d", 501) },
		"hidden server":  func(p map[string]any) { p["server"] = "new" },
	} {
		if err := call(mod); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	same := func(map[string]any) {}
	if err := fx.h.SetAutoAllow("fs", "15m"); err != nil {
		t.Fatal(err)
	}
	fx.h.LockKeepAuto()
	if err := call(same); err == nil || err.Error() != ErrLocked.Error() {
		t.Errorf("soft lock with a grant: %v", err)
	}
	fx.h.Lock()
	if err := call(same); err == nil || err.Error() != ErrLocked.Error() {
		t.Errorf("hard lock: %v", err)
	}
	if n := len(fx.h.Broker().Pending()); n != 0 {
		t.Errorf("%d pending", n)
	}
	if got := fx.requests(t); len(got) != 0 {
		t.Errorf("audited %v", got)
	}
}

func TestOpenPortsNotAllowed(t *testing.T) {
	t.Run("denied", func(t *testing.T) {
		fx := portsHub(t)
		p := tunnelFreePort(t)
		req, c := fx.ask(t, fx.params(pair(p, 1)))
		fx.c.Call(context.Background(), "decide", map[string]any{"id": req.ID, "outcome": "denied", "reason": "no"}, nil)
		if err := portsReply(t, c); err == nil || err.Error() != "Denied by user: no" {
			t.Fatal(err)
		}
		if listening(p) || !reflect.DeepEqual(fx.requests(t), []string{"denied"}) {
			t.Fatalf("audit %v", fx.requests(t))
		}
	})
	t.Run("server changed", func(t *testing.T) {
		fx := portsHub(t)
		p := tunnelFreePort(t)
		req, c := fx.ask(t, fx.params(pair(p, 1)))
		fx.edit(t, func(s *config.Server) { s.User = "other" })
		fx.c.Call(context.Background(), "decide", map[string]any{"id": req.ID, "outcome": "allowed"}, nil)
		if err := portsReply(t, c); err == nil || err.Error() != ErrServerChanged.Error() || listening(p) {
			t.Fatal(err)
		}
	})
	t.Run("host key changed", func(t *testing.T) {
		fx := portsHub(t)
		req, c := fx.ask(t, fx.params(pair(tunnelFreePort(t), 1)))
		fx.edit(t, func(s *config.Server) { s.HostKey = "SHA256:other" })
		fx.c.Call(context.Background(), "decide", map[string]any{"id": req.ID, "outcome": "allowed"}, nil)
		if err := portsReply(t, c); err == nil || err.Error() != ErrServerChanged.Error() {
			t.Fatal(err)
		}
	})
	t.Run("expired", func(t *testing.T) {
		h, store := newHubExpiry(t, &fakeExec{}, 50*time.Millisecond)
		err := h.OpenPorts(context.Background(), OpenPortsRequest{Client: "agent", Server: "vis", Dir: stackDir, Ports: []string{"8080:80"}})
		if _, recs := readAudit(t, store); !errors.Is(err, ErrExpired) || len(recs) != 1 || recs[0]["outcome"] != "expired" || recs[0]["phase"] != "request" {
			t.Fatalf("%v %v", err, recs)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		fx := portsHub(t)
		p := fx.params(pair(tunnelFreePort(t), 1))
		p["requestId"] = "r1"
		_, c := fx.ask(t, p)
		fx.mcp.Call(context.Background(), "cancel", map[string]string{"requestId": "r1"}, nil)
		if err := portsReply(t, c); err == nil || len(fx.h.Broker().Pending()) != 0 || len(fx.requests(t)) != 0 {
			t.Fatalf("%v, audit %v", err, fx.requests(t))
		}
	})
}

// What ends or changes the Stack between two opens must leave nothing open,
// nor be reported as allowed.
func TestOpenPortsInterrupted(t *testing.T) {
	for name, c := range map[string]struct {
		during  func(t *testing.T, fx portsFixture, cancel func())
		outcome string
	}{
		"cancelled":    {func(_ *testing.T, _ portsFixture, cancel func()) { cancel() }, "approved_but_cancelled"},
		"closed by AI": {func(t *testing.T, fx portsFixture, _ func()) { fx.h.ClosePorts("fs", stackDir) }, "error"},
		"stopped in the app": {func(t *testing.T, fx portsFixture, _ func()) {
			fx.h.StopTunnel("fs", listTunnels(t, fx.filesFixture)[0].ID)
		}, "error"},
		"key changed":        {func(t *testing.T, fx portsFixture, _ func()) { fx.h.endServerTunnels("fs", "server changed") }, "error"},
		"hidden, then shown": {func(t *testing.T, fx portsFixture, _ func()) { fx.h.endStackTunnels("fs", "hidden") }, "error"},
		"changed, then locked": {func(t *testing.T, fx portsFixture, _ func()) {
			fx.h.endServerTunnels("fs", "server changed")
			fx.h.Lock()
		}, "error"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := portsHub(t)
			a, b, echo := tunnelFreePort(t), tunnelFreePort(t), tunnelEcho(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var once sync.Once
			afterPortOpened = func() { once.Do(func() { c.during(t, fx, cancel) }) }
			t.Cleanup(func() { afterPortOpened = nil })
			done := make(chan error, 1)
			go func() {
				done <- fx.h.OpenPorts(ctx, OpenPortsRequest{Client: "agent", Server: "fs", Dir: stackDir, Ports: []string{pair(a, echo), pair(b, echo)}})
			}()
			waitPending(t, fx.h.Broker(), 1)
			fx.h.Broker().Decide(fx.h.Broker().Pending()[0].ID, broker.Decision{Outcome: broker.Allowed})
			if err := portsReply(t, done); err == nil {
				t.Fatal("reported as open")
			}
			if listening(a) || listening(b) || len(listTunnels(t, fx.filesFixture)) != 0 {
				t.Fatalf("left open: %+v", listTunnels(t, fx.filesFixture))
			}
			if got := fx.requests(t); !reflect.DeepEqual(got, []string{c.outcome}) {
				t.Fatalf("audit %v", got)
			}
			// The second port must not open even for a moment: an edit's own
			// cleanup has already passed. One Stop leaves the others alone.
			starts, want := 0, 1
			if name == "stopped in the app" {
				want = 2
			}
			_, recs := readAudit(t, fx.store)
			for _, r := range recs {
				if r["phase"] == "start" {
					starts++
				}
			}
			if starts != want {
				t.Fatalf("%d ports were opened, want %d", starts, want)
			}
		})
	}
}

// An open can wait minutes for a host that never answers. Closing must not
// wait for it, and a second request for the same ports must not claim them.
func TestPortsOnASilentHost(t *testing.T) {
	fx := portsHub(t)
	a, b, echo := tunnelFreePort(t), tunnelFreePort(t), tunnelEcho(t)
	if err := fx.allow(t, pair(a, echo)); err != nil {
		t.Fatal(err)
	}
	fx.srv.Silence()
	fx.srv.DropConns()
	other := fx.params(pair(b, echo))
	other["dir"] = "/home/me/dev/other"
	req, c := fx.ask(t, other)
	if err := fx.c.Call(context.Background(), "decide", map[string]any{"id": req.ID, "outcome": "allowed"}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fx.srv.Silenced:
	case <-time.After(10 * time.Second):
		t.Fatal("no dial")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := fx.mcp.Call(ctx, "openPorts", other, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the same request while the first one dials: %v", err)
	}
	for _, dir := range []string{stackDir, "/home/me/dev/other"} {
		start := time.Now()
		if n := fx.h.ClosePorts("fs", dir); n != 1 || time.Since(start) > 2*time.Second {
			t.Fatalf("closed %d ports of %s in %v", n, dir, time.Since(start))
		}
	}
	fx.h.Registry().Close("fs")
	if err := portsReply(t, c); err == nil || listening(a) || listening(b) {
		t.Fatalf("%v", err)
	}
}

// A server change closes an AI's ports for good, rows included; the audit
// names the folder, and never the server's secrets.
func TestServerChangeEndsStackPorts(t *testing.T) {
	fx := portsHub(t)
	if err := config.Update(fx.store, fx.h.deps.MasterKey, func(f *config.File) (err error) {
		s := &f.Servers[0]
		s.EncSudoPassword, err = config.Encrypt(fx.h.deps.MasterKey, "fs/encSudoPassword", config.AADFor(f, *s, "encSudoPassword"), "hunter2-sudo")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.h.Reload(); err != nil {
		t.Fatal(err)
	}
	p, echo := tunnelFreePort(t), tunnelEcho(t)
	params := fx.params(pair(p, echo))
	params["description"] = "uses hunter2-sudo"
	req, c := fx.ask(t, params)
	fx.c.Call(context.Background(), "decide", map[string]any{"id": req.ID, "outcome": "allowed"}, nil)
	if err := portsReply(t, c); err != nil {
		t.Fatal(err)
	}
	if err := fx.h.DeleteServer("fs"); err != nil {
		t.Fatal(err)
	}
	if listening(p) || len(listTunnels(t, fx.filesFixture)) != 0 {
		t.Fatalf("%+v", listTunnels(t, fx.filesFixture))
	}
	raw, recs := readAudit(t, fx.store)
	var phases []string
	for _, r := range recs {
		if r["kind"] == "tunnel" {
			phases = append(phases, fmt.Sprint(r["phase"], " ", r["dir"]))
		}
	}
	slices.Sort(phases)
	if !reflect.DeepEqual(phases, []string{"end " + stackDir, "request " + stackDir, "start " + stackDir}) || strings.Contains(fmt.Sprint(raw), "hunter2") {
		t.Fatalf("%q\n%v", phases, raw)
	}
}

// A reconnect needs the server to be visible still, however it was hidden.
func TestStackPortStaysDownOnAHiddenServer(t *testing.T) {
	fastRetry(t)
	fx := portsHub(t)
	p := tunnelFreePort(t)
	if err := fx.allow(t, pair(p, tunnelEcho(t))); err != nil {
		t.Fatal(err)
	}
	id := listTunnels(t, fx.filesFixture)[0].ID
	fx.edit(t, func(s *config.Server) { s.AIVisible = false })
	fx.srv.DropConns()
	waitTunnel(t, fx.filesFixture, id, "error")
	if listening(p) {
		t.Fatal("back open")
	}
}

// Hiding a server takes back what the AI was given; a saved tunnel stays.
func TestHidingAServerClosesItsStackPorts(t *testing.T) {
	fx := portsHub(t)
	echo, mine, ai := tunnelEcho(t), tunnelFreePort(t), tunnelFreePort(t)
	id := saveTunnel(t, fx.filesFixture, "fs", map[string]any{"id": "", "kind": "local", "listenPort": mine, "targetHost": "127.0.0.1", "targetPort": echo})
	if err := fx.c.Call(context.Background(), "tunnels.start", map[string]any{"server": "fs", "id": id}, nil); err != nil {
		t.Fatal(err)
	}
	if err := fx.allow(t, pair(ai, echo)); err != nil {
		t.Fatal(err)
	}
	f, _ := config.Load(fx.store)
	s := f.Servers[0]
	if err := fx.c.Call(context.Background(), "servers.save", map[string]any{"original": "fs", "server": map[string]any{
		"name": "fs", "host": s.Host, "port": s.Port, "user": s.User, "auth": s.Auth, "keyPath": s.KeyPath, "aiVisible": false}}, nil); err != nil {
		t.Fatal(err)
	}
	if listening(ai) {
		t.Fatal("the AI's port is still open")
	}
	echoThrough(t, mine)
	if rows := listTunnels(t, fx.filesFixture); len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("%+v", rows)
	}
}

// An AI's port reconnects as a saved tunnel does, and Stop clears its row.
func TestStackPortReconnectsAndStops(t *testing.T) {
	fastRetry(t)
	fx := portsHub(t)
	p, echo := tunnelFreePort(t), tunnelEcho(t)
	if err := fx.allow(t, pair(p, echo)); err != nil {
		t.Fatal(err)
	}
	id := listTunnels(t, fx.filesFixture)[0].ID
	waitTunnel(t, fx.filesFixture, id, "running")
	fx.srv.DropConns()
	waitTunnel(t, fx.filesFixture, id, "running")
	echoThrough(t, p)
	fx.srv.RefuseAuth()
	fx.srv.DropConns()
	waitTunnel(t, fx.filesFixture, id, "error")
	if rows := listTunnels(t, fx.filesFixture); len(rows) != 1 || rows[0].Error != "connection failed" {
		t.Fatalf("%+v", rows)
	}
	sendNote(t, fx.w, "tunnels.stop", map[string]any{"server": "fs", "id": id})
	waitTunnel(t, fx.filesFixture, id, "stopped")
	if rows := listTunnels(t, fx.filesFixture); len(rows) != 0 {
		t.Fatalf("%+v", rows)
	}
}

func TestCLIApproverPorts(t *testing.T) {
	h, _ := newHubExpiry(t, &fakeExec{}, time.Minute)
	pw, out := startCLI(t, h)
	c := make(chan error, 1)
	go func() {
		c <- h.OpenPorts(context.Background(), OpenPortsRequest{Client: "agent", Server: "vis", Dir: stackDir, Ports: []string{"8080:80"}})
	}()
	waitOut(t, out, "127.0.0.1:8080 -> 80 on the server")
	pw.Write([]byte("s\n"))
	waitOut(t, out, broker.ErrSendToTabPorts.Error())
	pw.Write([]byte("d no\n"))
	if err := portsReply(t, c); err == nil || err.Error() != "Denied by user: no" {
		t.Fatal(err)
	}
}
