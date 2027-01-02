package hub

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/rpc"
	"github.com/lang315/sshgate/internal/sshx"
	"github.com/lang315/sshgate/internal/tunnel"
	"golang.org/x/crypto/ssh"
)

// liveTunnel is a tunnel that is starting, running, reconnecting, or ended
// with an error (kept so tunnels.list can show why). A stopped tunnel has no
// entry.
type liveTunnel struct {
	server  string
	def     config.Tunnel
	target  string // user@host:port it started on; a reconnect goes nowhere else
	hostKey string // the pin it started on
	status  string // starting, running, reconnecting, error
	err     string // why it ended, or what a reconnect waits for
	fwd     *tunnel.Forward
	notify  *time.Timer   // pending conns-only tunnels.state
	ended   chan struct{} // closed by endTunnel
	stack   string        // the Stack's folder for one the AI asked for, never saved; "" for a saved one
}

// record starts an audit record of lt.
func (lt *liveTunnel) record(phase string) broker.TunnelRecord {
	return broker.TunnelRecord{Phase: phase, Server: lt.server, Target: lt.target, ID: lt.def.ID, TunnelKind: lt.def.Kind,
		Listen: listenAddr(lt.def), To: toAddr(lt.def), Dir: lt.stack}
}

// active is a tunnel that runs, or will unless it is stopped. The caller
// holds ts.mu.
func (lt *liveTunnel) active() bool {
	return lt.status == "starting" || lt.status == "running" || lt.status == "reconnecting"
}

// Lock order: evMu, then mu; never take evMu while holding mu. evMu
// serialises every tunnel state change's audit record and tunnels.state
// with every other's, so both go out in the order the changes happened. It
// is held across fwd.Close, audit, and the sink, and nothing under it takes
// h.mu. mu guards live, every liveTunnel field, redial, and waiters.
type tunnelSet struct {
	evMu    sync.Mutex
	mu      sync.Mutex
	live    map[string]*liveTunnel  // server + "\x00" + id
	redial  map[string]*redialState // by server, while its tunnels reconnect
	waiters map[*ssh.Client]chan struct{}
	sink    func(tunnelState)
	sinkGen uint64

	// For openPorts (stackports.go): a turn per server, and counts of what
	// ended a server's tunnels, or one Stack's, while it opened ports.
	opening map[string]chan struct{}
	cuts    map[string]int // by server, and by server + "\x00" + dir

	tick, retryFirst time.Duration // see tunnelretry.go
}

type tunnelState struct {
	Server string `json:"server"`
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	Conns  int    `json:"conns"`
	// Set for a Stack tunnel, which no tunnels.list the app has may name yet.
	Stack  string         `json:"stack,omitempty"`
	Tunnel *config.Tunnel `json:"tunnel,omitempty"`
}

func newTunnelSet() *tunnelSet {
	return &tunnelSet{live: map[string]*liveTunnel{}, redial: map[string]*redialState{}, opening: map[string]chan struct{}{}, cuts: map[string]int{}, waiters: map[*ssh.Client]chan struct{}{}, tick: tunnelTick, retryFirst: tunnelRetryFirst}
}

// clientDone returns a channel closed when client.Wait returns, starting the
// one waiter goroutine per client (called where mu is not held).
func (ts *tunnelSet) clientDone(c *ssh.Client) <-chan struct{} {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ch, ok := ts.waiters[c]; ok {
		return ch
	}
	ch := make(chan struct{})
	ts.waiters[c] = ch
	go func() {
		c.Wait()
		ts.mu.Lock()
		delete(ts.waiters, c)
		ts.mu.Unlock()
		close(ch)
	}()
	return ch
}

func tunnelKey(server, id string) string { return server + "\x00" + id }

func (lt *liveTunnel) state() tunnelState {
	st := tunnelState{Server: lt.server, ID: lt.def.ID, Status: lt.status, Error: lt.err}
	if lt.fwd != nil && lt.status == "running" {
		st.Conns = lt.fwd.Conns()
	}
	if lt.stack != "" {
		def := lt.def
		st.Stack, st.Tunnel = lt.stack, &def
	}
	return st
}

// setSink works like the hub's setLockSink.
func (ts *tunnelSet) setSink(f func(tunnelState)) (release func()) {
	ts.mu.Lock()
	ts.sink = f
	ts.sinkGen++
	gen := ts.sinkGen
	ts.mu.Unlock()
	return func() {
		ts.mu.Lock()
		if ts.sinkGen == gen {
			ts.sink = nil
		}
		ts.mu.Unlock()
	}
}

