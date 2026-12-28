package hubapi

import "context"

// Caller is the UI door client (door.Client) or a test fake.
type Caller interface {
	Call(ctx context.Context, method string, params, result any) error
}

type Client struct{ c Caller }

func New(c Caller) *Client { return &Client{c: c} }

func (h *Client) Status(ctx context.Context) (Status, error) {
	var s Status
	err := h.c.Call(ctx, "status", nil, &s)
	return s, err
}

func (h *Client) Unlock(ctx context.Context, pw string) (UnlockReply, error) {
	var r UnlockReply
	err := h.c.Call(ctx, "unlock", map[string]string{"password": pw}, &r)
	return r, err
}

// Lock sends {} (a soft lock when a grant is live) or {"stopAuto":true}
// (hard lock, ends every grant); the hub refuses anything else.
func (h *Client) Lock(ctx context.Context, stopAuto bool) error {
	p := map[string]bool{}
	if stopAuto {
		p["stopAuto"] = true
	}
	return h.c.Call(ctx, "lock", p, nil)
}

func (h *Client) Servers(ctx context.Context) ([]Server, error) {
	s := []Server{}
	if err := h.c.Call(ctx, "servers", nil, &s); err != nil {
		return nil, err
	}
	if s == nil {
		s = []Server{}
	}
	return s, nil
}

func (h *Client) Pending(ctx context.Context) ([]Request, error) {
	p := []Request{}
	if err := h.c.Call(ctx, "pending", nil, &p); err != nil {
		return nil, err
	}
	if p == nil {
		p = []Request{}
	}
	return p, nil
}

func (h *Client) Decide(ctx context.Context, id, outcome, reason string) error {
	return h.c.Call(ctx, "decide", map[string]string{"id": id, "outcome": outcome, "reason": reason}, nil)
}

// Fill allows a secrets request with what the person typed, by key. The hub
// refuses values on any other request.
func (h *Client) Fill(ctx context.Context, id string, values map[string]string) error {
	return h.c.Call(ctx, "decide", map[string]any{"id": id, "outcome": Allowed, "values": values}, nil)
}

func (h *Client) DenyAll(ctx context.Context, reason string) error {
	return h.c.Call(ctx, "denyAll", map[string]string{"reason": reason}, nil)
}

func (h *Client) CreateVault(ctx context.Context, pw string) error {
	return h.c.Call(ctx, "vault.create", map[string]string{"password": pw}, nil)
}

func (h *Client) SetAutoAllow(ctx context.Context, server, mode string) error {
	return h.c.Call(ctx, "servers.setAutoAllow", map[string]string{"server": server, "mode": mode}, nil)
}

// ForgetHostKey unpins a server's host key; the hub closes its connection,
// so its terminals exit.
func (h *Client) ForgetHostKey(ctx context.Context, name string) error {
	return h.c.Call(ctx, "servers.forgetHostKey", map[string]string{"name": name}, nil)
}

// SaveServer creates a server (original "") or updates the one named
// original. autoAllow is the grant to arm after the write ("off" arms none);
// the hub ends the server's old grant on every save.
func (h *Client) SaveServer(ctx context.Context, original string, in ServerInput, autoAllow string) error {
	p := struct {
		Original  string      `json:"original,omitempty"`
		Server    ServerInput `json:"server"`
		AutoAllow string      `json:"autoAllow"`
	}{original, in, autoAllow}
	return h.c.Call(ctx, "servers.save", p, nil)
}

func (h *Client) DeleteServer(ctx context.Context, name string) error {
	return h.c.Call(ctx, "servers.delete", map[string]string{"name": name}, nil)
}

// ImportScan lists the aliases of the hub's SSH config; it never dials.
func (h *Client) ImportScan(ctx context.Context) (ImportScan, error) {
	var s ImportScan
	if err := h.c.Call(ctx, "import.scan", nil, &s); err != nil {
		return ImportScan{}, err
	}
	if s.Candidates == nil {
		s.Candidates = []Candidate{}
	}
	return s, nil
}

// ImportApply sends alias names only: the hub recomputes every field.
func (h *Client) ImportApply(ctx context.Context, aliases []string) (ImportResult, error) {
	var r ImportResult
	if err := h.c.Call(ctx, "import.apply", map[string][]string{"aliases": aliases}, &r); err != nil {
		return ImportResult{}, err
	}
	return r, nil
}

// AutoAllowCheck runs the hub's root check on the server's pinned
// connection; a host it cannot read answers "could not check this host".
func (h *Client) AutoAllowCheck(ctx context.Context, server string) (AutoCheck, error) {
	var c AutoCheck
	err := h.c.Call(ctx, "servers.autoAllowCheck", map[string]string{"server": server}, &c)
	return c, err
}

// SetSoftLockLimit stores how long auto-allow may run under a soft lock:
// "24h", "3d", "7d" or "none".
func (h *Client) SetSoftLockLimit(ctx context.Context, limit string) error {
	return h.c.Call(ctx, "settings.setSoftLockLimit", map[string]string{"limit": limit}, nil)
}

// FilesList lists path on server ("" is the login's home). trust is nil
// except on the retry after a host-key prompt; the hub pins that key only
// while the server has none. Entries is never nil.
func (h *Client) FilesList(ctx context.Context, server, path string, trust *Trust) (FileListing, error) {
	p := struct {
		Server       string `json:"server"`
		Path         string `json:"path"`
		TrustHostKey *Trust `json:"trustHostKey,omitempty"`
	}{server, path, trust}
	var l FileListing
	if err := h.c.Call(ctx, "files.list", p, &l); err != nil {
		return FileListing{}, err
	}
	if l.Entries == nil {
		l.Entries = []FileEntry{}
	}
	return l, nil
}

