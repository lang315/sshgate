package hub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
)

// OpenPortsRequest asks a human to open a Stack's ports on this machine (spec
// 2027-01-02). The Stack is the server and its folder there.
type OpenPortsRequest struct {
	Client, Server, Description string
	Dir                         string   // absolute, on the server
	Ports                       []string // config.ParsePorts
}

// OpenPorts makes the Stack's open ports exactly r.Ports, once a human allows
// it. No auto-allow grant answers it: it resolves under the strict lock rule
// and never calls autoStart, since an open port serves every local program
// with no further approval. The tunnels are local ones from 127.0.0.1 to the
// server's own 127.0.0.1, and are never saved.
func (h *Hub) OpenPorts(ctx context.Context, r OpenPortsRequest) error {
	dc, err := h.resolveForAI(r.Server)
	if err != nil {
		var he *hiddenError
		if errors.As(err, &he) {
			fmt.Fprintf(os.Stderr, "hub: resolve %q: %v\n", r.Server, he.detail)
		}
		return err
	}
	if err := config.ValidateDescription(r.Description); err != nil {
		return err
	}
	if err := validateAIPath(r.Dir); err != nil {
		return err
	}
	ports, err := config.ParsePorts(r.Ports)
	if err != nil {
		return err
	}
	if len(ports) == 0 {
		return errors.New("give at least one port")
	}
	done, err := h.tunnels.openTurn(ctx, r.Server) // the same request may be opening them now
	if err != nil {
		return err
	}
	open := h.portsOpen(r.Server, r.Dir, ports)
	done()
	if open {
		return nil // nothing new to allow
	}

	red := redactorFor(dc)
	rec := broker.TunnelRecord{Phase: "request", Server: r.Server, Target: target(dc), Dir: r.Dir, Ports: r.Ports,
		Client: r.Client, Description: red.Redact(r.Description)}
	end := func(outcome, reason string, aiErr error) error {
		rec.Outcome, rec.Reason = outcome, red.Redact(reason)
		h.auditTunnel(rec)
		return aiErr
	}
	submitted := time.Now()
	d, err := h.broker.Submit(ctx, broker.Request{Client: r.Client, Server: r.Server, Target: target(dc), Description: r.Description,
		Command: "open ports " + strings.Join(r.Ports, ", "), Ports: &broker.Ports{Dir: r.Dir, Ports: ports}})
	if err != nil {
		return err // ErrTooManyPending, or ctx.Err() when withdrawn
	}
	rec.WaitMs = time.Since(submitted).Milliseconds()
	switch d.Outcome {
	case broker.Allowed: // the only outcome that opens anything
	case broker.Expired:
		return end(string(broker.Expired), "", ErrExpired)
	case broker.Denied:
		return end(string(broker.Denied), d.Reason, &DeniedError{Reason: d.Reason})
	default: // the broker refuses anything else
		return end("error", "unexpected decision", errors.New("unexpected decision"))
	}

	h.mu.Lock()
	h.running++
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.running--
		h.mu.Unlock()
	}()
	done, err = h.tunnels.openTurn(ctx, r.Server)
	if err != nil {
		return end(string(broker.ApprovedButCancelled), "", err)
	}
	defer done()
	cuts := h.tunnels.cutsOf(r.Server, r.Dir) // before the resolve: a later edit shows
	dc2, err := h.resolveForAI(r.Server)
	if err != nil {
		return end("error", detail(err), err)
	}
	if target(dc2) != target(dc) || dc2.HostKey != dc.HostKey {
		return end("error", fmt.Sprintf("server changed: approved %s %s, now %s %s", target(dc), dc.HostKey, target(dc2), dc2.HostKey), ErrServerChanged)
	}

	// Ports the Stack no longer wants go first: a new one may reuse the local port.
	kept := map[config.PortForward]bool{}
	for _, lt := range h.stackTunnels(r.Server, r.Dir) {
		if p := lt.forward(); slices.Contains(ports, p) && h.tunnelRunning(lt.server, lt.def.ID) {
			kept[p] = true
		} else {
			h.closeTunnel(lt)
		}
	}
	var started []*liveTunnel
	undo := func(outcome string, err error) error {
		for _, lt := range started {
			h.closeTunnel(lt)
		}
		return end(outcome, err.Error(), err)
	}
	for _, p := range ports {
		if kept[p] {
			continue
		}
		def := config.Tunnel{ID: newTunnelID(), Kind: "local", ListenPort: p.Local, TargetHost: "127.0.0.1", TargetPort: p.Remote}
		err := h.startTunnel(r.Server, def, r.Dir, cuts, dc2)
		h.tunnels.mu.Lock()
		lt := h.tunnels.live[tunnelKey(r.Server, def.ID)]
		h.tunnels.mu.Unlock()
		if lt != nil {
			started = append(started, lt)
		}
		if err != nil {
			return undo("error", fmt.Errorf("could not open 127.0.0.1:%d: %w", p.Local, err))
		}
		if afterPortOpened != nil {
			afterPortOpened()
		}
		if ctx.Err() != nil {
			return undo(string(broker.ApprovedButCancelled), ctx.Err())
		}
	}
	// An end during the loop closed only the tunnels that were there by then.
	if !h.portsOpen(r.Server, r.Dir, ports) {
		return undo("error", errPortsCut)
	}
	return end(string(broker.Allowed), "", nil)
}