// emit sends server's tunnel id's current state ("stopped" once it has no
// entry). The caller holds evMu, so emits are ordered and never stale.
func (ts *tunnelSet) emit(server, id string) {
	ts.mu.Lock()
	sink := ts.sink
	st := tunnelState{Server: server, ID: id, Status: "stopped"}
	if lt := ts.live[tunnelKey(server, id)]; lt != nil {
		st = lt.state()
	}
	ts.mu.Unlock()
	if sink != nil {
		sink(st)
	}
}

// connsChanged sends at most one conns-only tunnels.state a second.
func (ts *tunnelSet) connsChanged(key string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	lt := ts.live[key]
	if lt == nil || lt.notify != nil {
		return
	}
	lt.notify = time.AfterFunc(time.Second, func() {
		ts.evMu.Lock()
		defer ts.evMu.Unlock()
		ts.mu.Lock()
		cur := ts.live[key]
		if cur != lt {
			ts.mu.Unlock()
			return
		}
		lt.notify = nil
		ts.mu.Unlock()
		ts.emit(lt.server, lt.def.ID)
	})
}

// endTunnel stops lt if it is still the live entry for its key, whether it is
// running, reconnecting or still starting (a dial in flight has no fwd yet, so there is
// nothing to Close there, but the entry must still be ended rather than
// left to finish invisibly against a deleted or edited server). reason ""
// means stopped by the author (entry removed); anything else leaves an
// error entry, so a StartTunnel still in flight can see why it was cut off.
func (h *Hub) endTunnel(lt *liveTunnel, reason string) {
	ts := h.tunnels
	key := tunnelKey(lt.server, lt.def.ID)
	ts.evMu.Lock()
	defer ts.evMu.Unlock()
	ts.mu.Lock()
	if ts.live[key] != lt || !lt.active() {
		ts.mu.Unlock()
		return
	}
	close(lt.ended)
	if lt.notify != nil {
		lt.notify.Stop()
		lt.notify = nil
	}
	fwd := lt.fwd // nil while starting or reconnecting
	if reason == "" {
		delete(ts.live, key)
		lt.status = "stopped"
	} else {
		lt.status, lt.err = "error", reason
	}
	ts.mu.Unlock()
	conns := 0
	if fwd != nil {
		fwd.Close()
		conns = fwd.Total()
	}
	auditReason := reason
	if auditReason == "" {
		auditReason = "stopped"
	}
	r := lt.record("end")
	r.Conns, r.Reason = conns, auditReason
	h.auditTunnel(r)
	ts.emit(lt.server, lt.def.ID)
}

// startCutOff is StartTunnel's answer once lt was ended while starting:
// the reason for an error entry, nothing when the author stopped it (the
// row then shows "stopped", not an error). The caller holds ts.mu.
func startCutOff(lt *liveTunnel) error {
	if lt.status == "error" {
		return errors.New(lt.err)
	}
	return nil
}

// endServer ends every running tunnel of server with reason. Callers run it
// before closing the server's connection, as with file jobs.
func (h *Hub) endServerTunnels(server, reason string) {
	for _, lt := range h.tunnels.cut(server, func(lt *liveTunnel) bool { return lt.server == server }) {
		h.endTunnel(lt, reason)
		if lt.stack != "" { // its row is nowhere else, and nobody can start it again
			h.forgetTunnel(lt)
		}
	}
}

func (h *Hub) endAllTunnels(reason string) {
	h.tunnels.mu.Lock()
	lts := make([]*liveTunnel, 0, len(h.tunnels.live))
	for _, lt := range h.tunnels.live {
		lts = append(lts, lt)
	}
	h.tunnels.mu.Unlock()
	for _, lt := range lts {
		h.endTunnel(lt, reason)
	}
}

func (h *Hub) auditTunnel(r broker.TunnelRecord) {
	if h.audit != nil {
		r.Time = time.Now()
		_ = h.audit.WriteTunnel(r)
	}
}

func (h *Hub) logTunnel(server, id string, detail error) {
	if detail != nil {
		fmt.Fprintf(os.Stderr, "tunnel %s/%s: %v\n", server, id, detail)
	}
}

func listenAddr(t config.Tunnel) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(t.ListenPort))
}

