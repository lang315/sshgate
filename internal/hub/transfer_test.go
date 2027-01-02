package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/files"
)

// aiFiles: filesHub with "fs" visible to AI, and a project folder.
func aiFiles(t *testing.T) (filesFixture, string) {
	t.Helper()
	fx := filesHub(t)
	if err := config.Update(fx.store, fx.h.deps.MasterKey, func(f *config.File) error {
		f.Servers[0].AIVisible = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.h.Reload(); err != nil {
		t.Fatal(err)
	}
	return fx, t.TempDir()
}

// decideTransfer runs h.Transfer, decides its pending request with d, and
// returns what Transfer returned.
func decideTransfer(t *testing.T, h *Hub, r TransferRequest, d broker.Decision) (TransferResponse, error) {
	t.Helper()
	type res struct {
		r   TransferResponse
		err error
	}
	c := make(chan res, 1)
	go func() { r, err := h.Transfer(context.Background(), r); c <- res{r, err} }()
	waitPending(t, h.Broker(), 1)
	h.Broker().Decide(h.Broker().Pending()[0].ID, d)
	got := <-c
	return got.r, got.err
}

func TestTransferUploadApproved(t *testing.T) {
	fx, proj := aiFiles(t)
	os.MkdirAll(filepath.Join(proj, "build"), 0o755)
	os.WriteFile(filepath.Join(proj, "build", "app.bin"), []byte{0, 1, 2, 0xff}, 0o755)
	type res struct {
		r   TransferResponse
		err error
	}
	c := make(chan res, 1)
	go func() {
		r, err := fx.h.Transfer(context.Background(), TransferRequest{Client: "c", Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"build"}, Remote: []string{"/home"}})
		c <- res{r, err}
	}()
	waitPending(t, fx.h.Broker(), 1)
	p := fx.h.Broker().Pending()[0]
	if p.Transfer == nil || p.Transfer.Op != "upload" || p.Transfer.Root != proj || p.Transfer.Remote[0] != "/home" {
		t.Fatalf("pending %+v", p)
	}
	fx.h.Broker().Decide(p.ID, broker.Decision{Outcome: broker.Allowed})
	got := <-c
	resp, err := got.r, got.err
	if err != nil || resp.Files != 1 || resp.Bytes != 4 {
		t.Fatalf("resp %+v err %v", resp, err)
	}
	if b, _ := os.ReadFile(filepath.Join(fx.root, "home", "build", "app.bin")); !bytes.Equal(b, []byte{0, 1, 2, 0xff}) {
		t.Fatalf("remote file %v", b)
	}
	rec := fileRecords(t, fx.store)
	last := rec[len(rec)-1]
	if last["client"] != "c" || last["outcome"] != "allowed" || last["action"] != "upload" || last["approval"] != nil {
		t.Fatalf("audit %v", last)
	}
}

func TestTransferDownloadRefusesSecrets(t *testing.T) {
	fx, proj := aiFiles(t)
	os.MkdirAll(filepath.Join(fx.root, "home", "app"), 0o755)
	os.WriteFile(filepath.Join(fx.root, "home", "app", ".env"), []byte("password=hunter2x\n"), 0o600)
	os.WriteFile(filepath.Join(fx.root, "home", "app", "main.go"), []byte("package main\n"), 0o644)
	os.Mkdir(filepath.Join(proj, "out"), 0o755)
	resp, err := decideTransfer(t, fx.h, TransferRequest{Client: "c", Server: "fs", Op: files.OpDownload, Root: proj, Local: []string{"out"}, Remote: []string{"/home/app"}}, broker.Decision{Outcome: broker.Allowed})
	if err != nil || resp.Files != 1 || resp.RefusedCount != 1 || resp.Refused[0].Path != "app/.env" || resp.Refused[0].Kinds["password"] != 1 {
		t.Fatalf("resp %+v err %v", resp, err)
	}
	if _, err := os.Stat(filepath.Join(proj, "out", "app", ".env")); !os.IsNotExist(err) {
		t.Fatal(".env written locally")
	}
	rec := fileRecords(t, fx.store)
	if last := rec[len(rec)-1]; last["refused"] != json.Number("1") && last["refused"] != float64(1) {
		t.Fatalf("audit %v", last)
	}
}

func TestTransferDeniedAndExpiredAudited(t *testing.T) {
	fx, proj := aiFiles(t)
	os.WriteFile(filepath.Join(proj, "f"), []byte("x"), 0o644)
	req := TransferRequest{Client: "c", Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"f"}, Remote: []string{"/home"}}
	if _, err := decideTransfer(t, fx.h, req, broker.Decision{Outcome: broker.Denied, Reason: "no"}); err == nil {
		t.Fatal("denied transfer succeeded")
	}
	rec := fileRecords(t, fx.store)
	if last := rec[len(rec)-1]; last["outcome"] != "denied" || last["reason"] != "no" {
		t.Fatalf("audit %v", last)
	}
	if _, err := os.Stat(filepath.Join(fx.root, "home", "f")); !os.IsNotExist(err) {
		t.Fatal("denied upload ran")
	}
	// Send to tab is refused by the broker and the request stays pending.
	// (The hub's own SentToTab branch is unreachable through the broker; it
	// is there to fail closed if that refusal ever regresses.)
	c := make(chan error, 1)
	go func() { _, err := fx.h.Transfer(context.Background(), req); c <- err }()
	waitPending(t, fx.h.Broker(), 1)
	id := fx.h.Broker().Pending()[0].ID
	if err := fx.h.Broker().Decide(id, broker.Decision{Outcome: broker.SentToTab}); !errors.Is(err, broker.ErrSendToTabTransfer) {
		t.Fatalf("sent_to_tab: %v", err)
	}
	fx.h.Broker().Decide(id, broker.Decision{Outcome: broker.Denied})
	if err := <-c; err == nil {
		t.Fatal("transfer succeeded")
	}
	if _, err := os.Stat(filepath.Join(fx.root, "home", "f")); !os.IsNotExist(err) {
		t.Fatal("upload ran")
	}
}

