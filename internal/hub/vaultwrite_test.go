package hub

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/sshx"
)

// No lock can land inside a vault write: each holds h.mu from taking the key
// until the vault is read back. Otherwise a write could still reach the disk
// after the user locked the vault.
func TestVaultCannotLockDuringAWrite(t *testing.T) {
	pub := inboundPub(t)
	writes := map[string]func(h *Hub) error{
		"save server": func(h *Hub) error {
			return h.SaveServer("", config.ServerInput{Name: "added", Host: "h", Port: 22, User: "u", Auth: "agent"})
		},
		"delete server": func(h *Hub) error { return h.DeleteServer("fs") },
		"forget key":    func(h *Hub) error { return h.ForgetHostKey("fs") },
		"auto-allow":    func(h *Hub) error { return h.SetAutoAllow("fs", "forever") },
		"limit":         func(h *Hub) error { return h.SetSoftLockLimit("3d") },
		"inbound":       func(h *Hub) error { return h.AddInbound("laptop", pub, "1.2.3.4") },
		"save tunnel": func(h *Hub) error {
			_, err := h.SaveTunnel("fs", config.Tunnel{Kind: "local", ListenPort: 15999, TargetHost: "127.0.0.1", TargetPort: 5432})
			return err
		},
		"delete tunnel": func(h *Hub) error { return h.DeleteTunnel("fs", "t0") },
		"trust": func(h *Hub) error {
			return h.recordTrust("unpinned", sshx.DialConfig{Host: "h", Port: 22, HostKey: "SHA256:abc", HostKeyAlgo: "ssh-ed25519"})
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			if name == "inbound" {
				skipOnWindows(t)
			}
			fx, _ := aiFiles(t)
			t.Cleanup(fx.h.Close)
			fx.h.o.AuthorizedKeysPath = filepath.Join(t.TempDir(), "authorized_keys") // never the user's own
			fx.h.o.InboundBinary = testBin
			if err := config.Update(fx.store, fx.h.deps.MasterKey, func(f *config.File) error {
				f.Servers[0].Tunnels = []config.Tunnel{{ID: "t0", Kind: "local", ListenPort: 15998, TargetHost: "127.0.0.1", TargetPort: 1}}
				f.Servers = append(f.Servers, config.Server{Name: "unpinned", Host: "h", Port: 22, User: "u", Auth: "agent"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := fx.h.Reload(); err != nil {
				t.Fatal(err)
			}
			checkWriteHoldsLock(t, fx.h, fx.store, func() error { return write(fx.h) })
		})
	}
	t.Run("import", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("importHub's ssh config is POSIX")
		}
		fx := importHub(t)
		checkWriteHoldsLock(t, fx.h, fx.store, func() error {
			got, _, err := fx.h.ImportApply(context.Background(), []string{"web"})
			if err == nil && strings.Join(got, ",") != "web" {
				err = errors.New("nothing imported")
			}
			return err
		})
	})
}

// checkWriteHoldsLock blocks the store while write runs, and wants h.mu held
// for as long as the write waits.
func checkWriteHoldsLock(t *testing.T, h *Hub, store string, write func() error) {
	t.Helper()
	blocked, free := make(chan struct{}), make(chan struct{})
	storeDone, done := make(chan struct{}), make(chan error, 1)
	errFree := errors.New("store released")
	key := append([]byte(nil), h.deps.MasterKey...)
	go func() {
		defer close(storeDone)
		_ = config.Update(store, key, func(*config.File) error { close(blocked); <-free; return errFree })
	}()
	<-blocked
	go func() { done <- write() }()
	held := time.Time{}
	for deadline := time.Now().Add(2 * time.Second); held.IsZero() || time.Since(held) < 100*time.Millisecond; time.Sleep(time.Millisecond) {
		if h.mu.TryLock() {
			h.mu.Unlock()
			held = time.Time{}
		} else if held.IsZero() {
			held = time.Now()
		}
		if time.Now().After(deadline) {
			t.Error("the vault can be locked while this write waits")
			break
		}
	}
	close(free)
	<-storeDone
	if err := <-done; err != nil {
		t.Errorf("write: %v", err)
	}
}
