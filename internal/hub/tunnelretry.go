package hub

import (
	"errors"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/tunnel"
	"golang.org/x/crypto/ssh"
)

// The reconnect loop's clock; vars so tests can shorten them before they make
// a hub.
var (
	tunnelTick       = time.Second
	tunnelRetryFirst = time.Second
)

const tunnelRetryMax = 30 * time.Second

const (
	noteConnLost = "connection lost"
	noteLocked   = "reconnects after unlock"
)

// watchTunnel owns a running tunnel until it is stopped or cannot come back:
// each time its connection drops, it reconnects.
func (h *Hub) watchTunnel(lt *liveTunnel, client *ssh.Client, fwd *tunnel.Forward) {
	for {
		select {
		case <-lt.ended:
			return
		case <-h.tunnels.clientDone(client):
		case <-fwd.Done():
		}
		if !h.tunnelDropped(lt) {
			return
		}
		if client, fwd = h.reconnectTunnel(lt); fwd == nil {
			return
		}
	}
}

// tunnelDropped turns a running lt into a reconnecting one; false when it
// was ended first.
func (h *Hub) tunnelDropped(lt *liveTunnel) bool {
	ts := h.tunnels
	ts.evMu.Lock()
	defer ts.evMu.Unlock()
	ts.mu.Lock()
	if ts.live[tunnelKey(lt.server, lt.def.ID)] != lt || lt.status != "running" {
		ts.mu.Unlock()
		return false
	}
	fwd := lt.fwd
	lt.fwd, lt.status, lt.err = nil, "reconnecting", noteConnLost
	ts.mu.Unlock()
	fwd.Close()
	h.auditTunnel(broker.TunnelRecord{Phase: "end", Server: lt.server, Target: lt.target, ID: lt.def.ID,
		TunnelKind: lt.def.Kind, Listen: listenAddr(lt.def), To: toAddr(lt.def), Conns: fwd.Total(), Reason: noteConnLost + ", reconnecting"})
	ts.emit(lt.server, lt.def.ID)
	return true
}

// reconnectTunnel retries until lt runs again, and returns nil once it was
// ended, by someone else or here because a retry cannot help. While the vault
// is locked there is no secret to dial with, so it only waits. Nothing here
// counts as UI activity.
func (h *Hub) reconnectTunnel(lt *liveTunnel) (*ssh.Client, *tunnel.Forward) {
	ts := h.tunnels
	t := time.NewTicker(ts.tick)
	defer t.Stop()
	wait, next := ts.retryFirst, time.Time{} // this tunnel's port; redialState has the server's
	for {
		select {
		case <-lt.ended:
			return nil, nil
		case <-t.C:
		}
		if !h.unlocked.Load() {
			h.tunnelNote(lt, noteLocked)
			ts.resetRedial(lt.server) // dial at once after the unlock
			wait, next = ts.retryFirst, time.Time{}
			continue
		}
		h.tunnelNote(lt, noteConnLost)
		if time.Now().Before(next) || !ts.claimRedial(lt.server) {
			continue
		}
		select {
		case <-lt.ended: // by another tunnel's refused login, just before this claim
			ts.releaseRedial(lt.server, false)
			return nil, nil
		default:
		}
		client, fwd, f := h.redialTunnel(lt)
		switch {
		case f == nil:
			ts.releaseRedial(lt.server, false)
			if up, _ := h.tunnelUp(lt, fwd, "reconnecting"); !up {
				return nil, nil
			}
			return client, fwd
		case f.retry:
			ts.releaseRedial(lt.server, f.dial)
			if !f.dial {
				wait = min(wait*2, tunnelRetryMax)
				next = time.Now().Add(wait)
			}
		default:
			h.logTunnel(lt.server, lt.def.ID, f.detail)
			if f.dial { // the same login or host key would fail for each of them
				h.endDropped(lt.server, f.msg)
			} else {
				h.endTunnel(lt, f.msg)
			}
			ts.releaseRedial(lt.server, false)
			return nil, nil
		}
	}
}

// endDropped ends every tunnel of server after a dial to it failed for good.
// One still "running" goes too: they share the connection that is gone, and it
// only has not noticed yet.
func (h *Hub) endDropped(server, reason string) {
	h.tunnels.mu.Lock()
	var lts []*liveTunnel
	for _, lt := range h.tunnels.live {
		if lt.server == server && (lt.status == "reconnecting" || lt.status == "running") {
			lts = append(lts, lt)
		}
	}
	h.tunnels.mu.Unlock()
	for _, lt := range lts {
		h.endTunnel(lt, reason)
	}
}

// redialTunnel is one attempt, on the server lt started on or not at all.
func (h *Hub) redialTunnel(lt *liveTunnel) (*ssh.Client, *tunnel.Forward, *tunnelFail) {
	_ = h.Reload()
	dc, err := h.resolveForTerm(lt.server)
	switch {
	case errors.Is(err, ErrLocked):
		return nil, nil, &tunnelFail{msg: err.Error(), retry: true}
	case err != nil:
		return nil, nil, &tunnelFail{msg: "connection failed", detail: err}
	case target(dc) != lt.target || dc.HostKey != lt.hostKey:
		return nil, nil, &tunnelFail{msg: "server changed"}
	}
	return h.connectTunnel(lt.def, lt.server, dc)
}

// tunnelNote sets what a reconnecting lt waits for.
func (h *Hub) tunnelNote(lt *liveTunnel, note string) {
	ts := h.tunnels
	ts.evMu.Lock()
	defer ts.evMu.Unlock()
	ts.mu.Lock()
	changed := lt.status == "reconnecting" && lt.err != note
	if changed {
		lt.err = note
	}
	ts.mu.Unlock()
	if changed {
		ts.emit(lt.server, lt.def.ID)
	}
}

// redialState paces the dials to one server, whose tunnels share one
// connection: a dial can hold the connection's mutex for 30 s, and one per
// tunnel would keep a terminal or a save waiting behind them.
type redialState struct {
	dialing bool
	wait    time.Duration
	next    time.Time
}

// claimRedial lets one tunnel at a time dial server, when a dial is due. The
// others find the open connection on their next tick.
func (ts *tunnelSet) claimRedial(server string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	r := ts.redial[server]
	if r == nil {
		r = &redialState{wait: ts.retryFirst, next: time.Now().Add(ts.retryFirst)}
		ts.redial[server] = r
	}
	if r.dialing || time.Now().Before(r.next) {
		return false
	}
	r.dialing = true
	return true
}

func (ts *tunnelSet) releaseRedial(server string, failed bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	r := ts.redial[server]
	r.dialing = false
	if !failed {
		r.wait, r.next = ts.retryFirst, time.Time{}
		return
	}
	r.wait = min(r.wait*2, tunnelRetryMax)
	r.next = time.Now().Add(r.wait)
}

func (ts *tunnelSet) resetRedial(server string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if r := ts.redial[server]; r != nil {
		r.wait, r.next = ts.retryFirst, time.Time{}
	}
}