func toAddr(t config.Tunnel) string {
	if t.Kind == "dynamic" {
		return ""
	}
	return net.JoinHostPort(t.TargetHost, strconv.Itoa(t.TargetPort))
}

func newTunnelID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// savedTunnel finds server's tunnel id in the loaded store.
func (h *Hub) savedTunnel(server, id string) (config.Tunnel, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.deps.File == nil {
		return config.Tunnel{}, false
	}
	for _, s := range h.deps.File.Servers {
		if s.Name == server {
			for _, t := range s.Tunnels {
				if t.ID == id {
					return t, true
				}
			}
		}
	}
	return config.Tunnel{}, false
}

type tunnelView struct {
	Server string `json:"server"`
	config.Tunnel
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	Conns  int    `json:"conns"`
	Stack  string `json:"stack,omitempty"` // a Stack tunnel's folder; "" for a saved tunnel
}

func (h *Hub) listTunnels() []tunnelView {
	out := []tunnelView{}
	h.mu.Lock()
	var defs []tunnelView
	if h.deps.File != nil && h.deps.File.KDF != nil {
		for _, s := range h.deps.File.Servers {
			for _, t := range s.Tunnels {
				defs = append(defs, tunnelView{Server: s.Name, Tunnel: t, Status: "stopped"})
			}
		}
	}
	h.mu.Unlock()
	h.tunnels.mu.Lock()
	defer h.tunnels.mu.Unlock()
	for _, v := range defs {
		if lt := h.tunnels.live[tunnelKey(v.Server, v.ID)]; lt != nil {
			st := lt.state()
			v.Status, v.Error, v.Conns = st.Status, st.Error, st.Conns
		}
		out = append(out, v)
	}
	saved := len(out)
	for _, lt := range h.tunnels.live {
		if lt.stack != "" {
			st := lt.state()
			out = append(out, tunnelView{Server: lt.server, Tunnel: lt.def, Status: st.Status, Error: st.Error, Conns: st.Conns, Stack: lt.stack})
		}
	}
	slices.SortFunc(out[saved:], func(a, b tunnelView) int {
		return cmp.Or(cmp.Compare(a.Server, b.Server), cmp.Compare(a.Stack, b.Stack), cmp.Compare(a.ListenPort, b.ListenPort))
	})
	return out
}

func (h *Hub) tunnelRunning(server, id string) bool {
	h.tunnels.mu.Lock()
	defer h.tunnels.mu.Unlock()
	lt := h.tunnels.live[tunnelKey(server, id)]
	return lt != nil && lt.active()
}

// SaveTunnel adds (empty ID) or replaces one of server's tunnels. It refuses
// to edit one that is running or starting, but that check is not atomic
// with the write below: a tunnels.start can still land in between and claim
// the id. So the cleanup here only ever clears a stale "error" entry (the
// last start attempt's failure); it never removes a running or starting
// entry, which would drop the hub's only handle on its Forward and orphan
// the listener.
func (h *Hub) SaveTunnel(server string, t config.Tunnel) (config.Tunnel, error) {
	if err := h.checkWritable(); err != nil {
		return t, err
	}
	if t.ID != "" && h.tunnelRunning(server, t.ID) {
		return t, errors.New("stop the tunnel first")
	}
	h.mu.Lock()
	written, reloadErr := h.writeVaultLocked(func(f *config.File, _ []byte) error {
		i := slices.IndexFunc(f.Servers, func(s config.Server) bool { return s.Name == server })
		if i < 0 {
			return serverNotFound(server)
		}
		s := &f.Servers[i]
		for _, o := range s.Tunnels {
			if o.ID != t.ID && o.Kind == t.Kind && o.ListenPort == t.ListenPort {
				return fmt.Errorf("another tunnel already listens on %s port %d", t.Kind, t.ListenPort)
			}
		}
		if t.ID == "" {
			if len(s.Tunnels) >= config.MaxTunnels {
				return errors.New("a server holds at most 32 tunnels")
			}
			t.ID = newTunnelID()
			s.Tunnels = append(s.Tunnels, t)
			return nil
		}
		j := slices.IndexFunc(s.Tunnels, func(o config.Tunnel) bool { return o.ID == t.ID })
		if j < 0 {
			return errors.New("tunnel not found")
		}
		s.Tunnels[j] = t
		return nil
	})
	h.mu.Unlock()
	if !written {
		return t, reloadErr
	}
	h.tunnels.mu.Lock()
	if cur := h.tunnels.live[tunnelKey(server, t.ID)]; cur != nil && cur.status == "error" {
		delete(h.tunnels.live, tunnelKey(server, t.ID)) // an old error entry
	}
	h.tunnels.mu.Unlock()
	h.auditConfig(broker.ConfigRecord{Action: "tunnelSave", Server: server,
		Changed: []string{fmt.Sprintf("%s %s %s → %s", t.ID, t.Kind, listenAddr(t), toAddr(t))}})
	return t, reloadErr
}

