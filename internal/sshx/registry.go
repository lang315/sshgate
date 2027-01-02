package sshx

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
)

func ConfigHash(c DialConfig) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%d|%s|%s|%s|%s|%s|%s|%s|%s|%s|%v|%x|%s", c.Host, c.Port, c.User, c.Auth,
		c.Password, c.PrivateKey, c.Passphrase, c.SuPassword, c.SudoPassword, c.HostKey, c.HostKeyAlgo, c.Insecure, c.SEKeyBlob, c.PublicKey)
	return hex.EncodeToString(h.Sum(nil))
}

type Registry struct {
	mu sync.Mutex
	m  map[string]*Manager

	// Its own lock, so Epoch and Supersede never wait for mu, which closing a
	// manager can hold for a while.
	epochMu sync.Mutex
	epochs  map[string]uint64
}

func NewRegistry() *Registry {
	return &Registry{m: map[string]*Manager{}, epochs: map[string]uint64{}}
}

// Epoch stamps a DialConfig for name (DialConfig.Epoch). Take it together
// with the settings, so that Supersede cannot come between the two.
func (r *Registry) Epoch(name string) uint64 {
	r.epochMu.Lock()
	defer r.epochMu.Unlock()
	return r.epochs[name]
}

// Supersede refuses every DialConfig stamped for name so far: Get answers
// them with a manager that only fails. CloseStale then ends the connection
// they made before.
func (r *Registry) Supersede(name string) {
	r.epochMu.Lock()
	defer r.epochMu.Unlock()
	r.epochs[name]++
}

// Get compares against the manager's current config, pin included, so a
// manager that just learned the pin cfg now carries is kept. An empty pin in
// a non-strict cfg means the caller has none to offer (--host mode): the
// manager's learned pin still governs its redials. A strict (hub) caller's
// empty pin means "unpinned" and is never filled from the cache. A superseded
// cfg gets a manager that fails with ErrConfigChanged, and leaves the one in
// use alone.
func (r *Registry) Get(name string, cfg DialConfig) *Manager {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cfg.Epoch != r.Epoch(name) {
		mgr := NewManager(cfg)
		mgr.retired.Store(true)
		return mgr
	}
	if mgr, ok := r.m[name]; ok {
		cur := mgr.currentConfig()
		want := cfg
		if want.HostKey == "" && !want.StrictHostKey {
			want.HostKey = cur.HostKey
		}
		if cur.Epoch == cfg.Epoch && ConfigHash(cur) == ConfigHash(want) {
			return mgr
		}
		mgr.retire()
	}
	mgr := NewManager(cfg)
	r.m[name] = mgr
	return mgr
}

// Close closes and forgets name's manager; its terminals see EOF.
func (r *Registry) Close(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if mgr, ok := r.m[name]; ok {
		mgr.retire()
		delete(r.m, name)
	}
}

// Drop is Close for the caller's own manager: one registered since stays.
func (r *Registry) Drop(name string, mgr *Manager) {
	r.mu.Lock()
	defer r.mu.Unlock()
	mgr.retire()
	if r.m[name] == mgr {
		delete(r.m, name)
	}
}

// CloseStale is Close, but only for a manager older than the last Supersede:
// one opened since has the new settings.
func (r *Registry) CloseStale(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if mgr, ok := r.m[name]; ok && mgr.cfg.Epoch != r.Epoch(name) {
		mgr.retire()
		delete(r.m, name)
	}
}

func (r *Registry) CloseAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, mgr := range r.m {
		mgr.retire()
	}
	r.m = map[string]*Manager{}
}