// Refused before the broker: nothing pending, nothing audited.
func TestTransferRefusals(t *testing.T) {
	fx, proj := aiFiles(t)
	home, _ := os.UserHomeDir()
	up := func(mod func(*TransferRequest)) error {
		r := TransferRequest{Client: "c", Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"f"}, Remote: []string{"/home"}}
		mod(&r)
		// An accepted request would wait for a decision; the deadline turns
		// that into a failure instead of a five-minute hang.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := fx.h.Transfer(ctx, r)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil
		}
		return err
	}
	cases := map[string]func(*TransferRequest){
		"root /":           func(r *TransferRequest) { r.Root = "/" },
		"root home":        func(r *TransferRequest) { r.Root = home },
		"root home/":       func(r *TransferRequest) { r.Root = home + string(filepath.Separator) },
		"root home parent": func(r *TransferRequest) { r.Root = filepath.Dir(home) },
		"upload .":         func(r *TransferRequest) { r.Local = []string{"."} },
		"upload a/..":      func(r *TransferRequest) { r.Local = []string{"a/.."} },
		"long local":       func(r *TransferRequest) { r.Local = []string{strings.Repeat("a", 4097)} },
		"long remote":      func(r *TransferRequest) { r.Remote = []string{"/" + strings.Repeat("a", 4096)} },
		"root relative":    func(r *TransferRequest) { r.Root = "proj" },
		"root control":     func(r *TransferRequest) { r.Root = proj + "\x1b[31m" },
		"local ..":         func(r *TransferRequest) { r.Local = []string{"../x"} },
		"local abs":        func(r *TransferRequest) { r.Local = []string{"/etc/passwd"} },
		"remote rel":       func(r *TransferRequest) { r.Remote = []string{"home"} },
		"two dests":        func(r *TransferRequest) { r.Remote = []string{"/a", "/b"} },
		"no sources":       func(r *TransferRequest) { r.Local = nil },
		"control char":     func(r *TransferRequest) { r.Local = []string{"a\x1bb"} },
		"download ..": func(r *TransferRequest) {
			r.Op, r.Local, r.Remote = files.OpDownload, []string{".."}, []string{"/home/f"}
		},
	}
	// The home folder through a symlink is still the home folder.
	if link := filepath.Join(t.TempDir(), "h"); os.Symlink(home, link) == nil {
		cases["root home via link"] = func(r *TransferRequest) { r.Root = link }
	}
	for name, mod := range cases {
		if err := up(mod); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if n := len(fx.h.Broker().Pending()); n != 0 {
		t.Fatalf("%d pending", n)
	}
	if n := len(fileRecords(t, fx.store)); n != 0 {
		t.Fatalf("%d audit records", n)
	}
	// Still allowed: a project inside home, and a download into the project itself.
	if home != "" {
		ok := TransferRequest{Op: files.OpUpload, Root: filepath.Join(home, "proj"), Local: []string{"f"}, Remote: []string{"/home"}}
		if err := validateTransfer(ok); err != nil {
			t.Errorf("project inside home: %v", err)
		}
	}
	ok := TransferRequest{Op: files.OpDownload, Root: proj, Local: []string{"."}, Remote: []string{"/home/f"}}
	if err := validateTransfer(ok); err != nil {
		t.Errorf("download into .: %v", err)
	}
}

