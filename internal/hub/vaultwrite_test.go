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

// vaultWrite is one way the hub writes its vault, ready to run.
type vaultWrite struct {
	h     *Hub
	store string
	run   func() error
}

// vaultWrites has every kind but vault.create, which needs no key. Each call
// sets up its own hub.
func vaultWrites() map[string]func(t *testing.T) vaultWrite {
	out := map[string]func(t *testing.T) vaultWrite{
		"import": func(t *testing.T) vaultWrite {
			if runtime.GOOS == "windows" {
				t.Skip("importHub's ssh config is POSIX")
			}
			fx := importHub(t)
			return vaultWrite{fx.h, fx.store, func() error {
				got, _, err := fx.h.ImportApply(context.Background(), []string{"web"})
				if err == nil && strings.Join(got, ",") != "web" {
					err = errors.New("nothing imported")
				}
				return err
			}}
		},
		"create key": func(t *testing.T) vaultWrite {
			h, dir, _ := keyHub(t)
			return vaultWrite{h, filepath.Join(dir, "servers.json"), func() error {
				_, err := h.CreateKey(context.Background(), "k")
				return err
			}}
		},
		"delete key": func(t *testing.T) vaultWrite {
			h, dir, _ := keyHub(t)
			if _, err := h.CreateKey(context.Background(), "k"); err != nil {
				t.Fatal(err)
			}
			return vaultWrite{h, filepath.Join(dir, "servers.json"), func() error { return h.DeleteKey("k") }}
		},
	}
	for name, run := range map[string]func(t *testing.T, h *Hub) error{
		"save server": func(_ *testing.T, h *Hub) error {
			return h.SaveServer("", config.ServerInput{Name: "added", Host: "h", Port: 22, User: "u", Auth: "agent"})
		},
		"delete server":  func(_ *testing.T, h *Hub) error { return h.DeleteServer("fs") },
		"forget key":     func(_ *testing.T, h *Hub) error { return h.ForgetHostKey("fs") },
		"auto-allow on":  func(_ *testing.T, h *Hub) error { return h.SetAutoAllow("fs", "forever") },
		"auto-allow off": func(_ *testing.T, h *Hub) error { return h.SetAutoAllow("fs", "off") },
		"limit":          func(_ *testing.T, h *Hub) error { return h.SetSoftLockLimit("3d") },
		"inbound":        func(t *testing.T, h *Hub) error { return h.AddInbound("laptop", inboundPub(t), "1.2.3.4") },
		"save tunnel": func(_ *testing.T, h *Hub) error {
			_, err := h.SaveTunnel("fs", config.Tunnel{Kind: "local", ListenPort: 15999, TargetHost: "127.0.0.1", TargetPort: 5432})
			return err
		},
		"delete tunnel": func(_ *testing.T, h *Hub) error { return h.DeleteTunnel("fs", "t0") },
		"trust": func(_ *testing.T, h *Hub) error {
			return h.recordTrust("unpinned", sshx.DialConfig{Host: "h", Port: 22, HostKey: "SHA256:abc", HostKeyAlgo: "ssh-ed25519"})
		},
	} {
		out[name] = func(t *testing.T) vaultWrite {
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
			if name == "auto-allow off" {
				if err := fx.h.SetAutoAllow("fs", "forever"); err != nil {
					t.Fatal(err)
				}
			}
			return vaultWrite{fx.h, fx.store, func() error { return run(t, fx.h) }}
		}
	}
	return out
}

// No lock can land inside a vault write: each holds h.mu while it waits for
// the store, and whoever gets h.mu next finds the change in memory too.
// Otherwise a write could still reach the disk after the user locked the vault.
func TestVaultCannotLockDuringAWrite(t *testing.T) {
	for name, setup := range vaultWrites() {
		t.Run(name, func(t *testing.T) {
			w := setup(t)
			h := w.h
			blocked, free := make(chan struct{}), make(chan struct{})
			storeDone, done := make(chan struct{}), make(chan error, 1)
			key := append([]byte(nil), h.deps.MasterKey...)
			go func() {
				defer close(storeDone)
				_ = config.Update(w.store, key, func(*config.File) error { close(blocked); <-free; return errors.New("no change") })
			}()
			<-blocked
			go func() { done <- w.run() }()
			// Long, since a write may be slow to reach the store; it only runs out on a bug.
			held, deadline := time.Time{}, time.Now().Add(20*time.Second)
			for held.IsZero() || time.Since(held) < 100*time.Millisecond {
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
				time.Sleep(time.Millisecond)
			}
			next := make(chan [2]uint64, 1)
			go func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				f, err := config.Load(w.store)
				if err != nil {
					t.Error(err)
					f = &config.File{}
				}
				next <- [2]uint64{uint64(h.deps.File.Revision), uint64(f.Revision)}
			}()
			time.Sleep(10 * time.Millisecond) // let it queue for h.mu
			close(free)
			<-storeDone
			if err := <-done; err != nil {
				t.Errorf("write: %v", err)
			}
			if r := <-next; r[0] != r[1] {
				t.Errorf("h.mu was free between the write and the reload: memory has revision %d, the file %d", r[0], r[1])
			}
		})
	}
}

// A write that lands but cannot be read back is still audited.
func TestVaultWriteWithFailedReloadIsAudited(t *testing.T) {
	for name, setup := range vaultWrites() {
		if name == "auto-allow on" { // reads the vault first, so it never gets to write
			continue
		}
		t.Run(name, func(t *testing.T) {
			w := setup(t)
			before, _ := config.Load(w.store)
			_, was := readAudit(t, w.store)
			loadStore = func(string) (*config.File, error) { return nil, errors.New("boom") }
			t.Cleanup(func() { loadStore = config.Load })
			err := w.run()
			if quiet := name == "trust" || name == "create key"; (err == nil) != quiet {
				t.Errorf("err = %v", err)
			}
			if after, _ := config.Load(w.store); after.Revision == before.Revision {
				t.Error("nothing was written")
			}
			if _, recs := readAudit(t, w.store); len(recs) != len(was)+1 {
				t.Errorf("%d new audit records, want 1", len(recs)-len(was))
			}
		})
	}
}