func (h *Hub) DeleteTunnel(server, id string) error {
	if err := h.checkWritable(); err != nil {
		return err
	}
	h.tunnels.mu.Lock()
	lt := h.tunnels.live[tunnelKey(server, id)]
	h.tunnels.mu.Unlock()
	if lt != nil {
		h.endTunnel(lt, "")
	}
	h.mu.Lock()
	written, reloadErr := h.writeVaultLocked(func(f *config.File, _ []byte) error {
		i := slices.IndexFunc(f.Servers, func(s config.Server) bool { return s.Name == server })
		if i < 0 {
			return serverNotFound(server)
		}
		s := &f.Servers[i]
		j := slices.IndexFunc(s.Tunnels, func(o config.Tunnel) bool { return o.ID == id })
		if j < 0 {
			return errors.New("tunnel not found")
		}
		s.Tunnels = slices.Delete(s.Tunnels, j, j+1)
		return nil
	})
	h.mu.Unlock()
	if !written {
		return reloadErr
	}
	// A tunnels.start may have raced in between our endTunnel above and the
	// write and claimed a fresh live entry for this id; end that one too
	// (endTunnel closes its Forward). Only an error entry is dropped here: a
	// running or starting one dropped unclosed would orphan its listener.
	for {
		h.tunnels.mu.Lock()
		lt = h.tunnels.live[tunnelKey(server, id)]
		if lt == nil || lt.status == "error" {
			delete(h.tunnels.live, tunnelKey(server, id))
			h.tunnels.mu.Unlock()
			break
		}
		h.tunnels.mu.Unlock()
		h.endTunnel(lt, "")
	}
	h.auditConfig(broker.ConfigRecord{Action: "tunnelDelete", Server: server, Changed: []string{id}})
	return reloadErr
}

// afterTunnelDialed runs, if set, right after a tunnel's dial succeeds and
// before its listener is created — a test seam for driving a concurrent
// servers.delete/servers.save/tunnels.delete while the tunnel is still
// "starting" (see filejobs.go's afterExpiryDecided for the same pattern).
var afterTunnelDialed func()

// StartTunnel checks, in order: vault, unlocked, server, tunnel, not
// already running, pin. It answers once the forward listens.
func (h *Hub) StartTunnel(server, id string) error {
	_ = h.Reload()
	dc, err := h.resolveForTerm(server)
	if err != nil {
		return err
	}
	def, ok := h.savedTunnel(server, id)
	if !ok {
		return errors.New("tunnel not found")
	}
	return h.startTunnel(server, def, "", 0, dc)
}

// startTunnel is StartTunnel for a resolved server; stack is "" for a saved
// tunnel, and cuts is what cutsOf said before dc was resolved. nil also
// answers for one stopped while it started.
func (h *Hub) startTunnel(server string, def config.Tunnel, stack string, cuts int, dc sshx.DialConfig) error {
	id := def.ID
	key := tunnelKey(server, id)
	lt := &liveTunnel{server: server, def: def, target: target(dc), hostKey: dc.HostKey, status: "starting", ended: make(chan struct{}), stack: stack}
	h.tunnels.mu.Lock()
	if cur := h.tunnels.live[key]; cur != nil && cur.active() {
		h.tunnels.mu.Unlock()
		return errors.New("the tunnel is already running")
	}
	if stack != "" && h.tunnels.cutsOfLocked(server, stack) != cuts {
		h.tunnels.mu.Unlock()
		return errPortsCut
	}
	h.tunnels.live[key] = lt
	h.tunnels.mu.Unlock()
	h.tunnels.evMu.Lock()
	h.tunnels.emit(server, id)
	h.tunnels.evMu.Unlock()

	// fail records a failed start, unless lt was already ended meanwhile
	// (stopped, or "server changed"): that end was audited and sent, so
	// fail keeps its reason and writes nothing.
	fail := func(msg string, detail error) error {
		h.logTunnel(server, id, detail)
		h.tunnels.evMu.Lock()
		defer h.tunnels.evMu.Unlock()
		h.tunnels.mu.Lock()
		if h.tunnels.live[key] != lt || lt.status != "starting" {
			err := startCutOff(lt)
			h.tunnels.mu.Unlock()
			return err
		}
		lt.status, lt.err = "error", msg
		h.tunnels.mu.Unlock()
		reason := msg
		if detail != nil {
			reason = detail.Error()
		}
		r := lt.record("end")
		r.Reason = reason
		h.auditTunnel(r)
		h.tunnels.emit(server, id)
		return errors.New(msg)
	}
	client, fwd, f := h.connectTunnel(def, server, dc)
	if f != nil {
		return fail(f.msg, f.detail)
	}
	if up, err := h.tunnelUp(lt, fwd, "starting"); !up {
		return err
	}
	go h.watchTunnel(lt, client, fwd)
	return nil
}