// The whitespace would be easy to miss on the card, and the path used is the
// untrimmed one (issue #94).
func TestTransferRefusesSurroundingWhitespace(t *testing.T) {
	fx, proj := aiFiles(t)
	reqs := map[files.Op]TransferRequest{
		files.OpUpload:   {Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"a b", "f"}, Remote: []string{"/home/a b"}},
		files.OpDownload: {Server: "fs", Op: files.OpDownload, Root: proj, Local: []string{"a b"}, Remote: []string{"/home/a b", "/home/f"}},
	}
	for op, r := range reqs {
		if err := validateTransfer(r); err != nil {
			t.Errorf("%s with a space inside a path: %v", op, err)
		}
		last := func(ps []string, pre, post string) []string {
			ps = slices.Clone(ps)
			ps[len(ps)-1] = pre + ps[len(ps)-1] + post
			return ps
		}
		bad := map[string]TransferRequest{}
		for _, ws := range []string{"\n", "\r", "\t", " "} {
			b := r
			b.Root += ws
			bad[fmt.Sprintf("root ending in %q", ws)] = b
			b = r
			b.Local = last(r.Local, "", ws)
			bad[fmt.Sprintf("local ending in %q", ws)] = b
			b.Local = last(r.Local, ws, "")
			bad[fmt.Sprintf("local starting with %q", ws)] = b
			b = r
			b.Remote = last(r.Remote, "", ws)
			bad[fmt.Sprintf("remote ending in %q", ws)] = b
		}
		for name, b := range bad {
			// An accepted request waits for a decision until the deadline.
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			_, err := fx.h.Transfer(ctx, b)
			cancel()
			if err == nil || err.Error() != "a path starts or ends with whitespace" {
				t.Errorf("%s, %s: err = %v", op, name, err)
			}
		}
	}
	if n := len(fx.h.Broker().Pending()); n != 0 {
		t.Errorf("%d pending", n)
	}
	if n := len(fileRecords(t, fx.store)); n != 0 {
		t.Errorf("%d audit records", n)
	}
}

