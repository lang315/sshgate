package hub

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/sshx"
)

// serverChanges is every way the user can change where "fs" connects to.
func serverChanges(fx filesFixture) map[string]func() error {
	return map[string]func() error{
		"edit": func() error {
			f, err := config.Load(fx.store)
			if err != nil {
				return err
			}
			s := f.Servers[0]
			return fx.h.SaveServer("fs", config.ServerInput{Name: "fs", Host: s.Host, Port: s.Port, User: s.User + "2", Auth: s.Auth, KeyPath: s.KeyPath, AIVisible: s.AIVisible})
		},
		"delete": func() error { return fx.h.DeleteServer("fs") },
		"forget": func() error { return fx.h.ForgetHostKey("fs") },
	}
}

// Work that read the server just before the user changed it must not connect
// with what it read: the change has already ended everything it could see.
func TestServerChangeStopsWorkThatIsJustStarting(t *testing.T) {
	for _, name := range []string{"edit", "delete", "forget"} {
		t.Run(name, func(t *testing.T) {
			fx, _ := aiFiles(t)
			t.Cleanup(fx.h.Close)
			dc, err := fx.h.resolveForTerm("fs")
			if err != nil {
				t.Fatal(err)
			}
			early := fx.h.Registry().Get("fs", dc) // has the connection object, has not dialed
			if err := serverChanges(fx)[name](); err != nil {
				t.Fatal(err)
			}
			if _, err := early.SFTP(); !errors.Is(err, sshx.ErrConfigChanged) {
				t.Errorf("dialing after the change: %v", err)
			}
			if _, err := fx.h.Registry().Get("fs", dc).SFTP(); !errors.Is(err, sshx.ErrConfigChanged) {
				t.Errorf("connecting after the change: %v", err)
			}
			if err := fx.h.startTunnel("fs", config.Tunnel{ID: "t", Kind: "local", ListenPort: 1, TargetHost: "h", TargetPort: 1}, "", 0, dc); err == nil || err.Error() != "server changed" {
				t.Errorf("tunnel: %v", err)
			}
			if _, _, fail := fx.h.connectTunnel(config.Tunnel{ID: "t", Kind: "local", ListenPort: 1}, "fs", dc); fail == nil || !fail.retry {
				t.Errorf("a reconnecting tunnel gives up instead of reading the server again: %+v", fail)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if _, err := fx.h.executor("fs", dc).Exec(ctx, "id"); !errors.Is(forAI(err), ErrServerChanged) {
				t.Errorf("exec: %v", err)
			}
			cancel()
		})
	}
}

// The refusal must not hit what starts after the change, nor the other way
// round: a late starter used to close the new connection.
func TestServerChangeLeavesNewWorkAlone(t *testing.T) {
	fx, _ := aiFiles(t)
	t.Cleanup(fx.h.Close)
	old, err := fx.h.resolveForTerm("fs")
	if err != nil {
		t.Fatal(err)
	}
	if err := serverChanges(fx)["edit"](); err != nil {
		t.Fatal(err)
	}
	now, err := fx.h.resolveForTerm("fs")
	if err != nil {
		t.Fatal(err)
	}
	mgr := fx.h.Registry().Get("fs", now)
	c, err := mgr.SFTP()
	if err != nil {
		t.Fatal(err)
	}
	_ = fx.h.Registry().Get("fs", old)
	fx.h.endServerWork("fs") // the edit's own clean-up, running after the new open
	if _, err := c.Getwd(); err != nil {
		t.Errorf("a late start or the clean-up closed the new connection: %v", err)
	}
	if fx.h.Registry().Get("fs", now) != mgr {
		t.Error("the new connection was replaced")
	}
}

// Forgetting the host key denies what waits for approval on that server, as
// an edit or a delete does.
func TestServerChangeDeniesPending(t *testing.T) {
	for _, name := range []string{"edit", "delete", "forget"} {
		fx, _ := aiFiles(t)
		t.Cleanup(fx.h.Close)
		c := make(chan error, 1)
		go func() {
			_, err := fx.h.Exec(context.Background(), ExecRequest{Client: "c", Server: "fs", Command: "id"})
			c <- err
		}()
		waitPending(t, fx.h.Broker(), 1)
		id := fx.h.Broker().Pending()[0].ID
		if err := serverChanges(fx)[name](); err != nil {
			t.Fatal(err)
		}
		if len(fx.h.Broker().Pending()) != 0 {
			t.Errorf("%s: the request still waits", name)
			_ = fx.h.Broker().Decide(id, broker.Decision{Outcome: broker.Denied})
		}
		var d *DeniedError
		if err := <-c; !errors.As(err, &d) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A key the user confirmed for a server they then changed is not pinned, and
// the failed open closes its own connection, not one opened since.
func TestTrustedOpenOvertakenByAnEdit(t *testing.T) {
	fx, _ := aiFiles(t)
	t.Cleanup(fx.h.Close)
	dc, err := fx.h.resolveForTerm("new") // unpinned
	if err != nil {
		t.Fatal(err)
	}
	dc.HostKey, dc.HostKeyAlgo = fx.srv.Fingerprint(), "ssh-ed25519"
	late := fx.h.Registry().Get("new", dc)
	if _, err := late.SFTP(); err != nil {
		t.Fatal(err)
	}
	f, err := config.Load(fx.store)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := f.FindServer("new")
	if err := fx.h.SaveServer("new", config.ServerInput{Name: "new", Host: s.Host, Port: s.Port, User: "other", Auth: s.Auth, KeyPath: s.KeyPath}); err != nil {
		t.Fatal(err)
	}
	now, err := fx.h.resolveForTerm("new")
	if err != nil {
		t.Fatal(err)
	}
	now.HostKey, now.HostKeyAlgo = dc.HostKey, dc.HostKeyAlgo
	mgr := fx.h.Registry().Get("new", now)
	c, err := mgr.SFTP()
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.h.recordTrust("new", dc); !errors.Is(err, sshx.ErrConfigChanged) {
		t.Errorf("recordTrust: %v", err)
	}
	fx.h.Registry().Drop("new", late)
	if _, err := c.Getwd(); err != nil || fx.h.Registry().Get("new", now) != mgr {
		t.Errorf("the late open closed the new connection: %v", err)
	}
}

// Under soft lock a run resolves with the key kept for it; what it resolves
// must connect on a server that was edited before.
func TestSoftLockedRunConnectsAfterAnEdit(t *testing.T) {
	fx, _ := aiFiles(t)
	t.Cleanup(fx.h.Close)
	if err := serverChanges(fx)["edit"](); err != nil {
		t.Fatal(err)
	}
	if err := fx.h.SetAutoAllow("fs", "15m"); err != nil {
		t.Fatal(err)
	}
	softLockForTest(fx.h)
	dc, err := fx.h.resolveForAuto("fs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.h.Registry().Get("fs", dc).SFTP(); err != nil {
		t.Fatal(err)
	}
}