// tunnelFail is why connectTunnel gave up: msg for the author, detail for
// stderr and the audit, retry when the same attempt can work later, dial when
// it is the server's connection that failed, not this tunnel's port.
type tunnelFail struct {
	msg         string
	detail      error
	retry, dial bool
}

// connectTunnel dials server (or uses its open connection) and binds def.
func (h *Hub) connectTunnel(def config.Tunnel, server string, dc sshx.DialConfig) (*ssh.Client, *tunnel.Forward, *tunnelFail) {
	if dc.HostKey == "" {
		return nil, nil, &tunnelFail{msg: "open a terminal to this host once to trust its host key"}
	}
	mgr := h.Registry().Get(server, dc)
	mgr.StartKeepalive(30*time.Second, nil)
	client, err := mgr.Client()
	var unknown *sshx.HostKeyUnknownError
	switch {
	case errors.As(err, &unknown):
		return nil, nil, &tunnelFail{msg: "open a terminal to this host once to trust its host key", detail: err, dial: true}
	case errors.Is(err, sshx.ErrHostKeyMismatch):
		return nil, nil, &tunnelFail{msg: "host key changed", detail: err, dial: true}
	case errors.Is(err, sshx.ErrConfigChanged): // a redial reads the server again
		return nil, nil, &tunnelFail{msg: "server changed", detail: err, retry: true, dial: true}
	case err != nil:
		return nil, nil, &tunnelFail{msg: "connection failed", detail: err, retry: networkError(err), dial: true}
	}
	if afterTunnelDialed != nil {
		afterTunnelDialed()
	}
	onConns := func() { h.tunnels.connsChanged(tunnelKey(server, def.ID)) }
	busy := fmt.Sprintf("port %d is already in use", def.ListenPort)
	if def.Kind != "remote" && portAnswers(def.ListenPort) {
		return nil, nil, &tunnelFail{msg: busy, detail: errors.New("another program answers on this port")}
	}
	var fwd *tunnel.Forward
	switch def.Kind {
	case "local":
		fwd, err = tunnel.Local(client, listenAddr(def), toAddr(def), onConns)
	case "remote":
		fwd, err = tunnel.Remote(client, listenAddr(def), toAddr(def), onConns)
	default:
		fwd, err = tunnel.Dynamic(client, listenAddr(def), onConns)
	}
	switch {
	case err != nil && addrInUse(err):
		return nil, nil, &tunnelFail{msg: busy, detail: err}
	case err != nil && def.Kind == "remote":
		// On a reconnect the server may still hold the port for the dead session.
		return nil, nil, &tunnelFail{msg: "the server refused the remote forward", detail: err, retry: true}
	case err != nil:
		return nil, nil, &tunnelFail{msg: err.Error(), detail: err}
	}
	return client, fwd, nil
}

// networkError is a dial that failed on the way to the server, or that an
// edit of the server cut short. A refused login is not one.
func networkError(err error) bool {
	var login *sshx.LoginError
	if errors.As(err, &login) {
		return false
	}
	var ne net.Error
	return errors.As(err, &ne) || errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// portAnswers is whether a program here already serves port. Binding
// 127.0.0.1 does not tell: on macOS it succeeds while another program listens
// on 0.0.0.0, [::] or [::1], and "localhost" then reaches either of the two.
func portAnswers(port int) bool {
	for _, ip := range []string{"127.0.0.1", "::1"} {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(port)), time.Second)
		if err != nil {
			continue
		}
		self := c.LocalAddr().String() == c.RemoteAddr().String() // a free ephemeral port can connect to itself
		c.Close()
		if !self {
			return true
		}
	}
	return false
}