func (h *Client) FilesMkdir(ctx context.Context, server, path string) error {
	return h.c.Call(ctx, "files.mkdir", map[string]string{"server": server, "path": path}, nil)
}

// FilesRename never replaces: an existing to is refused.
func (h *Client) FilesRename(ctx context.Context, server, from, to string) error {
	return h.c.Call(ctx, "files.rename", map[string]string{"server": server, "from": from, "to": to}, nil)
}

// FilesPlan starts job id: op "upload" (local sources into the remote
// folder dest), "download" (remote sources into the local folder dest) or
// "delete" (remote sources, dest ""). The hub answers at once and walks in
// the background; files.planned, then files.done, follow.
func (h *Client) FilesPlan(ctx context.Context, id, server, op string, sources []string, dest string) error {
	p := struct {
		ID      string   `json:"id"`
		Server  string   `json:"server"`
		Op      string   `json:"op"`
		Sources []string `json:"sources"`
		Dest    string   `json:"dest,omitempty"`
	}{id, server, op, sources, dest}
	return h.c.Call(ctx, "files.plan", p, nil)
}

// FilesRun runs a planned job; conflict is "overwrite" or "skip" (the hub
// takes nothing else, and a delete needs one too).
func (h *Client) FilesRun(ctx context.Context, id, conflict string) error {
	return h.c.Call(ctx, "files.run", map[string]string{"id": id, "conflict": conflict}, nil)
}

// TunnelsList is every saved tunnel of every server, with its state; never
// nil on success. It works while locked: tunnels are the hub's and keep running.
func (h *Client) TunnelsList(ctx context.Context) ([]TunnelView, error) {
	var l []TunnelView
	if err := h.c.Call(ctx, "tunnels.list", struct{}{}, &l); err != nil {
		return nil, err
	}
	if l == nil {
		l = []TunnelView{}
	}
	return l, nil
}

// TunnelsSave adds t to server (t.ID "") or replaces the saved tunnel with
// t's ID; the hub refuses one that is running. It answers the tunnel as
// saved, with the ID the hub gave a new one. All six keys are sent, as
// Electron's transport does.
func (h *Client) TunnelsSave(ctx context.Context, server string, t Tunnel) (Tunnel, error) {
	var out Tunnel
	err := h.c.Call(ctx, "tunnels.save", map[string]any{"server": server, "tunnel": t}, &out)
	return out, err
}

// TunnelsDelete stops the tunnel if it runs, then removes it.
func (h *Client) TunnelsDelete(ctx context.Context, server, id string) error {
	return h.c.Call(ctx, "tunnels.delete", map[string]string{"server": server, "id": id}, nil)
}

// TunnelsStart answers once the forward listens, or with why it did not.
// tunnels.stop is a notification: the views send it with Door.Notify.
func (h *Client) TunnelsStart(ctx context.Context, server, id string) error {
	return h.c.Call(ctx, "tunnels.start", map[string]string{"server": server, "id": id}, nil)
}

// AuditRead reads one page of the audit log, newest first; Records is
// never nil on success. The hub refuses it while locked, and counts it as
// UI activity: the views call it only on the person's action.
func (h *Client) AuditRead(ctx context.Context, q AuditQuery) (AuditPage, error) {
	var p AuditPage
	if err := h.c.Call(ctx, "audit.read", q, &p); err != nil {
		return AuditPage{}, err
	}
	if p.Records == nil {
		p.Records = []AuditEntry{}
	}
	return p, nil
}

func (h *Client) KeysList(ctx context.Context) ([]Key, error) {
	var l []Key
	if err := h.c.Call(ctx, "keys.list", struct{}{}, &l); err != nil {
		return nil, err
	}
	if l == nil {
		l = []Key{}
	}
	return l, nil
}

func (h *Client) KeysCreate(ctx context.Context, name string) (Key, error) {
	var k Key
	err := h.c.Call(ctx, "keys.create", map[string]string{"name": name}, &k)
	return k, err
}

func (h *Client) KeysDelete(ctx context.Context, name string) error {
	return h.c.Call(ctx, "keys.delete", map[string]string{"name": name}, nil)
}

// ServersReveal calls servers.reveal: one saved secret, after the hub checks
// the master password again. Only from a person's action.
func (h *Client) ServersReveal(ctx context.Context, server, field, password string) (string, error) {
	var r struct {
		Value string `json:"value"`
	}
	err := h.c.Call(ctx, "servers.reveal", map[string]string{"server": server, "field": field, "password": password}, &r)
	return r.Value, err
}

// InboundList calls inbound.list: only from a person's action, like KeysList.
func (h *Client) InboundList(ctx context.Context) (InboundList, error) {
	var l InboundList
	if err := h.c.Call(ctx, "inbound.list", struct{}{}, &l); err != nil {
		return InboundList{}, err
	}
	if l.Devices == nil {
		l.Devices = []InboundDevice{}
	}
	return l, nil
}

// InboundAdd adds a device with one allowed IP. An error that starts
// "saved, but authorized_keys was not updated: " means the list changed and the file did not.
func (h *Client) InboundAdd(ctx context.Context, name, publicKey, ip string) error {
	return h.c.Call(ctx, "inbound.add", map[string]string{"name": name, "publicKey": publicKey, "ip": ip}, nil)
}

func (h *Client) InboundDelete(ctx context.Context, name string) error {
	return h.c.Call(ctx, "inbound.delete", map[string]string{"name": name}, nil)
}

// InboundSetIP puts ip in state InboundAllowed or InboundBlocked, or forgets it (InboundRemoved).
func (h *Client) InboundSetIP(ctx context.Context, name, ip, state string) error {
	return h.c.Call(ctx, "inbound.setIP", map[string]string{"name": name, "ip": ip, "state": state}, nil)
}
