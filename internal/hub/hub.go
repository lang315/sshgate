// Package hub holds the unlocked vault and SSH connections and gates every
// AI command behind human approval through its broker.
package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/mcpserver"
	"github.com/lang315/sshgate/internal/sshx"
)

// AI-facing error text; must match the spec's "Errors returned to the AI" table.
var (
	ErrLocked    = errors.New("Vault is locked; unlock it in the app")
	ErrNoHostKey = errors.New("connect to this server from the app once first")
	ErrExpired   = errors.New("Approval timed out after 5 minutes; you may retry")
	// ErrCancelledRunning replaces sshx.ErrCancelled toward the AI; the
	// detailed error goes to the audit reason.
	ErrCancelledRunning = errors.New("Cancelled; the remote process may still be running")
	// ErrHostKeyFailed and ErrConnFailed hide SSH and resolve detail (host,
	// port, fingerprints, key-file paths) from the AI; the detail goes to
	// the audit reason and stderr.
	ErrHostKeyFailed = errors.New("host key verification failed; check the server in the app")
	ErrConnFailed    = errors.New("connection to server failed; see the app for details")
	// ErrServerChanged: the server was edited between approval and run, so
	// the approval (for the old user@host:port and pin) no longer applies.
	ErrServerChanged = errors.New("server changed")
	// ErrNoVault: the store has no master password (no file, or a KDF-less
	// one whose flags and pins were never MAC'd), so the AI gets nothing.
	ErrNoVault = errors.New("No vault yet; open the app and create one")
	// ErrAutoBusy and ErrNeedsApproval are what a request on a granted host
	// gets while the UI is locked and it cannot run under the grant: nobody
	// can approve it, and "Vault is locked" would be wrong while other runs
	// on the same host succeed.
	ErrAutoBusy      = fmt.Errorf("auto-allow is running %d commands on this server; retry when one finishes", maxAutoInflight)
	ErrNeedsApproval = errors.New("this command needs approval and the app is locked; unlock it in the app")
)

// errStoreReload is what status shows while the last reload was refused; the
// detail (paths, parse errors) is never included.
var errStoreReload = errors.New("the vault file failed its integrity check or could not be read; the app keeps the last good copy")

// serverNotFound is used for both hidden and nonexistent servers so the two
// are byte-identical.
func serverNotFound(name string) error { return fmt.Errorf("server %q not found", name) }

type DeniedError struct{ Reason string }

func (e *DeniedError) Error() string {
	if e.Reason == "" {
		return "Denied by user"
	}
	return "Denied by user: " + e.Reason
}

type Executor interface {
	Exec(ctx context.Context, cmd string) (sshx.ExecResult, error)
	ExecSudo(ctx context.Context, cmd string) (sshx.ExecResult, error)
	ExecStdin(ctx context.Context, cmd, stdin string) (sshx.ExecResult, error)
}

type Options struct {
	StorePath          string
	Audit              *broker.Audit
	ApprovalExpiry     time.Duration // <= 0 means the broker default, 5 minutes
	OnEvent            func(broker.Event)
	Dialer             func(sshx.DialConfig) Executor // test seam; nil = real Registry
	IdleLock           time.Duration                  // 0 means 15 minutes; < 0 disables auto-lock
	KnownHostsPath     string                         // "" means ~/.ssh/known_hosts; only a hint in the Trust prompt
	KeyHelper          string                         // sshgate-touchid, which makes and signs with Keychain keys; "" where there is none
	AuthorizedKeysPath string                         // "" means ~/.ssh/authorized_keys; hub --authorizedKeys
	InboundBinary      string                         // "" means os.Executable(); the program a rendered line runs
	SSHConfigPath      string                         // "" means ~/.ssh/config, read by ssh -G without -F; hub --sshConfig
}

type ServerInfo struct {
	Name   string `json:"name"`
	Host   string `json:"host"` // IP or hostname, so an AI that knows only the address can find the name
	Locked bool   `json:"locked"`
}