func TestTransferRefusesSuHost(t *testing.T) {
	fx, proj := aiFiles(t)
	if err := config.Update(fx.store, fx.h.deps.MasterKey, func(f *config.File) error {
		s := &f.Servers[0]
		enc, err := config.Encrypt(fx.h.deps.MasterKey, s.Name+"/encSuPassword", config.AADFor(f, *s, "encSuPassword"), "rootpw")
		s.EncSuPassword = enc
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.h.Reload(); err != nil {
		t.Fatal(err)
	}
	_, err := fx.h.Transfer(context.Background(), TransferRequest{Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"f"}, Remote: []string{"/home"}})
	if !errors.Is(err, ErrTransferSu) {
		t.Fatalf("err = %v", err)
	}
}

func TestTransferServerChangedDuringWait(t *testing.T) {
	fx, proj := aiFiles(t)
	os.WriteFile(filepath.Join(proj, "f"), []byte("x"), 0o644)
	c := make(chan error, 1)
	go func() {
		_, err := fx.h.Transfer(context.Background(), TransferRequest{Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"f"}, Remote: []string{"/home"}})
		c <- err
	}()
	waitPending(t, fx.h.Broker(), 1)
	id := fx.h.Broker().Pending()[0].ID
	// change the port behind the broker's back, as a hand edit would; the
	// pin stays, so the target compare is what refuses it
	if err := config.Update(fx.store, fx.h.deps.MasterKey, func(f *config.File) error {
		f.Servers[0].Port++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.h.Reload(); err != nil {
		t.Fatal(err)
	}
	fx.h.Broker().Decide(id, broker.Decision{Outcome: broker.Allowed})
	if err := <-c; !errors.Is(err, ErrServerChanged) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(fx.root, "home", "f")); !os.IsNotExist(err) {
		t.Fatal("upload ran")
	}
	rec := fileRecords(t, fx.store)
	if last := rec[len(rec)-1]; last["outcome"] != "error" {
		t.Fatalf("audit %v", last)
	}
}

// No vault: refused like Exec, with one capped audit record.
func TestTransferNoVaultAudited(t *testing.T) {
	h, store := newHubAt(t, nil, nil)
	huge := strings.Repeat("x", 1<<20)
	_, err := h.Transfer(context.Background(), TransferRequest{Client: huge, Server: huge, Description: huge, Op: files.OpUpload,
		Root: "/p", Local: []string{huge, huge}, Remote: []string{huge}})
	if !errors.Is(err, ErrNoVault) {
		t.Fatalf("err = %v", err)
	}
	if n := len(h.Broker().Pending()); n != 0 {
		t.Fatalf("%d pending", n)
	}
	raw, _ := readAudit(t, store)
	rec := fileRecords(t, store)
	if len(rec) != 1 || rec[0]["outcome"] != "error" || rec[0]["reason"] != ErrNoVault.Error() || len(raw) > 32<<10 {
		t.Fatalf("audit is %d bytes: %v", len(raw), len(rec))
	}
}

func TestTransferUnderGrantRunsAuto(t *testing.T) {
	fx, proj := aiFiles(t)
	os.WriteFile(filepath.Join(proj, "f"), []byte("x"), 0o644)
	if err := fx.h.SetAutoAllow("fs", "15m"); err != nil {
		t.Fatal(err)
	}
	ran := make(chan map[string]any, 1)
	release := fx.h.setAutoSink(func(m string, p any) {
		if m == "autoAllow.ran" {
			ran <- p.(map[string]any)
		}
	})
	defer release()
	resp, err := fx.h.Transfer(context.Background(), TransferRequest{Client: "c", Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"f"}, Remote: []string{"/home"}})
	if err != nil || resp.Files != 1 || len(fx.h.Broker().Pending()) != 0 {
		t.Fatalf("resp %+v err %v", resp, err)
	}
	rec := fileRecords(t, fx.store)
	if last := rec[len(rec)-1]; last["approval"] != "auto" || last["outcome"] != "allowed" {
		t.Fatalf("audit %v", last)
	}
	select {
	case p := <-ran:
		if p["op"] != "upload" || p["command"] != "upload 1 path(s) to /home" {
			t.Fatalf("ran %v", p)
		}
	case <-time.After(testWait):
		t.Fatal("no autoAllow.ran")
	}
}

