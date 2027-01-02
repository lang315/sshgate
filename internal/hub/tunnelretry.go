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
	t := time.NewTicker(h.tunnels.tick)
	defer t.Stop()
	wait := h.tunnels.retryFirst
	next := time.Now().Add(wait)
	for {
		select {
		case <-lt.ended:
			return nil, nil
		case <-t.C:
		}
		if !h.unlocked.Load() {
			h.tunnelNote(lt, noteLocked)
			wait, next = h.tunnels.retryFirst, time.Time{} // at once after the unlock
			continue
		}
		h.tunnelNote(lt, noteConnLost)
		if time.Now().Before(next) || !h.tunnels.claimDial(lt.server) {
			continue
		}
		client, fwd, f := h.redialTunnel(lt)
		h.tunnels.releaseDial(lt.server)
		switch {
		case f == nil:
			if up, _ := h.tunnelUp(lt, fwd, "reconnecting"); !up {
				return nil, nil
			}
			return client, fwd
		case !f.retry:
			h.logTunnel(lt.server, lt.def.ID, f.detail)
			h.endTunnel(lt, f.msg)
			return nil, nil
		}
		wait = min(wait*2, tunnelRetryMax)
		next = time.Now().Add(wait)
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

// claimDial lets one reconnect at a time dial server: a dial can hold the
// connection's mutex for 30 s, and a queue of them would block a terminal or
// a save. The others find the open connection on their next tick.
func (ts *tunnelSet) claimDial(server string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.dialing[server] {
		return false
	}
	ts.dialing[server] = true
	return true
}

func (ts *tunnelSet) releaseDial(server string) {
	ts.mu.Lock()
	delete(ts.dialing, server)
	ts.mu.Unlock()
}