type ExecRequest struct {
	Client, Server, Command, Description, Stdin string
	Sudo                                        bool
	TimeoutSec                                  int
}

type ExecResponse struct {
	ExitCode   int            `json:"exitCode"`
	Stdout     string         `json:"stdout"`
	Stderr     string         `json:"stderr"`
	Redacted   map[string]int `json:"redacted,omitempty"`   // RedactPatterns counts by kind, both streams; includes values masked in parts of long output the cap drops
	DurationMs int64          `json:"durationMs,omitempty"` // how long the command ran, without the wait for a decision
}

type Hub struct {
	o       Options
	mu      sync.Mutex // guards deps.File, deps.MasterKey, storeErr, sinks, lastActivity, running, grants, grantSeq, autoKey, sweptFile, softLockedAt, ranLocked and autoSink; CreateVault, SetAutoAllow, autoAllowOff, SaveServer, DeleteServer and ForgetHostKey each hold it across their own store write, the reload that follows, and ending a server's auto-allow grant, so all of them serialize with each other
	deps    *mcpserver.Deps
	sink    func(broker.Event)
	sinkGen uint64 // bumped on every setEventSink; lets release() no-op if superseded
	reg     *sshx.Registry
	broker  *broker.Broker
	audit   *broker.Audit
	files   *jobSet    // every file job; see filejobs.go
	tunnels *tunnelSet // every running tunnel; see tunnels.go

	revealing atomic.Bool // a servers.reveal is deriving; see reveal.go

	inboundErr   string // the last authorized_keys render error, "" when it succeeded; guarded by h.mu
	storeErr     error  // the last reload's error; guarded by h.mu
	lockSink     func(reason string, gen uint64)
	lockGen      atomic.Uint64 // bumped, under h.mu, at every lock-state change; a lock note for an older one is stale
	lockSinkGen  uint64
	lastActivity time.Time         // wall clock (Round(0)), so time asleep counts toward the idle lock
	running      int               // approved AI commands currently executing
	grants       map[string]*grant // auto-allow; see autoallow.go
	grantSeq     uint64            // ids for grant.inflight
	autoKey      []byte            // the master key while the UI door is soft-locked; read only by the auto path (resolveAutoLocked) and the vault MAC check (vaultKeyLocked); see softlock.go
	sweptFile    *config.File      // under soft lock: the vault file the grants were last checked against (sweepGrants); nil before the first sweep of a soft lock and when not soft-locked
	softLockedAt time.Time         // wall clock (Round(0)), so time asleep counts toward the soft-lock limit
	ranLocked    map[string]int    // auto runs per server finished while the UI was locked; cleared by TakeRanLocked
	autoSink     func(method string, params any)
	autoSinkGen  uint64
	done         chan struct{}
	closeOnce    sync.Once
	unlocked     atomic.Bool                                         // the UI may be served: deps.MasterKey != nil; for auditAppended, which must not take h.mu
	auditSink    atomic.Pointer[func(seq int, line json.RawMessage)] // see audit.go
}

// New loads the store if present; a missing store is not an error.
func New(o Options) (*Hub, error) {
	h := &Hub{o: o, reg: sshx.NewRegistry(), audit: o.Audit, files: newJobSet(), tunnels: newTunnelSet(), lastActivity: time.Now().Round(0), grants: map[string]*grant{}, ranLocked: map[string]int{}, done: make(chan struct{})}
	if o.Audit != nil {
		o.Audit.OnAppend(h.auditAppended)
	}
	h.deps = &mcpserver.Deps{Path: o.StorePath, KeyHelper: o.KeyHelper}
	f, err := config.Load(o.StorePath)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("cannot read config store: %w", err)
	}
	h.deps.File = f
	h.broker = broker.New(broker.Options{MaxPending: 5, Expiry: o.ApprovalExpiry, OnEvent: h.emit})
	idle := o.IdleLock
	if idle == 0 {
		idle = defaultIdleLock
	}
	go h.idleLoop(idle)
	return h, nil
}

