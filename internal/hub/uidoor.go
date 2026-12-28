package hub

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/rpc"
)

// uiServer is the UI door's server listing shape: every stored server
// (visible or hidden), with connection metadata but never a secret field;
// has* only says whether one is stored.
type uiServer struct {
	Name             string       `json:"name"`
	Host             string       `json:"host"`
	Port             int          `json:"port"`
	User             string       `json:"user"`
	Auth             string       `json:"auth"`
	KeyPath          string       `json:"keyPath"`
	KeyName          string       `json:"keyName,omitempty"`
	HostKey          string       `json:"hostKey"`
	HostKeyAlgo      string       `json:"hostKeyAlgo"`
	AIVisible        bool         `json:"aiVisible"`
	Locked           bool         `json:"locked"`
	HasPassword      bool         `json:"hasPassword"`
	HasSuPassword    bool         `json:"hasSuPassword"`
	HasSudoPassword  bool         `json:"hasSudoPassword"`
	HasKeyPassphrase bool         `json:"hasKeyPassphrase"`
	AutoAllow        *uiAutoAllow `json:"autoAllow,omitempty"`
	AutoAllowRefused string       `json:"autoAllowRefused,omitempty"`
	AutoAllowRoot    bool         `json:"autoAllowRoot"`
	AutoAllowSudo    bool         `json:"autoAllowSudo"`
}

// hasStore reports whether a store file was loaded, under h.mu.
func (h *Hub) hasStore() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.deps.File != nil
}

// hasVault reports whether the store has a master password (a KDF), under h.mu.
func (h *Hub) hasVault() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.deps.File != nil && h.deps.File.KDF != nil
}

// serversForUI lists every stored server, unlike ServersForMCP which hides
// non-AIVisible ones. No secret field is ever included.
func (h *Hub) serversForUI() []uiServer {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []uiServer{}
	if h.deps.File == nil {
		return out
	}
	now := time.Now()
	for _, s := range h.deps.File.Servers {
		out = append(out, uiServer{
			Name: s.Name, Host: s.Host, Port: s.Port, User: s.User, Auth: s.Auth, KeyPath: s.KeyPath, KeyName: s.KeyName,
			HostKey: s.HostKey, HostKeyAlgo: s.HostKeyAlgo, AIVisible: s.AIVisible, Locked: h.deps.IsLocked(s.Name),
			HasPassword: s.EncPassword != "", HasSuPassword: s.EncSuPassword != "",
			HasSudoPassword: s.EncSudoPassword != "", HasKeyPassphrase: s.EncKeyPassphrase != "",
			AutoAllow: h.autoStateLocked(s, now), AutoAllowRefused: autoRefusal(s),
			AutoAllowRoot: s.AutoAllowRoot, AutoAllowSudo: s.AutoAllowSudo,
		})
	}
	return out
}

// uiDoorMethods, when set by a test, is given the door's method list once
// every handler is registered.
var uiDoorMethods func([]string)

