package hub

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/files"
)

// asks is one request of each kind an AI can make, on the server "fs".
func asks(t *testing.T, fx filesFixture, proj, desc string) map[string]func(ctx context.Context) error {
	t.Helper()
	os.WriteFile(filepath.Join(proj, "f"), []byte("x"), 0o644)
	return map[string]func(ctx context.Context) error{
		"exec": func(ctx context.Context) error {
			_, err := fx.h.Exec(ctx, ExecRequest{Client: "c", Server: "fs", Command: "echo " + desc, Description: desc, TimeoutSec: 1})
			return err
		},
		"upload": func(ctx context.Context) error {
			_, err := fx.h.Transfer(ctx, TransferRequest{Client: "c", Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"f"}, Remote: []string{"/home"}, Description: desc})
			return err
		},
		"secrets": func(ctx context.Context) error {
			_, err := fx.h.RequestSecrets(ctx, SecretsRequest{Client: "c", Server: "fs", Path: "/home/.env", Keys: []string{"K"}, Description: desc})
			return err
		},
		"ports": func(ctx context.Context) error {
			return fx.h.OpenPorts(ctx, OpenPortsRequest{Client: "c", Server: "fs", Dir: stackDir, Ports: []string{freeLocalPort(t) + ":5432"}, Description: desc})
		},
	}
}

func freeLocalPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
}

// Every kind of AI request meets the same end when something changes while it
// waits: the same error for the AI, one audit record, and nothing runs.
func TestEveryApprovalEndsTheSameWay(t *testing.T) {
	edit := func(fn func(s *config.Server)) func(t *testing.T, fx filesFixture) {
		return func(t *testing.T, fx filesFixture) {
			if err := config.Update(fx.store, fx.h.deps.MasterKey, func(f *config.File) error { fn(&f.Servers[0]); return nil }); err != nil {
				t.Fatal(err)
			}
			if err := fx.h.Reload(); err != nil {
				t.Fatal(err)
			}
		}
	}
	denied := &DeniedError{}
	for _, tc := range []struct {
		name    string
		during  func(t *testing.T, fx filesFixture) // while the request waits
		decide  broker.Outcome
		want    func(error) bool
		outcome string
	}{
		{"denied", nil, broker.Denied, func(err error) bool { return errors.As(err, &denied) && denied.Reason == "no" }, "denied"},
		{"another address", edit(func(s *config.Server) { s.Port++ }), broker.Allowed, func(err error) bool { return errors.Is(err, ErrServerChanged) }, "error"},
		{"another host key", edit(func(s *config.Server) { s.HostKey = "SHA256:other" }), broker.Allowed, func(err error) bool { return errors.Is(err, ErrServerChanged) }, "error"},
		{"hidden", edit(func(s *config.Server) { s.AIVisible = false }), broker.Allowed, func(err error) bool { return err != nil && strings.Contains(err.Error(), serverNotFound("fs").Error()) }, "error"},
		{"locked", func(t *testing.T, fx filesFixture) { fx.h.Lock() }, broker.Allowed, func(err error) bool { return errors.Is(err, ErrLocked) }, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, kind := range []string{"exec", "upload", "secrets", "ports"} {
				fx, proj := aiFiles(t)
				t.Cleanup(fx.h.Close)
				before := len(requestOutcomes(t, fx.store))
				c := make(chan error, 1)
				ask := asks(t, fx, proj, "why")[kind]
				go func() { c <- ask(context.Background()) }()
				waitPending(t, fx.h.Broker(), 1)
				id := fx.h.Broker().Pending()[0].ID
				if tc.during != nil {
					tc.during(t, fx)
				}
				d := broker.Decision{Outcome: tc.decide}
				if tc.decide == broker.Denied {
					d.Reason = "no"
				} else if kind == "secrets" {
					d.Values = map[string]string{"K": "v"}
				}
				if err := fx.h.Broker().Decide(id, d); err != nil {
					t.Fatalf("%s: decide: %v", kind, err)
				}
				if err := <-c; !tc.want(err) {
					t.Errorf("%s: err = %v", kind, err)
				}
				if got := requestOutcomes(t, fx.store)[before:]; len(got) != 1 || got[0] != tc.outcome {
					t.Errorf("%s: audited %q, want one %q", kind, got, tc.outcome)
				}
				if e, _ := os.ReadDir(filepath.Join(fx.root, "home")); len(e) != 0 {
					t.Errorf("%s: wrote %v", kind, e)
				}
				fx.h.mu.Lock()
				if fx.h.running != 0 {
					t.Errorf("%s: still holds the idle lock off", kind)
				}
				fx.h.mu.Unlock()
			}
		})
	}
}