// Close stops the idle auto-lock goroutine, ends every grant (a forever
// flag stays in the vault; the server comes back paused), and ends every
// running tunnel. It is safe to call more than once.
func (h *Hub) Close() {
	h.closeOnce.Do(func() {
		h.mu.Lock()
		ended := h.endAllGrantsLocked()
		h.mu.Unlock()
		for _, n := range ended {
			h.grantEnded(n, "hub stopped")
		}
		h.endAllTunnels("hub stopped")
		close(h.done)
	})
}

func (h *Hub) Broker() *broker.Broker   { return h.broker }
func (h *Hub) Registry() *sshx.Registry { return h.reg }
func (h *Hub) Deps() *mcpserver.Deps    { return h.deps }

// setEventSink installs f as the event sink and returns a release func that
// clears it again. Two callers may install a sink in sequence (e.g. a UI
// door session ending while a CLI approver is still up in tests); release
// only clears the sink if it is still the one this call installed, so an
// out-of-order release from an earlier install can't clobber a later one.
func (h *Hub) setEventSink(f func(broker.Event)) (release func()) {
	h.mu.Lock()
	h.sink = f
	h.sinkGen++
	gen := h.sinkGen
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		if h.sinkGen == gen {
			h.sink = nil
		}
		h.mu.Unlock()
	}
}

// setLockSink installs f to be told when the vault goes from unlocked to
// locked; release works like setEventSink's.
func (h *Hub) setLockSink(f func(reason string, gen uint64)) (release func()) {
	h.mu.Lock()
	h.lockSink = f
	h.lockSinkGen++
	gen := h.lockSinkGen
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		if h.lockSinkGen == gen {
			h.lockSink = nil
		}
		h.mu.Unlock()
	}
}

// emit runs on broker goroutines. No hub path holds h.mu while calling into
// the broker, so taking it here cannot deadlock.
func (h *Hub) emit(e broker.Event) {
	h.mu.Lock()
	sink := h.sink
	h.mu.Unlock()
	if sink != nil {
		sink(e)
	}
	if h.o.OnEvent != nil {
		h.o.OnEvent(e)
	}
}

// deriveKey is Unlock's key derivation; a test seam.
var deriveKey = (*config.KDF).DeriveKey

// Unlock derives the master key, checks it against the verifier, and checks
// the file MAC. The derivation (Argon2, about a second) runs without h.mu, so
// it never stalls auto runs or the UI door; the checks run under it, against
// the vault in use then, which must still have the KDF the key came from.
func (h *Hub) Unlock(pw string) error {
	h.mu.Lock()
	var kdf config.KDF
	if f := h.deps.File; f != nil && f.KDF != nil {
		kdf = *f.KDF
	}
	h.mu.Unlock()
	if kdf == (config.KDF{}) {
		return nil // no vault; the AI and terminals get nothing until vault.create
	}
	mk, err := deriveKey(&kdf, pw)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.deps.File
	if f == nil || f.KDF == nil || *f.KDF != kdf {
		clear(mk)
		return errors.New("the vault changed during unlock; try again")
	}
	if !f.KDF.Verify(mk) {
		clear(mk)
		return errors.New("wrong master password")
	}
	if err := f.VerifyMAC(mk); err != nil {
		clear(mk)
		return err
	}
	clear(h.deps.MasterKey)
	h.deps.MasterKey = mk
	clear(h.autoKey)
	h.autoKey, h.sweptFile, h.softLockedAt = nil, nil, time.Time{}
	h.lockGen.Add(1)
	h.unlocked.Store(true)
	h.lastActivity = time.Now().Round(0)
	_ = h.renderInboundLocked(f.Inbound) // reconcile the file with the vault; a failure shows as fileError, not as a failed unlock
	return nil
}

