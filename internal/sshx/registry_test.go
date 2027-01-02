package sshx

import (
	"errors"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/sshx/sshtest"
)

func TestRegistryReusesSameConfig(t *testing.T) {
	r := NewRegistry()
	cfg := DialConfig{Host: "h", Port: 22, User: "u", Auth: "password", Password: "p"}
	m1 := r.Get("a", cfg)
	m2 := r.Get("a", cfg)
	if m1 != m2 {
		t.Fatal("same name+config should reuse manager")
	}
}

func TestRegistryReplacesOnConfigChange(t *testing.T) {
	r := NewRegistry()
	m1 := r.Get("a", DialConfig{Host: "h", Port: 22, User: "u", Auth: "password", Password: "p"})
	m2 := r.Get("a", DialConfig{Host: "h2", Port: 22, User: "u", Auth: "password", Password: "p"})
	if m1 == m2 {
		t.Fatal("config change should create a new manager")
	}
}

func TestRegistryReplacesOnPassphraseChange(t *testing.T) {
	r := NewRegistry()
	base := DialConfig{Host: "h", Port: 22, User: "u", Auth: "key", PrivateKey: "KEY", Passphrase: "old"}
	m1 := r.Get("a", base)
	changed := base
	changed.Passphrase = "new"
	m2 := r.Get("a", changed)
	if m1 == m2 {
		t.Fatal("passphrase change must create a new manager")
	}
}

func TestRegistryReplacesOnHostKeyChange(t *testing.T) {
	r := NewRegistry()
	base := DialConfig{Host: "h", Port: 22, User: "u", Auth: "agent", HostKey: "SHA256:old"}
	m1 := r.Get("a", base)
	changed := base
	changed.HostKey = "SHA256:new"
	if r.Get("a", changed) == m1 {
		t.Fatal("host key change must create a new manager")
	}
}

// A manager that learned its pin by TOFU is kept when the caller comes back
// with that same pin from the store.
func TestRegistryKeepsManagerAfterLearningSamePin(t *testing.T) {
	srv := sshtest.Start(t)
	var learned string
	cfg := DialConfig{Host: srv.Host, Port: srv.Port, User: "u", Password: "p", Auth: "password", TimeoutMs: 30000,
		OnLearnHostKey: func(fp string) { learned = fp }}
	r := NewRegistry()
	t.Cleanup(r.CloseAll)
	m1 := r.Get("a", cfg)
	sess, err := m1.OpenSession()
	if err != nil {
		t.Fatal(err)
	}
	sess.Close()
	if learned == "" {
		t.Fatal("no host key learned")
	}
	pinned := cfg
	pinned.HostKey = learned
	if r.Get("a", pinned) != m1 {
		t.Fatal("manager that learned the same pin must be reused")
	}
}

// After TOFU, a redial on the same manager must verify the learned key, not
// trust on first use again.
func TestRedialVerifiesLearnedHostKey(t *testing.T) {
	srv := sshtest.Start(t)
	m := NewManager(DialConfig{Host: srv.Host, Port: srv.Port, User: "u", Password: "p", Auth: "password", TimeoutMs: 30000,
		OnLearnHostKey: func(string) {}})
	t.Cleanup(m.Close)
	sess, err := m.OpenSession()
	if err != nil {
		t.Fatal(err)
	}
	sess.Close()
	m.Close() // drop the client; the next call redials
	srv.RotateHostKey(t)
	if _, err := m.OpenSession(); !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("redial with a different host key must fail, got %v", err)
	}
}

// A caller with no pin (--host mode, or a store that could not record the
// learned key) must not tear down the manager that learned one.
func TestRegistryKeepsLearnedManagerForEmptyPin(t *testing.T) {
	srv := sshtest.Start(t)
	cfg := DialConfig{Host: srv.Host, Port: srv.Port, User: "u", Password: "p", Auth: "password", TimeoutMs: 30000}
	r := NewRegistry()
	t.Cleanup(r.CloseAll)
	m1 := r.Get("a", cfg)
	sess, err := m1.OpenSession()
	if err != nil {
		t.Fatal(err)
	}
	sess.Close()
	if r.Get("a", cfg) != m1 {
		t.Fatal("empty-pin caller replaced the manager that learned a pin")
	}
}

// Supersede refuses settings read before it, without touching a connection
// made with the new ones; CloseStale ends only what is older.
func TestRegistrySupersede(t *testing.T) {
	r := NewRegistry()
	old := DialConfig{Host: "h", Port: 1, User: "u", Epoch: r.Epoch("x")}
	m := r.Get("x", old)
	r.Supersede("x")
	now := old
	now.Epoch = r.Epoch("x")
	stale := r.Get("x", old)
	if _, err := stale.Client(); stale == m || !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("old settings after Supersede: %v", err)
	}
	stale.StartKeepalive(time.Hour, nil)
	if stale.kaStop != nil {
		t.Fatal("a refused manager keeps a goroutine")
	}
	r.CloseStale("x")
	if _, err := m.Client(); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("the old manager still dials: %v", err)
	}
	fresh := r.Get("x", now) // the same settings, read again
	r.CloseStale("x")
	r.Get("x", old)
	if r.Get("x", now) != fresh || fresh.retired.Load() {
		t.Fatal("the new connection was dropped")
	}
	other := now
	other.Password = "changed outside the hub"
	r.Get("x", other)
	if !fresh.retired.Load() {
		t.Fatal("a replaced manager can still dial")
	}
}
