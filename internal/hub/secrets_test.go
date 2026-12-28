package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/files"
	"github.com/lang315/sshgate/internal/rpc"
	"github.com/lang315/sshgate/internal/sshx/sshtest"
)

// secretsFixture is aiFiles with /home/.env on "fs" and a client on each door.
type secretsFixture struct {
	filesFixture
	mcp *rpc.Client
	env string // .env on disk
}

func secretsHub(t *testing.T) secretsFixture {
	t.Helper()
	fx, _ := aiFiles(t)
	env := filepath.Join(fx.root, "home", ".env")
	if err := os.WriteFile(env, []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return secretsFixture{fx, startDoor(t, fx.h), env}
}

func (fx secretsFixture) edit(t *testing.T, fn func(f *config.File) error) {
	t.Helper()
	if err := config.Update(fx.store, fx.h.deps.MasterKey, fn); err != nil {
		t.Fatal(err)
	}
	if err := fx.h.Reload(); err != nil {
		t.Fatal(err)
	}
}

func (fx secretsFixture) wantEnv(t *testing.T, want string) {
	t.Helper()
	if b, err := os.ReadFile(fx.env); err != nil || string(b) != want {
		t.Fatalf(".env is %q (%v), want %q", b, err, want)
	}
}

func setSuPassword(f *config.File, mk []byte) error {
	s := &f.Servers[0]
	enc, err := config.Encrypt(mk, s.Name+"/encSuPassword", config.AADFor(f, *s, "encSuPassword"), "rootpw")
	s.EncSuPassword = enc
	return err
}

type secretsReply struct {
	files.EnvResult
	err error
}

// ask sends requestSecrets and returns once it is pending.
func (fx secretsFixture) ask(t *testing.T, server, id string, keys ...string) (broker.Request, chan secretsReply) {
	t.Helper()
	n := len(fx.h.Broker().Pending())
	c := make(chan secretsReply, 1)
	go func() {
		var out files.EnvResult
		err := fx.mcp.Call(context.Background(), "requestSecrets", map[string]any{"requestId": id, "client": "agent", "server": server,
			"path": "/home/.env", "keys": keys, "description": "payment keys"}, &out)
		c <- secretsReply{out, err}
	}()
	waitPending(t, fx.h.Broker(), n+1)
	return fx.h.Broker().Pending()[n], c
}

func (fx secretsFixture) decide(params map[string]any) error {
	return fx.c.Call(context.Background(), "decide", params, nil)
}

func reply(t *testing.T, c chan secretsReply) secretsReply {
	t.Helper()
	select {
	case r := <-c:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("requestSecrets did not return")
		return secretsReply{}
	}
}

func TestSecretsWritten(t *testing.T) {
	fx := secretsHub(t)
	req, c := fx.ask(t, "fs", "r1", "PAY_B", "PAY_A")
	if req.Secrets == nil || req.Secrets.Path != "/home/.env" || !slices.Equal(req.Secrets.Keys, []string{"PAY_B", "PAY_A"}) || req.Expiry != 15*time.Minute {
		t.Fatalf("pending %+v", req)
	}
	var pend []struct {
		Secrets struct {
			Path string   `json:"path"`
			Keys []string `json:"keys"`
		} `json:"secrets"`
	}
	if err := fx.c.Call(context.Background(), "pending", nil, &pend); err != nil || len(pend) != 1 || pend[0].Secrets.Path != "/home/.env" || len(pend[0].Secrets.Keys) != 2 {
		t.Fatalf("the UI sees %+v (%v)", pend, err)
	}
	if err := fx.decide(map[string]any{"id": req.ID, "outcome": "allowed", "values": map[string]string{"PAY_A": "a1", "PAY_B": "b1"}}); err != nil {
		t.Fatal(err)
	}
	if r := reply(t, c); r.err != nil || !slices.Equal(r.Added, []string{"PAY_A", "PAY_B"}) {
		t.Fatalf("reply %+v", r)
	}
	fx.wantEnv(t, "A=1\nPAY_A=a1\nPAY_B=b1\n")
	recs := fileRecords(t, fx.store)
	if len(recs) != 1 {
		t.Fatalf("%d audit records", len(recs))
	}
	raw, _ := json.Marshal(recs[0])
	for _, want := range []string{`"action":"secrets"`, `"remote":["/home/.env"]`, `"keys":["PAY_B","PAY_A"]`, `"client":"agent"`, `"description":"payment keys"`, `"outcome":"allowed"`, `"server":"fs"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("audit lacks %s: %s", want, raw)
		}
	}
}

// A key that is there is replaced and a missing file is created; the reply
// says which, and the audit holds neither the old value nor the new one.
func TestSecretsReplacedAndCreated(t *testing.T) {
	fx := secretsHub(t)
	allow := func(values map[string]string) files.EnvResult {
		req, c := fx.ask(t, "fs", "", slices.Sorted(maps.Keys(values))...)
		if err := fx.decide(map[string]any{"id": req.ID, "outcome": "allowed", "values": values}); err != nil {
			t.Fatal(err)
		}
		r := reply(t, c)
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.EnvResult
	}
	r := allow(map[string]string{"A": "marker a", "NEW": "marker-new"})
	if r.Created || !slices.Equal(r.Replaced, []string{"A"}) || !slices.Equal(r.Added, []string{"NEW"}) {
		t.Fatalf("result %+v", r)
	}
	fx.wantEnv(t, "A='marker a'\nNEW=marker-new\n")
	if err := os.Remove(fx.env); err != nil {
		t.Fatal(err)
	}
	r = allow(map[string]string{"A": "marker-made"})
	if !r.Created || !slices.Equal(r.Added, []string{"A"}) || len(r.Replaced) != 0 {
		t.Fatalf("result %+v", r)
	}
	fx.wantEnv(t, "A=marker-made\n")
	raw, _ := json.Marshal(fileRecords(t, fx.store))
	if strings.Contains(string(raw), "marker") {
		t.Fatalf("audit holds a value: %s", raw)
	}
}

// Two servers, one key name: each request writes its own value to its own server.
func TestSecretsForTwoServers(t *testing.T) {
	fx := secretsHub(t)
	srv2, root2 := sshtest.Start(t), t.TempDir()
	srv2.ServeSFTP(root2)
	env2 := filepath.Join(root2, "home", ".env")
	os.WriteFile(env2, []byte("Z=9\n"), 0o600)
	fx.edit(t, func(f *config.File) error {
		s := f.Servers[0]
		s.Name, s.Host, s.Port, s.HostKey = "fs2", srv2.Host, srv2.Port, srv2.Fingerprint()
		f.Servers = append(f.Servers, s)
		return nil
	})
	r1, c1 := fx.ask(t, "fs", "r1", "KEY")
	r2, c2 := fx.ask(t, "fs2", "r2", "KEY")
	for id, v := range map[string]string{r2.ID: "two", r1.ID: "one"} {
		if err := fx.decide(map[string]any{"id": id, "outcome": "allowed", "values": map[string]string{"KEY": v}}); err != nil {
			t.Fatal(err)
		}
	}
	if a, b := reply(t, c1), reply(t, c2); a.err != nil || b.err != nil {
		t.Fatalf("%v / %v", a.err, b.err)
	}
	fx.wantEnv(t, "A=1\nKEY=one\n")
	if b, _ := os.ReadFile(env2); string(b) != "Z=9\nKEY=two\n" {
		t.Fatalf("second server: %q", b)
	}
}

func TestSecretsDecideParams(t *testing.T) {
	fx := secretsHub(t)
	req, c := fx.ask(t, "fs", "r1", "KEY")
	for name, p := range map[string]map[string]any{
		"no values":        {"outcome": "allowed"},
		"wrong key":        {"outcome": "allowed", "values": map[string]string{"OTHER": "marker"}},
		"extra":            {"outcome": "allowed", "values": map[string]string{"KEY": "marker", "OTHER": "marker"}},
		"bad value":        {"outcome": "allowed", "values": map[string]string{"KEY": "marker'"}},
		"value not string": {"outcome": "allowed", "values": map[string]any{"KEY": 1}},
		"sent to tab":      {"outcome": "sent_to_tab"},
	} {
		p["id"] = req.ID
		if err := fx.decide(p); err == nil || strings.Contains(err.Error(), "marker") {
			t.Errorf("%s: err = %v", name, err)
		}
		if len(fx.h.Broker().Pending()) != 1 {
			t.Fatalf("%s: the request is gone", name)
		}
	}
	if err := fx.decide(map[string]any{"id": req.ID, "outcome": "denied", "reason": "no"}); err != nil {
		t.Fatal(err)
	}
	if r := reply(t, c); r.err == nil || r.err.Error() != "Denied by user: no" {
		t.Fatalf("reply %v", r.err)
	}
	fx.wantEnv(t, "A=1\n")
	recs := fileRecords(t, fx.store)
	if len(recs) != 1 || recs[0]["outcome"] != "denied" || recs[0]["reason"] != "no" || recs[0]["keys"] == nil {
		t.Fatalf("audit %v", recs)
	}

	goExec(t, context.Background(), fx.h, ExecRequest{Server: "fs", Command: "ls"})
	waitPending(t, fx.h.Broker(), 1)
	id := fx.h.Broker().Pending()[0].ID
	for _, v := range []any{map[string]string{"KEY": "x"}, "x"} {
		if err := fx.decide(map[string]any{"id": id, "outcome": "allowed", "values": v}); err == nil {
			t.Errorf("an exec took values %v", v)
		}
	}
	if p := fx.h.Broker().Pending(); len(p) != 1 || p[0].Expiry != 0 {
		t.Fatalf("exec pending: %+v", p)
	}
}

// Refused before the broker: nothing pending, nothing audited.
func TestSecretsRefusedBeforeApproval(t *testing.T) {
	fx := secretsHub(t)
	call := func(mod func(map[string]any)) error {
		p := map[string]any{"client": "agent", "server": "fs", "path": "/home/.env", "keys": []string{"KEY"}}
		mod(p)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := fx.mcp.Call(ctx, "requestSecrets", p, nil)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil // it was accepted and waits
		}
		return err
	}
	many := make([]string, 21)
	for i := range many {
		many[i] = "K" + strings.Repeat("X", i)
	}
	for name, mod := range map[string]func(map[string]any){
		"relative path":    func(p map[string]any) { p["path"] = "home/.env" },
		"unclean path":     func(p map[string]any) { p["path"] = "/home/../etc/x" },
		"long path":        func(p map[string]any) { p["path"] = "/" + strings.Repeat("a", 4096) },
		"control in path":  func(p map[string]any) { p["path"] = "/home/a\x1bb" },
		"bidi in path":     func(p map[string]any) { p["path"] = "/home/a\u202eb" },
		"newline at end":   func(p map[string]any) { p["path"] = "/home/.env\n" },
		"tab at end":       func(p map[string]any) { p["path"] = "/home/.env\t" },
		"space at end":     func(p map[string]any) { p["path"] = "/home/.env " },
		"no path":          func(p map[string]any) { delete(p, "path") },
		"no keys":          func(p map[string]any) { p["keys"] = []string{} },
		"21 keys":          func(p map[string]any) { p["keys"] = many },
		"same key twice":   func(p map[string]any) { p["keys"] = []string{"KEY", "KEY"} },
		"key with =":       func(p map[string]any) { p["keys"] = []string{"A=B"} },
		"key with newline": func(p map[string]any) { p["keys"] = []string{"A\n"} },
		"digit first":      func(p map[string]any) { p["keys"] = []string{"1A"} },
		"empty key":        func(p map[string]any) { p["keys"] = []string{""} },
		"long key":         func(p map[string]any) { p["keys"] = []string{strings.Repeat("K", 129)} },
		"long description": func(p map[string]any) { p["description"] = strings.Repeat("d", 501) },
		"unknown param":    func(p map[string]any) { p["values"] = map[string]string{"KEY": "v"} },
		"hidden server":    func(p map[string]any) { p["server"] = "new" },
	} {
		if err := call(mod); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	same := func(map[string]any) {}

	fx.edit(t, func(f *config.File) error { return setSuPassword(f, fx.h.deps.MasterKey) })
	if err := call(same); err == nil || err.Error() != ErrSecretsSu.Error() {
		t.Errorf("su host: %v", err)
	}
	fx.edit(t, func(f *config.File) error { f.Servers[0].EncSuPassword = ""; return nil })

	if err := fx.h.SetAutoAllow("fs", "15m"); err != nil {
		t.Fatal(err)
	}
	fx.h.LockKeepAuto()
	if err := call(same); err == nil || err.Error() != ErrLocked.Error() {
		t.Errorf("soft lock with a grant: %v", err)
	}
	fx.h.Lock()
	if err := call(same); err == nil || err.Error() != ErrLocked.Error() {
		t.Errorf("hard lock: %v", err)
	}
	if n := len(fx.h.Broker().Pending()); n != 0 {
		t.Errorf("%d pending", n)
	}
	if recs := fileRecords(t, fx.store); len(recs) != 0 {
		t.Errorf("audited: %v", recs)
	}
	fx.wantEnv(t, "A=1\n")
}

func TestSecretsNeverRunUnderAGrant(t *testing.T) {
	fx := secretsHub(t)
	if err := fx.h.SetAutoAllow("fs", "forever"); err != nil {
		t.Fatal(err)
	}
	req, c := fx.ask(t, "fs", "r1", "KEY") // it waits: no grant answered it
	fx.wantEnv(t, "A=1\n")
	fx.decide(map[string]any{"id": req.ID, "outcome": "denied"})
	if r := reply(t, c); r.err == nil {
		t.Fatal("denied, yet it succeeded")
	}
}

func TestSecretsRefusedWhenTheServerChanges(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *config.File, mk []byte) error
		want   error
	}{
		"target":      {func(f *config.File, _ []byte) error { f.Servers[0].User = "other"; return nil }, ErrServerChanged},
		"host key":    {func(f *config.File, _ []byte) error { f.Servers[0].HostKey = "SHA256:other"; return nil }, ErrServerChanged},
		"su password": {setSuPassword, ErrSecretsSu},
	} {
		t.Run(name, func(t *testing.T) {
			fx := secretsHub(t)
			req, c := fx.ask(t, "fs", "r1", "KEY")
			fx.edit(t, func(f *config.File) error { return tc.change(f, fx.h.deps.MasterKey) })
			if err := fx.decide(map[string]any{"id": req.ID, "outcome": "allowed", "values": map[string]string{"KEY": "v"}}); err != nil {
				t.Fatal(err)
			}
			if r := reply(t, c); r.err == nil || r.err.Error() != tc.want.Error() {
				t.Fatalf("reply %v", r.err)
			}
			fx.wantEnv(t, "A=1\n")
			if recs := fileRecords(t, fx.store); len(recs) != 1 || recs[0]["outcome"] != "error" {
				t.Fatalf("audit %v", recs)
			}
		})
	}
}

func TestSecretsCancelWithdraws(t *testing.T) {
	fx := secretsHub(t)
	req, c := fx.ask(t, "fs", "r1", "KEY")
	if err := fx.mcp.Call(context.Background(), "cancel", map[string]string{"requestId": "r1"}, nil); err != nil {
		t.Fatal(err)
	}
	if r := reply(t, c); r.err == nil {
		t.Fatal("cancelled, yet it succeeded")
	}
	if err := fx.decide(map[string]any{"id": req.ID, "outcome": "allowed", "values": map[string]string{"KEY": "v"}}); err == nil {
		t.Fatal("a withdrawn request was decided")
	}
	fx.wantEnv(t, "A=1\n")
	if recs := fileRecords(t, fx.store); len(recs) != 0 {
		t.Fatalf("audited: %v", recs)
	}
}

func TestSecretsExpiredAudited(t *testing.T) {
	old := secretsExpiry
	secretsExpiry = 50 * time.Millisecond
	t.Cleanup(func() { secretsExpiry = old })
	fx := secretsHub(t)
	err := fx.mcp.Call(context.Background(), "requestSecrets", map[string]any{"server": "fs", "path": "/home/.env", "keys": []string{"KEY"}}, nil)
	if err == nil || err.Error() != "Approval timed out after 15 minutes; you may retry" {
		t.Fatalf("err = %v", err)
	}
	if recs := fileRecords(t, fx.store); len(recs) != 1 || recs[0]["outcome"] != "expired" {
		t.Fatalf("audit %v", recs)
	}
}

// A refusal by the file reaches the AI in its own words; a stalled server
// ends in a timeout, not a hang.
func TestSecretsFailuresTheAISees(t *testing.T) {
	fx := secretsHub(t)
	allow := func(key string) secretsReply {
		req, c := fx.ask(t, "fs", "", key)
		if err := fx.decide(map[string]any{"id": req.ID, "outcome": "allowed", "values": map[string]string{key: "v"}}); err != nil {
			t.Fatal(err)
		}
		return reply(t, c)
	}
	if err := os.WriteFile(fx.env, []byte("A='open\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const refused = "A opens a quote that does not close on its line"
	if r := allow("A"); r.err == nil || r.err.Error() != refused {
		t.Fatalf("reply %v", r.err)
	}
	old := secretsWriteTimeout
	secretsWriteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { secretsWriteTimeout = old })
	fx.srv.GateSFTP(make(chan struct{})) // no read is ever answered
	if r := allow("KEY"); r.err == nil || !strings.Contains(r.err.Error(), "timed out") {
		t.Fatalf("reply %v", r.err)
	}
	fx.wantEnv(t, "A='open\n")
	recs := fileRecords(t, fx.store)
	if len(recs) != 2 || recs[0]["outcome"] != "error" || recs[0]["reason"] != refused || recs[1]["outcome"] != "error" {
		t.Fatalf("audit %v", recs)
	}
}

func TestCLIApproverCanOnlyDenySecrets(t *testing.T) {
	h, _ := newHubExpiry(t, &fakeExec{}, time.Minute)
	pw, out := startCLI(t, h)
	c := make(chan error, 1)
	go func() {
		_, err := h.RequestSecrets(context.Background(), SecretsRequest{Client: "agent", Server: "vis", Path: "/srv/.env", Keys: []string{"PAY_A", "PAY_B"}})
		c <- err
	}()
	waitOut(t, out, "file   : /srv/.env\nkeys   : PAY_A, PAY_B\n")
	for _, cmd := range []string{"a\n", "s\n"} {
		before := strings.Count(out.String(), cliSecretsMsg)
		io.WriteString(pw, cmd)
		waitFor(t, "the desktop app message", func() bool { return strings.Count(out.String(), cliSecretsMsg) > before })
		if len(h.Broker().Pending()) != 1 {
			t.Fatalf("%q decided the request", cmd)
		}
	}
	io.WriteString(pw, "d\n")
	if err := <-c; err == nil || err.Error() != "Denied by user" {
		t.Fatalf("err = %v", err)
	}
}