// ServeUIDoor serves the full-privilege door on r/w (stdio for a desktop app
// later, an in-process pipe for tests and a CLI approver). Broker events are
// pushed as notifications for the lifetime of the call.
func ServeUIDoor(ctx context.Context, h *Hub, r io.Reader, w io.Writer) error {
	s := rpc.NewServer()
	release := h.setEventSink(func(e broker.Event) {
		switch e.Kind {
		case "pending":
			s.Notify("pending", map[string]any{"request": e.Request})
		case "decided":
			s.Notify("decided", map[string]any{"request": e.Request, "decision": e.Decision})
		}
	})
	defer release()
	// sendMu orders audit.appended and autoAllow.ran against locked: the
	// drain and the auto sink check h.unlocked and notify under it, the lock
	// sink notifies under it. h.unlocked is false before the sink runs (the
	// key may stay, under a soft lock), so a record sent under sendMu with
	// unlocked true precedes locked, and one checked after the lock is
	// dropped. The lock sink also drops a note whose generation is not the
	// hub's current one: a lock note may be sent from a goroutine of its own,
	// so without that check one for a state the hub has since left could land
	// after a later lock note or after an unlock. None of them runs under h.mu.
	var sendMu sync.Mutex
	releaseLock := h.setLockSink(func(reason string, gen uint64) {
		sendMu.Lock()
		defer sendMu.Unlock()
		if gen != h.lockGen.Load() {
			return
		}
		s.Notify("locked", map[string]any{"reason": reason})
	})
	defer releaseLock()
	// autoAllow.ran carries the command, so it follows audit.appended's rule:
	// sent under sendMu, and only while the UI may be served.
	releaseAuto := h.setAutoSink(func(method string, params any) {
		sendMu.Lock()
		defer sendMu.Unlock()
		if method == "autoAllow.ran" && !h.unlocked.Load() {
			return
		}
		s.Notify(method, params)
	})
	defer releaseAuto()
	// audit.appended goes through a queue with one drain goroutine, so a
	// writer holding h.mu never waits on the pipe (see auditAppended). The
	// channel is never closed: a sender may still hold the sink after release.
	type auditMsg struct {
		seq  int
		line json.RawMessage
	}
	auditQ := make(chan auditMsg, 256)
	qctx, stopAudit := context.WithCancel(ctx)
	defer stopAudit()
	go func() {
		for {
			select {
			case m := <-auditQ:
				sendMu.Lock()
				if h.unlocked.Load() { // a backlog must not go out after a lock
					s.Notify("audit.appended", map[string]any{"seq": m.seq, "record": m.line})
				}
				sendMu.Unlock()
			case <-qctx.Done():
				return
			}
		}
	}()
	releaseAudit := h.setAuditSink(func(seq int, line json.RawMessage) {
		select {
		case auditQ <- auditMsg{seq, line}:
		default: // 256 behind: drop; the renderer dedupes by seq and can Refresh
		}
	})
	defer releaseAudit()
	// req registers a request that counts as UI activity for the idle
	// auto-lock. status does not: the desktop app polls it.
	req := func(name string, fn rpc.Handler) {
		s.HandleRequest(name, func(ctx context.Context, raw json.RawMessage) (any, error) {
			h.touch()
			return fn(ctx, raw)
		})
	}

	empty := map[string]any{}
	// Every method here is request-only (term.write/resize/ack are the
	// exception, see term.go): a notification-form call is ignored
	// rather than running inline on the read loop. unlock runs argon2 and
	// must never block inbound dispatch that way.
	s.HandleRequest("status", func(context.Context, json.RawMessage) (any, error) {
		_ = h.Reload() // a failure is remembered and shown as storeError
		locked, autoHosts := h.lockStatus()
		st := map[string]any{"locked": locked, "hasStore": h.hasStore(), "hasVault": h.hasVault(),
			"storePath": h.o.StorePath, "pending": len(h.Broker().Pending())}
		if len(autoHosts) > 0 {
			st["autoHosts"] = autoHosts
		}
		if l := h.softLockLimitForUI(); l != "" {
			st["softLockLimit"] = l
		}
		if e := h.storeError(); e != "" {
			st["storeError"] = e
		}
		return st, nil
	})
	req("unlock", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Password string `json:"password"`
		}
		json.Unmarshal(raw, &p)
		if err := h.Unlock(p.Password); err != nil {
			return nil, err
		}
		if ran := h.TakeRanLocked(); len(ran) > 0 {
			return map[string]any{"ranWhileLocked": ran}, nil
		}
		return empty, nil
	})
	req("lock", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			StopAuto json.RawMessage `json:"stopAuto"` // true or false only: null is invalid
		}
		stop := false
		var err error
		if len(raw) > 0 && string(raw) != "null" {
			if err = strictParams(raw, &p, "stopAuto"); err == nil && p.StopAuto != nil {
				if json.Unmarshal(p.StopAuto, &stop) != nil || string(p.StopAuto) == "null" {
					err = errBadParams
				}
			}
		}
		if err != nil {
			h.Lock() // fail closed: a malformed lock request still locks
			return nil, err
		}
		if stop {
			h.Lock()
		} else {
			h.LockKeepAuto()
		}
		return empty, nil
	})
	req("vault.create", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Password string `json:"password"`
		}
		json.Unmarshal(raw, &p)
		if len(p.Password) < 8 {
			return nil, &rpc.Error{Code: -32602, Message: "password must be at least 8 characters"}
		}
		return empty, h.CreateVault(p.Password)
	})
	req("servers.save", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Original  string             `json:"original"`
			Server    config.ServerInput `json:"server"`
			AutoAllow string             `json:"autoAllow"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &rpc.Error{Code: -32602, Message: "invalid params"}
		}
		if err := p.Server.Validate(); err != nil {
			return nil, &rpc.Error{Code: -32602, Message: err.Error()}
		}
		if p.AutoAllow != "" && p.AutoAllow != "off" && p.AutoAllow != "forever" && autoModes[p.AutoAllow] == 0 {
			return nil, &rpc.Error{Code: -32602, Message: "autoAllow must be off, 15m, 30m, 60m, 2h, 4h, or forever"}
		}
		return empty, h.SaveServerWithAutoAllow(p.Original, p.Server, p.AutoAllow)
	})
	req("servers.delete", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &rpc.Error{Code: -32602, Message: "invalid params"}
		}
		return empty, h.DeleteServer(p.Name)
	})
	req("servers.forgetHostKey", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &rpc.Error{Code: -32602, Message: "invalid params"}
		}
		return empty, h.ForgetHostKey(p.Name)
	})
	req("servers.setAutoAllow", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Server string `json:"server"`
			Mode   string `json:"mode"`
		}
		if err := strictParams(raw, &p, "server", "mode"); err != nil {
			return nil, err
		}
		if _, ok := autoModes[p.Mode]; !ok && p.Mode != "off" && p.Mode != "forever" {
			return nil, &rpc.Error{Code: -32602, Message: "mode must be off, 15m, 30m, 60m, 2h, 4h, or forever"}
		}
		return empty, h.SetAutoAllow(p.Server, p.Mode)
	})
	req("servers.autoAllowCheck", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Server string `json:"server"`
		}
		if err := strictParams(raw, &p, "server"); err != nil {
			return nil, err
		}
		return h.AutoAllowCheck(ctx, p.Server)
	})
	req("keys.list", func(_ context.Context, raw json.RawMessage) (any, error) {
		if err := strictParams(raw, &struct{}{}); err != nil {
			return nil, err
		}
		return h.ListKeys()
	})
	req("keys.create", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Name string `json:"name"`
		}
		if err := strictParams(raw, &p, "name"); err != nil {
			return nil, err
		}
		return h.CreateKey(ctx, p.Name)
	})
	req("keys.delete", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Name string `json:"name"`
		}
		if err := strictParams(raw, &p, "name"); err != nil {
			return nil, err
		}
		return empty, h.DeleteKey(p.Name)
	})
	req("servers.reveal", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Server   string `json:"server"`
			Field    string `json:"field"`
			Password string `json:"password"`
		}
		if err := strictParams(raw, &p, "server", "field", "password"); err != nil {
			return nil, err
		}
		v, err := h.RevealSecret(p.Server, p.Field, p.Password)
		if err != nil {
			return nil, err
		}
		return map[string]string{"value": v}, nil
	})
	req("inbound.list", func(_ context.Context, raw json.RawMessage) (any, error) {
		if err := strictParams(raw, &struct{}{}); err != nil {
			return nil, err
		}
		return h.ListInbound()
	})
	req("inbound.add", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Name      string `json:"name"`
			PublicKey string `json:"publicKey"`
			IP        string `json:"ip"`
		}
		if err := strictParams(raw, &p, "name", "publicKey", "ip"); err != nil {
			return nil, err
		}
		return empty, h.AddInbound(p.Name, p.PublicKey, p.IP)
	})
	req("inbound.delete", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Name string `json:"name"`
		}
		if err := strictParams(raw, &p, "name"); err != nil {
			return nil, err
		}
		return empty, h.DeleteInbound(p.Name)
	})
	req("inbound.setIP", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Name  string `json:"name"`
			IP    string `json:"ip"`
			State string `json:"state"`
		}
		if err := strictParams(raw, &p, "name", "ip", "state"); err != nil {
			return nil, err
		}
		if _, ok := inboundActions[p.State]; !ok {
			return nil, &rpc.Error{Code: -32602, Message: "state must be allowed, blocked, or removed"}
		}
		return empty, h.SetInboundIP(p.Name, p.IP, p.State)
	})
	req("settings.setSoftLockLimit", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Limit string `json:"limit"`
		}
		if err := strictParams(raw, &p, "limit"); err != nil {
			return nil, err
		}
		if _, ok := softLockLimits[p.Limit]; !ok {
			return nil, &rpc.Error{Code: -32602, Message: "limit must be 24h, 3d, 7d, or none"}
		}
		return empty, h.SetSoftLockLimit(p.Limit)
	})
	req("import.scan", func(ctx context.Context, _ json.RawMessage) (any, error) {
		return h.ImportScan(ctx)
	})
	req("import.apply", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Aliases []string `json:"aliases"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &rpc.Error{Code: -32602, Message: "invalid params"}
		}
		imported, skipped, err := h.ImportApply(ctx, p.Aliases)
		if err != nil {
			return nil, err
		}
		return map[string]any{"imported": imported, "skipped": skipped}, nil
	})
	req("servers", func(context.Context, json.RawMessage) (any, error) {
		_ = h.Reload()
		return h.serversForUI(), nil
	})
	req("pending", func(context.Context, json.RawMessage) (any, error) {
		p := h.Broker().Pending()
		if p == nil {
			p = []broker.Request{}
		}
		return p, nil
	})
	req("decide", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID      string            `json:"id"`
			Outcome string            `json:"outcome"`
			Reason  string            `json:"reason"`
			Values  map[string]string `json:"values"` // a secrets request's, by key; never in an error
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, errBadParams
		}
		switch broker.Outcome(p.Outcome) {
		case broker.Allowed, broker.Denied, broker.SentToTab:
		default:
			return nil, &rpc.Error{Code: -32602, Message: "outcome must be allowed, denied, or sent_to_tab"}
		}
		// Allow and Send to tab need an open UI; Deny only moves to the safer state.
		if broker.Outcome(p.Outcome) != broker.Denied && h.Locked() {
			return nil, ErrLocked
		}
		return empty, h.Broker().Decide(p.ID, broker.Decision{Outcome: broker.Outcome(p.Outcome), Reason: p.Reason, Values: p.Values})
	})
	req("denyAll", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Reason string `json:"reason"`
		}
		json.Unmarshal(raw, &p)
		h.Broker().DenyAll(p.Reason)
		return empty, nil
	})
	req("audit.read", func(_ context.Context, raw json.RawMessage) (any, error) {
		q, err := auditQuery(raw)
		if err != nil {
			return nil, err
		}
		return h.ReadAudit(q)
	})
	req("hello", func(context.Context, json.RawMessage) (any, error) {
		return map[string]int{"protocol": ProtocolVersion}, nil
	})
	closeTerms := registerTermMethods(s, h)
	defer closeTerms() // after Serve: no term.open is still in flight
	closeFiles := registerFileMethods(s, h)
	defer closeFiles() // after Serve: cancels this door's jobs and waits up to 5 s
	releaseTunnels := registerTunnelMethods(s, h)
	defer releaseTunnels()
	if uiDoorMethods != nil {
		uiDoorMethods(s.Methods())
	}
	return s.Serve(ctx, r, w)
}