func (h *Hub) Lock() { h.lockWithReason("manual") }

// LockKeepAuto is the Lock button: with a live grant it soft-locks, as the
// idle lock does, so the AI keeps running on the granted hosts; with none it
// hard-locks. Already locked, soft or hard, it changes nothing. Lock is the
// stop (the UI door's lock with stopAuto).
func (h *Hub) LockKeepAuto() {
	h.sweepGrants(time.Now()) // an expired grant is ended, as on the idle tick, and is not live
	h.mu.Lock()
	var note lockNote
	switch {
	case h.deps.MasterKey == nil:
	case len(h.grants) > 0:
		note = h.enterSoftLocked(time.Now().Round(0), "manual")
	default:
		note = h.zeroKeyLocked() // no grant to end
	}
	h.mu.Unlock()
	if note != nil {
		note("manual")
	}
}

// lockWithReason zeroes the key and, if the vault was unlocked, tells the
// lock sink. The sink runs outside h.mu.
func (h *Hub) lockWithReason(reason string) {
	h.mu.Lock()
	note := h.zeroKeyLocked()
	ended := h.endAllGrantsLocked()
	h.mu.Unlock()
	if note != nil {
		note(reason)
	}
	for _, n := range ended {
		h.grantEnded(n, "locked")
	}
}

// zeroKeyLocked drops both keys with h.mu held, ending a soft lock too. It
// returns the lock note to send (outside h.mu) if either key was present, else
// nil.
func (h *Hub) zeroKeyLocked() lockNote {
	if h.deps.MasterKey == nil && h.autoKey == nil {
		return nil
	}
	clear(h.deps.MasterKey)
	h.deps.MasterKey = nil
	clear(h.autoKey)
	h.autoKey, h.sweptFile, h.softLockedAt = nil, nil, time.Time{}
	h.lockGen.Add(1)
	h.unlocked.Store(false)
	return h.lockNoteLocked()
}

func (h *Hub) Locked() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lockedLocked()
}

// lockedLocked is the strict rule, with h.mu held: an encrypted vault has no
// key. Without a key its MAC is unchecked, so every server in it counts as
// locked, including ones with no encrypted fields. Under soft lock the key is
// in h.autoKey, so this is true then too. Every caller but the AI's auto path
// (checkGrantLocked) uses this.
func (h *Hub) lockedLocked() bool {
	f := h.deps.File
	return f != nil && f.KDF != nil && h.deps.MasterKey == nil
}

// noVaultLocked reports, with h.mu held, whether the store has no master
// password: no file, or a KDF-less one. Such a file was never MAC'd, so
// nothing in it is trusted for the AI or for terminals.
func (h *Hub) noVaultLocked() bool {
	return h.deps.File == nil || h.deps.File.KDF == nil
}

// Reload re-reads the store when its on-disk Revision differs. The master
// key is kept: the KDF params do not change on an ordinary save. If the MAC
// no longer verifies (e.g. the master password changed elsewhere), the old
// file stays in effect and the error is returned.
func (h *Hub) Reload() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reloadLocked()
}

// loadStore is config.Load; tests swap it to make a reload fail.
var loadStore = config.Load

// storeError returns errStoreReload's text if the last reload failed, else "".
func (h *Hub) storeError() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.storeErr == nil {
		return ""
	}
	return errStoreReload.Error()
}