// tunnelUp makes lt, still in status from, run on fwd. The start record and
// "running" go out under evMu, so an end racing this (stop, delete, server
// changed) is audited and sent after them. When lt was ended meanwhile, fwd
// is closed and err is startCutOff's.
func (h *Hub) tunnelUp(lt *liveTunnel, fwd *tunnel.Forward, from string) (up bool, err error) {
	ts := h.tunnels
	ts.evMu.Lock()
	defer ts.evMu.Unlock()
	ts.mu.Lock()
	if ts.live[tunnelKey(lt.server, lt.def.ID)] != lt || lt.status != from {
		err := startCutOff(lt)
		ts.mu.Unlock()
		fwd.Close()
		return false, err
	}
	lt.fwd, lt.status, lt.err = fwd, "running", ""
	ts.mu.Unlock()
	h.auditTunnel(lt.record("start"))
	ts.emit(lt.server, lt.def.ID)
	return true, nil
}

func (h *Hub) StopTunnel(server, id string) {
	h.tunnels.mu.Lock()
	lt := h.tunnels.live[tunnelKey(server, id)]
	h.tunnels.mu.Unlock()
	if lt != nil {
		h.endTunnel(lt, "")
		if lt.stack != "" {
			h.forgetTunnel(lt) // one that ended by itself: Stop clears its row
		}
	}
}

// forgetTunnel drops lt's entry once it has ended with an error.
func (h *Hub) forgetTunnel(lt *liveTunnel) {
	ts := h.tunnels
	key := tunnelKey(lt.server, lt.def.ID)
	ts.evMu.Lock()
	defer ts.evMu.Unlock()
	ts.mu.Lock()
	gone := ts.live[key] == lt && !lt.active()
	if gone {
		delete(ts.live, key)
	}
	ts.mu.Unlock()
	if gone {
		ts.emit(lt.server, lt.def.ID)
	}
}

// registerTunnelMethods adds tunnels.* to one UI door. Running tunnels are
// the hub's, not the door's: closing the door leaves them running.
func registerTunnelMethods(s *rpc.Server, h *Hub) (release func()) {
	release = h.tunnels.setSink(func(st tunnelState) { s.Notify("tunnels.state", st) })
	type ref struct {
		Server string `json:"server"`
		ID     string `json:"id"`
	}
	s.HandleRequest("tunnels.list", func(_ context.Context, raw json.RawMessage) (any, error) {
		h.touch()
		var p struct{}
		if err := strictParams(raw, &p); err != nil {
			return nil, err
		}
		_ = h.Reload()
		return h.listTunnels(), nil
	})
	s.HandleRequest("tunnels.save", func(_ context.Context, raw json.RawMessage) (any, error) {
		h.touch()
		var p struct {
			Server string          `json:"server"`
			Tunnel json.RawMessage `json:"tunnel"`
		}
		if err := strictParams(raw, &p, "server", "tunnel"); err != nil {
			return nil, err
		}
		var t config.Tunnel
		if err := strictParams(p.Tunnel, &t, "id", "kind", "listenPort", "targetHost", "targetPort", "label"); err != nil {
			return nil, err
		}
		if err := t.Validate(); err != nil {
			return nil, &rpc.Error{Code: -32602, Message: err.Error()}
		}
		return h.SaveTunnel(p.Server, t)
	})
	s.HandleRequest("tunnels.delete", func(_ context.Context, raw json.RawMessage) (any, error) {
		h.touch()
		var p ref
		if err := strictParams(raw, &p, "server", "id"); err != nil {
			return nil, err
		}
		return map[string]any{}, h.DeleteTunnel(p.Server, p.ID)
	})
	s.HandleRequest("tunnels.start", func(_ context.Context, raw json.RawMessage) (any, error) {
		h.touch()
		var p ref
		if err := strictParams(raw, &p, "server", "id"); err != nil {
			return nil, err
		}
		return map[string]any{}, h.StartTunnel(p.Server, p.ID)
	})
	s.Handle("tunnels.stop", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p ref
		if err := strictParams(raw, &p, "server", "id"); err != nil {
			return nil, err
		}
		h.StopTunnel(p.Server, p.ID)
		return map[string]any{}, nil
	})
	return release
}
