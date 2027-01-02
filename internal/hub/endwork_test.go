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
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if _, err := fx.h.executor("fs", dc).Exec(ctx, "id"); !errors.Is(forAI(err), ErrServerChanged) {
				t.Errorf("exec: %v", err)
			}
			cancel()
			trust := dc
			trust.HostKey, trust.HostKeyAlgo = "SHA256:abc", "ssh-ed25519"
			if err := fx.h.recordTrust("fs", trust); err == nil {
				t.Error("a key confirmed for the old server was pinned")
			}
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
	// The edit dropped the pin with the user; put it back as a trusted open would.
	now, err := fx.h.resolveForTerm("fs")
	if err != nil {
		t.Fatal(err)
	}
	now.HostKey, now.HostKeyAlgo = old.HostKey, old.HostKeyAlgo
	mgr := fx.h.Registry().Get("fs", now)
	c, err := mgr.SFTP()
	if err != nil {
		t.Fatal(err)
	}
	_ = fx.h.Registry().Get("fs", old)
	if _, err := c.Getwd(); err != nil {
		t.Errorf("a late start with the old settings closed the new connection: %v", err)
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