// reloadLocked is Reload with h.mu held. Its result is remembered for status.
func (h *Hub) reloadLocked() (err error) {
	defer func() { h.storeErr = err }()
	f, err := loadStore(h.o.StorePath)
	if err != nil {
		if os.IsNotExist(err) {
			// A vault that vanished is an error, not "no vault": keep
			// serving the last good copy.
			if h.deps.File != nil && h.deps.File.KDF != nil {
				return errStoreReload
			}
			return nil
		}
		return err
	}
	// Revision equality alone isn't enough: a MAC-valid older copy restored
	// on disk, then written again by a save, can land back on the exact
	// revision number this in-memory copy already holds while its content
	// (and so its MAC) differs. Comparing the MAC too catches that; two
	// different File contents essentially never share one.
	if h.deps.File != nil && f.Revision == h.deps.File.Revision && f.MAC == h.deps.File.MAC {
		return nil
	}
	// Under soft lock no writer runs, so a lower Revision is an older copy
	// written back (one with a higher soft-lock limit, say). Refuse it for
	// every caller; the sweep then ends every grant, as for any failed reload.
	if h.autoKey != nil && h.deps.File != nil && f.Revision < h.deps.File.Revision {
		return fmt.Errorf("vault revision went back from %d to %d", h.deps.File.Revision, f.Revision)
	}
	// A vault never loses its KDF; one that did lost its MAC check with it.
	key := h.vaultKeyLocked()
	if f.KDF == nil && (key != nil || h.deps.File != nil && h.deps.File.KDF != nil) {
		return errors.New("store lost its master password; it was tampered with")
	}
	if key != nil {
		if err := f.VerifyMAC(key); err != nil {
			return err
		}
	}
	h.deps.File = f
	return nil
}

// ServersForMCP lists AIVisible servers. It works while locked (names and
// hosts are plaintext); then every server is reported locked, except, under soft lock,
// the ones with a live grant. With no vault it is empty.
func (h *Hub) ServersForMCP() []ServerInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []ServerInfo{}
	if h.noVaultLocked() {
		return out
	}
	for _, s := range h.deps.File.Servers {
		if s.AIVisible {
			out = append(out, ServerInfo{Name: s.Name, Host: s.Host, Locked: h.aiLockedLocked(s.Name)})
		}
	}
	return out
}

// runningHold is how long an approved exec holds the idle lock off. It may run
// for an hour; the key need not stay for that. A var so tests can shorten it.
var runningHold = 10 * time.Minute

func clampTimeout(sec int) int {
	switch {
	case sec == 0:
		return 60
	case sec < 1:
		return 1
	case sec > 3600:
		return 3600
	}
	return sec
}

func (h *Hub) executor(name string, dc sshx.DialConfig) Executor {
	if h.o.Dialer != nil {
		return h.o.Dialer(dc)
	}
	return h.reg.Get(name, dc)
}

func (h *Hub) record(r broker.AuditRecord) {
	if h.audit != nil {
		_ = h.audit.Write(r)
	}
}

// checkServerLocked validates the server with h.mu held: a vault exists, the
// server exists and is AIVisible, not locked, host key pinned. locked is the
// caller's rule: checkLocked's strict one, or checkGrantLocked's.
func (h *Hub) checkServerLocked(name string, locked bool) error {
	if h.noVaultLocked() {
		return ErrNoVault
	}
	s, ok := h.deps.File.FindServer(name)
	if !ok || !s.AIVisible {
		return serverNotFound(name)
	}
	if locked {
		return ErrLocked
	}
	if s.HostKey == "" {
		return ErrNoHostKey
	}
	return nil
}

// checkLocked is checkServerLocked under the strict rule.
func (h *Hub) checkLocked(name string) error {
	return h.checkServerLocked(name, h.lockedLocked())
}

// Resolve turns a stored server into a strict DialConfig (no learner: see
// Deps.Resolve). It runs under h.mu because it reads File and MasterKey; it
// is short (decrypt plus an optional key-file read).
func (h *Hub) Resolve(name string) (sshx.DialConfig, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.resolveLocked(name)
}

// resolveForTerm resolves a server for a new UI terminal. Like the AI path,
// a locked encrypted vault refuses every server, key-only and agent ones
// included (spec §Vault lifecycle: new connections need an unlock). With no
// vault there is nothing trusted to connect to.
func (h *Hub) resolveForTerm(name string) (sshx.DialConfig, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.noVaultLocked() {
		return sshx.DialConfig{}, errNoVault
	}
	if h.lockedLocked() {
		return sshx.DialConfig{}, ErrLocked
	}
	return h.resolveLocked(name)
}