func TestTransferUnderSoftLock(t *testing.T) {
	fx, proj := aiFiles(t)
	os.WriteFile(filepath.Join(proj, "f"), []byte("x"), 0o644)
	if err := fx.h.SetAutoAllow("fs", "15m"); err != nil {
		t.Fatal(err)
	}
	fx.h.LockKeepAuto()
	if !fx.h.Locked() || grantOf(fx.h, "fs") == nil {
		t.Fatalf("not soft-locked with a live grant: locked %v", fx.h.Locked())
	}
	resp, err := fx.h.Transfer(context.Background(), TransferRequest{Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"f"}, Remote: []string{"/home"}})
	if err != nil || resp.Files != 1 {
		t.Fatalf("soft lock: %+v %v", resp, err)
	}
	if _, err := os.Stat(filepath.Join(fx.root, "home", "f")); err != nil {
		t.Fatalf("remote file: %v", err)
	}
	rec := fileRecords(t, fx.store)
	if last := rec[len(rec)-1]; last["approval"] != "auto" || last["outcome"] != "allowed" {
		t.Fatalf("audit %v", last)
	}
	fx.h.Lock() // hard: no grant
	if _, err := fx.h.Transfer(context.Background(), TransferRequest{Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"f"}, Remote: []string{"/home"}}); !errors.Is(err, ErrLocked) {
		t.Fatalf("hard lock: %v", err)
	}
}

func TestTransferEndedByServerSave(t *testing.T) {
	fx, proj := aiFiles(t)
	os.WriteFile(filepath.Join(proj, "big"), bytes.Repeat([]byte("x"), 8<<20), 0o644)
	if err := fx.h.SetAutoAllow("fs", "15m"); err != nil {
		t.Fatal(err)
	}
	c := make(chan error, 1)
	go func() {
		_, err := fx.h.Transfer(context.Background(), TransferRequest{Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"big"}, Remote: []string{"/home"}})
		c <- err
	}()
	waitInflight(t, fx.h, "fs", 1)
	// Gate only once the transfer is in the job set, so endServer finds it;
	// TestTransferEndedDuringSFTPSetup covers an end before the run.
	if !waitFor(t, "the transfer in the job set", func() bool {
		fx.h.files.mu.Lock()
		defer fx.h.files.mu.Unlock()
		for j := range fx.h.files.all {
			if _, ok := j.(*aiTransfer); ok {
				return true
			}
		}
		return false
	}) {
		return
	}
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate) // each SFTP request now waits for a gate send
	t.Cleanup(func() { close(gate) })
	fx.h.files.endServer("fs", "server changed") // what servers.save does
	select {
	case err := <-c:
		if !errors.Is(err, ErrServerChanged) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(cancelGrace + 5*time.Second):
		t.Fatal("transfer not stopped")
	}
}

func TestTransferDownloadIntoProjectRoot(t *testing.T) {
	fx, proj := aiFiles(t)
	os.WriteFile(filepath.Join(fx.root, "home", "notes.txt"), []byte("hi\n"), 0o644)
	resp, err := decideTransfer(t, fx.h, TransferRequest{Client: "c", Server: "fs", Op: files.OpDownload, Root: proj, Local: []string{"."}, Remote: []string{"/home/notes.txt"}}, broker.Decision{Outcome: broker.Allowed})
	if err != nil || resp.Files != 1 {
		t.Fatalf("resp %+v err %v", resp, err)
	}
	if b, err := os.ReadFile(filepath.Join(proj, "notes.txt")); err != nil || string(b) != "hi\n" {
		t.Fatalf("local file %q %v", b, err)
	}
}

// An AI download never creates an executable file (spec 2026-11-02, boundary).
func TestTransferDownloadDropsExecBits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no execute bits")
	}
	fx, proj := aiFiles(t)
	p := filepath.Join(fx.root, "home", "hook")
	os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755)
	os.Chmod(p, 0o755)
	if _, err := decideTransfer(t, fx.h, TransferRequest{Server: "fs", Op: files.OpDownload, Root: proj, Local: []string{"."}, Remote: []string{"/home/hook"}}, broker.Decision{Outcome: broker.Allowed}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(proj, "hook"))
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v err %v", fi.Mode(), err)
	}
}