var errPortsCut = errors.New("the ports were closed, or the server was changed, while they opened")

var afterPortOpened func() // tests only

// ClosePorts closes the Stack's ports and says how many it had. It waits for
// no dial: an openPorts under way sees the cut and gives up.
func (h *Hub) ClosePorts(server, dir string) int {
	lts := h.tunnels.cut(stackKey(server, dir), func(lt *liveTunnel) bool { return lt.server == server && lt.stack == dir })
	for _, lt := range lts {
		h.closeTunnel(lt)
	}
	return len(lts)
}

func stackKey(server, dir string) string { return server + "\x00" + dir }

// openTurn waits for its turn to change the ports of server's Stacks.
func (ts *tunnelSet) openTurn(ctx context.Context, server string) (done func(), err error) {
	ts.mu.Lock()
	c := ts.opening[server]
	if c == nil {
		c = make(chan struct{}, 1)
		ts.opening[server] = c
	}
	ts.mu.Unlock()
	select {
	case c <- struct{}{}:
		return func() { <-c }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// cut returns the tunnels match picks, for the caller to end, and in the same
// step keeps an openPorts under way from adding one. key is a server or a
// stackKey; one no openPorts ever used is not counted.
func (ts *tunnelSet) cut(key string, match func(*liveTunnel) bool) []*liveTunnel {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if _, ok := ts.cuts[key]; ok {
		ts.cuts[key]++
	}
	var out []*liveTunnel
	for _, lt := range ts.live {
		if match(lt) {
			out = append(out, lt)
		}
	}
	return out
}

// cutsOf counts the cuts of the Stack and its server; it changes with each.
func (ts *tunnelSet) cutsOf(server, dir string) int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.cuts[server] += 0 // counted from here on
	ts.cuts[stackKey(server, dir)] += 0
	return ts.cutsOfLocked(server, dir)
}

func (ts *tunnelSet) cutsOfLocked(server, dir string) int {
	return ts.cuts[server] + ts.cuts[stackKey(server, dir)]
}

// portsOpen is whether the Stack has exactly these ports, each running or
// about to be again.
func (h *Hub) portsOpen(server, dir string, ports []config.PortForward) bool {
	lts := h.stackTunnels(server, dir)
	return len(lts) == len(ports) && !slices.ContainsFunc(lts, func(lt *liveTunnel) bool {
		return !slices.Contains(ports, lt.forward()) || !h.tunnelRunning(server, lt.def.ID)
	})
}

// stackTunnels are the Stack's entries, ended ones included.
func (h *Hub) stackTunnels(server, dir string) []*liveTunnel {
	h.tunnels.mu.Lock()
	defer h.tunnels.mu.Unlock()
	var out []*liveTunnel
	for _, lt := range h.tunnels.live {
		if lt.server == server && lt.stack == dir {
			out = append(out, lt)
		}
	}
	return out
}

func (lt *liveTunnel) forward() config.PortForward {
	return config.PortForward{Local: lt.def.ListenPort, Remote: lt.def.TargetPort}
}

// closeTunnel ends a Stack tunnel and drops its entry.
func (h *Hub) closeTunnel(lt *liveTunnel) {
	h.endTunnel(lt, "")
	h.forgetTunnel(lt)
}

// endStackTunnels closes every Stack tunnel of server.
func (h *Hub) endStackTunnels(server, reason string) {
	for _, lt := range h.tunnels.cut(server, func(lt *liveTunnel) bool { return lt.server == server && lt.stack != "" }) {
		h.endTunnel(lt, reason)
		h.forgetTunnel(lt)
	}
}