// resolveLocked stamps what it read, under the h.mu a server change holds
// too, so that the change can refuse it (Registry.Supersede).
func (h *Hub) resolveLocked(name string) (sshx.DialConfig, error) {
	return h.stampLocked(name, h.deps)
}

func (h *Hub) stampLocked(name string, d *mcpserver.Deps) (sshx.DialConfig, error) {
	dc, err := d.Resolve(name)
	dc.Epoch = h.reg.Epoch(name)
	return dc, err
}

// resolveForAI checks the server (exists, AIVisible, unlocked, pinned) and
// resolves it in one locked section, under the strict lock rule. Exec calls
// it after approval, since the vault may have been locked or reloaded during
// the wait.
func (h *Hub) resolveForAI(name string) (sshx.DialConfig, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.checkLocked(name); err != nil {
		return sshx.DialConfig{}, err
	}
	dc, err := h.resolveLocked(name)
	if err != nil {
		return sshx.DialConfig{}, &hiddenError{ai: ErrConnFailed, detail: err}
	}
	return dc, nil
}

// resolveForAuto is Exec's first resolve. It uses the grant rule: under soft
// lock a server with a live grant resolves. autoStart then decides whether
// the request runs; one that does not never reaches the broker while locked.
// A failure for a server that has a grant ends the grant ("server changed"),
// as autoStart does: otherwise this call would fail before autoStart looked,
// and the grant would hold on, under soft lock with the key in memory. ErrLocked
// is the exception: a hard lock ends every grant itself, and under soft lock it
// means the ceiling has passed, which the next tick ends. The error returned
// is the same either way.
func (h *Hub) resolveForAuto(name string) (sshx.DialConfig, error) {
	h.mu.Lock()
	err := h.checkGrantLocked(name)
	if err == nil {
		var dc sshx.DialConfig
		if dc, err = h.resolveAutoLocked(name); err == nil {
			h.mu.Unlock()
			return dc, nil
		}
		err = &hiddenError{ai: ErrConnFailed, detail: err}
	}
	ended := !errors.Is(err, ErrLocked) && h.endGrantLocked(name)
	if ended {
		h.auditGrantEnded(name, "server changed")
	}
	h.mu.Unlock()
	if ended {
		h.notifyGrantEnded(name, "server changed")
	}
	return sshx.DialConfig{}, err
}

// hiddenError shows the AI only ai; detail is for the audit and stderr.
type hiddenError struct{ ai, detail error }

func (e *hiddenError) Error() string { return e.ai.Error() }
func (e *hiddenError) Unwrap() error { return e.ai }

// forAI maps an exec error to what the AI may see. A timeout carries no
// host or path and passes through; every other SSH error is replaced.
func forAI(err error) error {
	switch {
	case errors.Is(err, sshx.ErrHostKeyMismatch):
		return ErrHostKeyFailed
	case errors.Is(err, sshx.ErrConfigChanged):
		return ErrServerChanged
	case errors.Is(err, sshx.ErrTimeout), errors.Is(err, config.ErrStdinSudo):
		return err
	case errors.Is(err, sshx.ErrStdinUnsupported):
		return config.ErrStdinSu // a su password saved while the request waited
	}
	return ErrConnFailed
}

// detail is the full text of err for the audit and stderr.
func detail(err error) string {
	var he *hiddenError
	if errors.As(err, &he) {
		return he.detail.Error()
	}
	return err.Error()
}

func redactorFor(dcs ...sshx.DialConfig) *config.Redactor {
	var secrets []string
	for _, dc := range dcs {
		secrets = append(secrets, dc.Password, dc.SuPassword, dc.SudoPassword, dc.Passphrase)
	}
	return config.NewRedactor(secrets...)
}