// A server change while the SFTP channel is still being set up ends the
// transfer with "server changed", as for a UI job (filejobs.go).
func TestTransferEndedDuringSFTPSetup(t *testing.T) {
	fx, proj := aiFiles(t)
	os.WriteFile(filepath.Join(proj, "f"), []byte("x"), 0o644)
	if err := fx.h.SetAutoAllow("fs", "15m"); err != nil {
		t.Fatal(err)
	}
	fx.srv.StallSFTP() // the subsystem handshake never answers
	c := make(chan error, 1)
	go func() {
		_, err := fx.h.Transfer(context.Background(), TransferRequest{Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"f"}, Remote: []string{"/home"}})
		c <- err
	}()
	if !waitFor(t, "the transfer in the job set", func() bool {
		fx.h.files.mu.Lock()
		defer fx.h.files.mu.Unlock()
		for j := range fx.h.files.all {
			if _, ok := j.(*aiTransfer); ok {
				return true
			}
		}
		return false
	}) {
		return
	}
	fx.h.files.endServer("fs", "server changed") // what servers.save does
	fx.h.Registry().Close("fs")
	select {
	case err := <-c:
		if !errors.Is(err, ErrServerChanged) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("transfer not stopped")
	}
	fx.h.files.mu.Lock()
	n := len(fx.h.files.all)
	fx.h.files.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d jobs left in the set", n)
	}
	rec := fileRecords(t, fx.store)
	if last := rec[len(rec)-1]; last["outcome"] != "error" || last["reason"] != "server changed" {
		t.Fatalf("audit %v", last)
	}
}

// TestTransferDownloadManyFilesRefusesSecrets: with many files in flight,
// the secret-bearing ones are refused with their kinds (more than the cap, in
// the same order on every run), the rest are committed and none is executable.
func TestTransferDownloadManyFilesRefusesSecrets(t *testing.T) {
	fx, proj := aiFiles(t)
	nSecret := 0
	for d := 0; d < 6; d++ {
		dir := filepath.Join(fx.root, "home", "app", fmt.Sprintf("d%d", d), "in")
		os.MkdirAll(dir, 0o755)
		for f := 0; f < 20; f++ {
			body, name := []byte(fmt.Sprintf("package f%d\n", f)), fmt.Sprintf("f%02d.go", f)
			if f%3 == 0 {
				body, name = []byte("password=hunter2x\n"), fmt.Sprintf("f%02d.env", f)
				nSecret++
			}
			os.WriteFile(filepath.Join(dir, name), body, 0o755)
		}
	}
	var refused [2][]files.Refusal
	for i := range refused {
		os.Mkdir(filepath.Join(proj, fmt.Sprintf("out%d", i)), 0o755)
		resp, err := decideTransfer(t, fx.h, TransferRequest{Client: "c", Server: "fs", Op: files.OpDownload, Root: proj, Local: []string{fmt.Sprintf("out%d", i)}, Remote: []string{"/home/app"}}, broker.Decision{Outcome: broker.Allowed})
		if err != nil || resp.Files != 120-nSecret || resp.RefusedCount != nSecret || len(resp.Refused) != files.MaxErrors {
			t.Fatalf("resp files=%d refused=%d/%d err %v", resp.Files, resp.RefusedCount, len(resp.Refused), err)
		}
		for _, r := range resp.Refused {
			if r.Kinds["password"] != 1 {
				t.Fatalf("refusal %+v", r)
			}
		}
		refused[i] = resp.Refused
		filepath.WalkDir(filepath.Join(proj, fmt.Sprintf("out%d", i)), func(p string, de fs.DirEntry, _ error) error {
			if !de.IsDir() {
				fi, _ := de.Info()
				if fi.Mode()&0o111 != 0 || strings.HasSuffix(p, ".env") {
					t.Errorf("%s: mode %v", p, fi.Mode())
				}
			}
			return nil
		})
		noPartFiles(t, proj)
	}
	if fmt.Sprint(refused[0]) != fmt.Sprint(refused[1]) {
		t.Fatalf("refusal lists differ:\n%v\n%v", refused[0], refused[1])
	}
}