// requestOutcomes is the outcome of each audited AI request, oldest first.
func requestOutcomes(t *testing.T, store string) (out []string) {
	t.Helper()
	_, recs := readAudit(t, store)
	for _, r := range recs {
		if o, ok := r["outcome"].(string); ok && (r["kind"] != "tunnel" || r["phase"] == "request") {
			out = append(out, o)
		}
	}
	return out
}

// A secret saved while the request waited is masked in the record of the run
// it allowed, and the idle lock is free again once the run ends.
func TestApprovalAuditMasksASecretSavedMeanwhile(t *testing.T) {
	const late = "late-secret-42"
	for _, kind := range []string{"exec", "upload", "secrets", "ports"} {
		fx, proj := aiFiles(t)
		t.Cleanup(fx.h.Close)
		c := make(chan error, 1)
		ask := asks(t, fx, proj, "uses "+late)[kind]
		go func() { c <- ask(context.Background()) }()
		waitPending(t, fx.h.Broker(), 1)
		id := fx.h.Broker().Pending()[0].ID
		if err := config.Update(fx.store, fx.h.deps.MasterKey, func(f *config.File) (err error) {
			sv := &f.Servers[0]
			sv.EncSudoPassword, err = config.Encrypt(fx.h.deps.MasterKey, "fs/encSudoPassword", config.AADFor(f, *sv, "encSudoPassword"), late)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := fx.h.Reload(); err != nil {
			t.Fatal(err)
		}
		d := broker.Decision{Outcome: broker.Allowed}
		if kind == "secrets" {
			d.Values = map[string]string{"K": "v"}
		}
		if err := fx.h.Broker().Decide(id, d); err != nil {
			t.Fatal(err)
		}
		<-c
		if raw, _ := readAudit(t, fx.store); strings.Contains(raw, late) {
			t.Errorf("%s: the audit log holds the secret", kind)
		}
		fx.h.mu.Lock()
		if fx.h.running != 0 {
			t.Errorf("%s: still holds the idle lock off after the run", kind)
		}
		fx.h.mu.Unlock()
	}
}

// The broker refuses an answer that does not fit the request; approve does not
// rely on it: only Allow runs anything.
func TestApproveRunsNothingOnSendToTabUnlessAsked(t *testing.T) {
	h, _ := newHub(t, &fakeExec{})
	dc, err := h.resolveForAI("vis")
	if err != nil {
		t.Fatal(err)
	}
	for _, tab := range []bool{false, true} {
		audited := ""
		c := make(chan error, 1)
		go func() {
			_, err := h.approve(context.Background(), ask{req: broker.Request{Server: "vis", Command: "ls"}, dc: dc, tab: tab,
				audit: func(outcome, _ string, _ int64) { audited = outcome }})
			c <- err
		}()
		waitPending(t, h.Broker(), 1)
		if err := h.Broker().Decide(h.Broker().Pending()[0].ID, broker.Decision{Outcome: broker.SentToTab}); err != nil {
			t.Fatal(err)
		}
		err := <-c
		if want := map[bool]string{false: "error", true: "sent_to_tab"}[tab]; err == nil || errors.Is(err, errSentToTab) != tab || audited != want {
			t.Errorf("tab %v: err %v, audited %q", tab, err, audited)
		}
	}
}

// The human may type a stored secret into the reason for a denial.
func TestApproveMasksTheDenyReason(t *testing.T) {
	h, _ := newHub(t, &fakeExec{})
	dc, err := h.resolveForAI("vis")
	if err != nil {
		t.Fatal(err)
	}
	dc.Password = "stored-pw-77"
	audited := ""
	c := make(chan error, 1)
	go func() {
		_, err := h.approve(context.Background(), ask{req: broker.Request{Server: "vis", Command: "ls"}, dc: dc,
			audit: func(_, reason string, _ int64) { audited = reason }})
		c <- err
	}()
	waitPending(t, h.Broker(), 1)
	if err := h.Broker().Decide(h.Broker().Pending()[0].ID, broker.Decision{Outcome: broker.Denied, Reason: "not with stored-pw-77"}); err != nil {
		t.Fatal(err)
	}
	if <-c; audited == "" || strings.Contains(audited, "stored-pw-77") {
		t.Errorf("audited %q", audited)
	}
}