// target is the endpoint an approval is for, as the approval card shows it.
func target(dc sshx.DialConfig) string {
	return dc.User + "@" + net.JoinHostPort(dc.Host, strconv.Itoa(dc.Port))
}

func (h *Hub) Exec(ctx context.Context, r ExecRequest) (ExecResponse, error) {
	dc, err := h.resolveForAuto(r.Server)
	if err != nil {
		var he *hiddenError
		if errors.As(err, &he) {
			fmt.Fprintf(os.Stderr, "hub: resolve %q: %v\n", r.Server, he.detail)
		}
		if errors.Is(err, ErrNoVault) {
			// No vault means no secrets, so there is nothing to redact. Nothing
			// is validated yet either: cap every AI-supplied field so a call
			// cannot write megabytes to the audit log.
			c := config.CapOutput
			h.record(broker.AuditRecord{Time: time.Now(), Client: c(r.Client, 256), Server: c(r.Server, 256),
				Command: c(r.Command, 4096), Description: c(r.Description, 500), Stdin: c(r.Stdin, 4096), Sudo: r.Sudo, Outcome: "error", Reason: err.Error()})
		}
		return ExecResponse{}, err
	}
	red := redactorFor(dc)
	cmd, err := config.SanitizeCommand(r.Command, -1)
	if err != nil {
		return ExecResponse{}, err
	}
	// R39: the description is shown and audited, never executed.
	if err := config.ValidateDescription(r.Description); err != nil {
		return ExecResponse{}, err
	}
	if err := config.ValidateStdin(r.Stdin); err != nil {
		return ExecResponse{}, err
	}
	if r.Stdin != "" {
		if r.Sudo {
			return ExecResponse{}, config.ErrStdinSudo
		}
		if dc.SuPassword != "" {
			return ExecResponse{}, config.ErrStdinSu
		}
	}
	timeout := clampTimeout(r.TimeoutSec)

	req := broker.Request{Client: r.Client, Server: r.Server, Target: target(dc), Command: cmd, Description: r.Description, Stdin: r.Stdin, Sudo: r.Sudo, TimeoutSec: timeout}
	base := broker.AuditRecord{Time: time.Now(), Client: r.Client, Server: r.Server, Command: red.Redact(cmd), Description: red.Redact(r.Description), Stdin: red.Redact(r.Stdin), Sudo: r.Sudo, TimeoutSec: timeout}

	ar, skip := h.autoStart(ctx, r.Server, r.Sudo)
	if ar != nil {
		defer ar.done()
		return h.autoExec(ar, dc, r, cmd, timeout, base)
	}
	// While the UI is locked nobody can decide: fail now instead of pending
	// for five minutes. Checked after autoStart, so it also covers the run
	// that just ended the last grant and hard-locked the hub. Not audited,
	// like the ErrLocked of a host with no grant: ErrAutoBusy tells the AI to
	// retry, and a polling client would append a record per retry for as long
	// as the soft lock lasts.
	if h.Locked() {
		switch skip {
		case skipBusy:
			return ExecResponse{}, ErrAutoBusy
		case skipSudo:
			return ExecResponse{}, ErrNeedsApproval
		}
		return ExecResponse{}, ErrLocked
	}

	submitted := time.Now()
	d, err := h.broker.Submit(ctx, req)
	if err != nil {
		return ExecResponse{}, err // ErrTooManyPending, or ctx.Err() when withdrawn
	}
	base.WaitMs = time.Since(submitted).Milliseconds()
	switch d.Outcome {
	case broker.Expired:
		base.Outcome = string(broker.Expired)
		h.record(base)
		return ExecResponse{}, ErrExpired
	case broker.Denied:
		base.Outcome, base.Reason = string(broker.Denied), d.Reason
		h.record(base)
		return ExecResponse{}, &DeniedError{Reason: d.Reason}
	case broker.SentToTab:
		base.Outcome = string(broker.SentToTab)
		h.record(base)
		return ExecResponse{Stdout: mcpserver.SentToTabText}, nil
	}

	// Approved: count as running so the idle auto-lock waits for it, but only
	// for runningHold. AI traffic never touches lastActivity: the idle clock is
	// UI input only.
	h.mu.Lock()
	h.running++
	h.mu.Unlock()
	release := sync.OnceFunc(func() {
		h.mu.Lock()
		h.running--
		h.mu.Unlock()
	})
	defer release()
	defer time.AfterFunc(runningHold, release).Stop()

	if ctx.Err() != nil {
		base.Outcome = string(broker.ApprovedButCancelled)
		h.record(base)
		return ExecResponse{}, ctx.Err()
	}
	dc2, err := h.resolveForAI(r.Server)
	if err != nil {
		base.Outcome, base.Reason = "error", red.Redact(detail(err))
		h.record(base)
		fmt.Fprintf(os.Stderr, "hub: resolve %q: %s\n", r.Server, base.Reason)
		return ExecResponse{}, err
	}
	if target(dc2) != target(dc) || dc2.HostKey != dc.HostKey {
		base.Outcome = "error"
		base.Reason = fmt.Sprintf("server changed: approved %s %s, now %s %s", target(dc), dc.HostKey, target(dc2), dc2.HostKey)
		h.record(base)
		return ExecResponse{}, ErrServerChanged
	}
	// Secrets may have changed on a reload during the wait; mask both sets.
	red = redactorFor(dc, dc2)
	base.Command, base.Description, base.Stdin = red.Redact(cmd), red.Redact(r.Description), red.Redact(r.Stdin)
	return h.run(ctx, r.Server, dc2, cmd, r.Stdin, r.Sudo, timeout, base, red)
}

// run executes cmd on name with dc, audits base (Outcome, exit code, sizes,
// reason, redacted counts), and returns what the AI sees. It is the tail of
// both the approved and the auto-allowed path.
func (h *Hub) run(ctx context.Context, name string, dc sshx.DialConfig, cmd, stdin string, sudo bool, timeout int, base broker.AuditRecord, red *config.Redactor) (ExecResponse, error) {
	ex := h.executor(name, dc)

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	start := time.Now()
	var res sshx.ExecResult
	var err error
	switch {
	case stdin != "" && sudo: // refused before the broker; never run unprivileged
		err = config.ErrStdinSudo
	case stdin != "":
		res, err = ex.ExecStdin(runCtx, cmd, stdin)
	case sudo:
		res, err = ex.ExecSudo(runCtx, cmd)
	default:
		res, err = ex.Exec(runCtx, cmd)
	}
	base.DurationMs = time.Since(start).Milliseconds()
	base.StdoutBytes, base.StderrBytes = len(res.Stdout), len(res.Stderr)
	if err != nil {
		base.Reason = red.Redact(err.Error())
		if errors.Is(err, sshx.ErrCancelled) {
			base.Outcome = "cancelled_running"
			h.record(base)
			return ExecResponse{}, ErrCancelledRunning
		}
		base.Outcome = "error"
		h.record(base)
		fmt.Fprintf(os.Stderr, "hub: exec on %q: %s\n", name, base.Reason)
		if aiErr := forAI(err); aiErr != err {
			return ExecResponse{}, aiErr
		}
		return ExecResponse{}, errors.New(base.Reason)
	}
	// Patterns run before the cap, only over the parts the cap keeps: a cap
	// through a PEM block or a password= line would leave a piece that no
	// longer matches.
	stdout, stderr, counts := config.RedactCapStreams(red, res.Stdout, res.Stderr, config.DefaultOutputCap)
	code := res.ExitCode
	base.Outcome, base.ExitCode, base.Redacted = string(broker.Allowed), &code, counts
	h.record(base)
	return ExecResponse{ExitCode: res.ExitCode, Stdout: stdout, Stderr: stderr, Redacted: counts, DurationMs: base.DurationMs}, nil
}
