package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/files"
)

func plan(t *testing.T, fx filesFixture, params map[string]any) map[string]any {
	t.Helper()
	if err := fx.c.Call(context.Background(), "files.plan", params, nil); err != nil {
		t.Fatal(err)
	}
	return waitNote(t, fx.notes, "files.planned", params["id"].(string))
}

func run(t *testing.T, fx filesFixture, id, conflict string) map[string]any {
	t.Helper()
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": id, "conflict": conflict}, nil); err != nil {
		t.Fatal(err)
	}
	return waitNote(t, fx.notes, "files.done", id)
}

func noPartFiles(t *testing.T, dir string) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(p, ".sshgate-part") {
			t.Errorf("part file left: %s", p)
		}
		return nil
	})
}

func TestJobUploadDownloadDelete(t *testing.T) {
	fx := filesHub(t)
	src := filepath.Join(t.TempDir(), "proj")
	os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	os.WriteFile(filepath.Join(src, "a"), []byte("aaa"), 0o644)
	os.WriteFile(filepath.Join(src, "sub", "b"), []byte("b"), 0o644)

	p := plan(t, fx, map[string]any{"id": "j1", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	if p["files"] != float64(2) || p["dirs"] != float64(2) || p["bytes"] != float64(4) || p["conflicts"].(map[string]any)["count"] != float64(0) {
		t.Fatalf("planned %v", p)
	}
	d := run(t, fx, "j1", "skip")
	if d["copied"] != float64(2) || d["op"] != "upload" || d["cancelled"] != false {
		t.Fatalf("done %v", d)
	}
	if b, _ := os.ReadFile(filepath.Join(fx.root, "home", "proj", "sub", "b")); string(b) != "b" {
		t.Fatal("upload content")
	}

	// Again: a conflict, skipped.
	p = plan(t, fx, map[string]any{"id": "j2", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	if p["conflicts"].(map[string]any)["count"] != float64(2) {
		t.Fatalf("planned %v", p)
	}
	if d := run(t, fx, "j2", "skip"); d["skipped"] != float64(2) {
		t.Fatalf("done %v", d)
	}

	dest := t.TempDir()
	plan(t, fx, map[string]any{"id": "j3", "server": "fs", "op": "download", "sources": []string{"/home/proj"}, "dest": dest})
	if d := run(t, fx, "j3", "skip"); d["copied"] != float64(2) {
		t.Fatalf("done %v", d)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "proj", "a")); string(b) != "aaa" {
		t.Fatal("download content")
	}

	p = plan(t, fx, map[string]any{"id": "j4", "server": "fs", "op": "delete", "sources": []string{"/home/proj"}})
	if p["files"] != float64(2) || p["dirs"] != float64(2) {
		t.Fatalf("planned %v", p)
	}
	if d := run(t, fx, "j4", "skip"); d["deleted"] != float64(4) {
		t.Fatalf("done %v", d)
	}
	if _, err := os.Stat(filepath.Join(fx.root, "home", "proj")); err == nil {
		t.Fatal("not deleted")
	}

	var ups []map[string]any
	for _, r := range fileRecords(t, fx.store) {
		if r["action"] == "upload" {
			ups = append(ups, r)
		}
	}
	if len(ups) != 4 || ups[0]["phase"] != "start" || ups[1]["phase"] != "end" ||
		ups[0]["local"].([]any)[0] != src || ups[0]["remote"].([]any)[0] != "/home" || ups[1]["files"] != float64(2) {
		t.Fatalf("upload audit %v", ups)
	}
}

func TestJobCancelWhileRunningAndWhileLocked(t *testing.T) {
	fx := filesHub(t)
	os.WriteFile(filepath.Join(fx.root, "home", "big"), []byte(strings.Repeat("z", 1<<20)), 0o644)
	dest := t.TempDir()
	plan(t, fx, map[string]any{"id": "c1", "server": "fs", "op": "download", "sources": []string{"/home/big"}, "dest": dest})
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "c1", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	gate <- struct{}{}
	fx.h.Lock() // a running transfer survives a lock, and can still be cancelled
	sendNote(t, fx.w, "files.cancel", map[string]any{"id": "c1"})
	close(gate)
	d := waitNote(t, fx.notes, "files.done", "c1")
	if d["cancelled"] != true {
		t.Fatalf("done %v", d)
	}
	noPartFiles(t, dest)
}

// TestJobCancelStopsAStalledServer: a server that stops answering mid-read
// (the gate is never opened while the job runs) must not keep the job
// running: cancelGrace's force-close ends it with files.done.
func TestJobCancelStopsAStalledServer(t *testing.T) {
	fx := filesHub(t) // cancelGrace left alone: an earlier test's door may still read it
	os.WriteFile(filepath.Join(fx.root, "home", "big"), []byte(strings.Repeat("z", 1<<20)), 0o644)
	dest := t.TempDir()
	plan(t, fx, map[string]any{"id": "st1", "server": "fs", "op": "download", "sources": []string{"/home/big"}, "dest": dest})
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	t.Cleanup(func() { close(gate) })
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "st1", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	gate <- struct{}{} // the read after this one stalls for good
	sendNote(t, fx.w, "files.cancel", map[string]any{"id": "st1"})
	start := time.Now()
	d := waitNote(t, fx.notes, "files.done", "st1")
	if d["cancelled"] != true {
		t.Fatalf("done %v", d)
	}
	if el := time.Since(start); el > cancelGrace+2*time.Second {
		t.Fatalf("files.done after %v on a stalled server", el)
	}
	noPartFiles(t, dest)
}

func TestJobRunNeedsUnlockAndAPlan(t *testing.T) {
	fx := filesHub(t)
	ctx := context.Background()
	if err := fx.c.Call(ctx, "files.run", map[string]any{"id": "nope", "conflict": "skip"}, nil); err == nil {
		t.Fatal("ran an unknown job")
	}
	os.WriteFile(filepath.Join(fx.root, "home", "f"), []byte("f"), 0o644)
	plan(t, fx, map[string]any{"id": "r1", "server": "fs", "op": "download", "sources": []string{"/home/f"}, "dest": t.TempDir()})
	if err := fx.c.Call(ctx, "files.plan", map[string]any{"id": "r1", "server": "fs", "op": "delete", "sources": []string{"/home/f"}}, nil); err == nil {
		t.Fatal("duplicate id accepted")
	}
	if err := fx.c.Call(ctx, "files.run", map[string]any{"id": "r1", "conflict": "ask"}, nil); err == nil {
		t.Fatal("conflict must be overwrite or skip")
	}
	fx.h.Lock()
	if err := fx.c.Call(ctx, "files.run", map[string]any{"id": "r1", "conflict": "skip"}, nil); err == nil {
		t.Fatal("ran while locked")
	}
	if err := fx.c.Call(ctx, "files.plan", map[string]any{"id": "r2", "server": "fs", "op": "delete", "sources": []string{"/home/f"}}, nil); err == nil {
		t.Fatal("planned while locked")
	}
}

func TestJobStrictPlanParams(t *testing.T) {
	fx := filesHub(t)
	raw := `{"id":"s1","server":"fs","op":"upload","sources":["/tmp/x"],"dest":"/home","Sources":["/etc/passwd"]}`
	if err := fx.c.Call(context.Background(), "files.plan", json.RawMessage(raw), nil); err == nil {
		t.Fatal("a case-variant key was accepted")
	}
}

func TestJobEndedByServerChange(t *testing.T) {
	fx := filesHub(t)
	os.WriteFile(filepath.Join(fx.root, "home", "big"), []byte(strings.Repeat("z", 1<<20)), 0o644)
	plan(t, fx, map[string]any{"id": "e1", "server": "fs", "op": "download", "sources": []string{"/home/big"}, "dest": t.TempDir()})
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "e1", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	gate <- struct{}{}
	if err := fx.h.DeleteServer("fs"); err != nil {
		t.Fatal(err)
	}
	close(gate) // the job is ended by now; this lets Run see the cancel
	d := waitNote(t, fx.notes, "files.done", "e1")
	if d["cancelled"] != true || d["reason"] != "server changed" {
		t.Fatalf("done %v", d)
	}
}

func TestJobCancelAllAndPlanExpiry(t *testing.T) {
	fx := filesHub(t)
	old := planTTL
	planTTL = 50 * time.Millisecond
	t.Cleanup(func() { planTTL = old })
	os.WriteFile(filepath.Join(fx.root, "home", "f"), []byte("f"), 0o644)
	plan(t, fx, map[string]any{"id": "x1", "server": "fs", "op": "delete", "sources": []string{"/home/f"}})
	if d := waitNote(t, fx.notes, "files.done", "x1"); d["reason"] != "plan expired" {
		t.Fatalf("done %v", d)
	}
	planTTL = old
	plan(t, fx, map[string]any{"id": "x2", "server": "fs", "op": "delete", "sources": []string{"/home/f"}})
	var r map[string]any
	if err := fx.c.Call(context.Background(), "files.cancelAll", map[string]any{}, &r); err != nil || r["cancelled"] != float64(1) {
		t.Fatalf("cancelAll %v %v", r, err)
	}
	if d := waitNote(t, fx.notes, "files.done", "x2"); d["cancelled"] != true {
		t.Fatalf("done %v", d)
	}
	if b, _ := os.ReadFile(filepath.Join(fx.root, "home", "f")); string(b) != "f" {
		t.Fatal("a cancelled delete deleted")
	}
}

// TestJobExpiryNeverCancelsAStartedRun: a files.run landing right after plan
// expiry has decided to end the job must be refused, not started and then
// cancelled by that expiry.
func TestJobExpiryNeverCancelsAStartedRun(t *testing.T) {
	fx := filesHub(t)
	oldTTL, oldGrace := planTTL, cancelGrace
	planTTL, cancelGrace = 50*time.Millisecond, 30*time.Millisecond
	ran := make(chan error, 1)
	afterExpiryDecided = func() {
		ran <- fx.c.Call(context.Background(), "files.run", map[string]any{"id": "ex1", "conflict": "skip"}, nil)
	}
	t.Cleanup(func() { planTTL, cancelGrace, afterExpiryDecided = oldTTL, oldGrace, nil })
	gate := make(chan struct{}) // a run that starts blocks here, never finishing on its own
	fx.srv.GateSFTP(gate)
	t.Cleanup(func() { close(gate) })
	os.WriteFile(filepath.Join(fx.root, "home", "big"), []byte(strings.Repeat("z", 1<<20)), 0o644)
	plan(t, fx, map[string]any{"id": "ex1", "server": "fs", "op": "download", "sources": []string{"/home/big"}, "dest": t.TempDir()})
	if err := <-ran; err == nil {
		t.Fatal("files.run started a job that plan expiry had already decided to end")
	}
	if d := waitNote(t, fx.notes, "files.done", "ex1"); d["reason"] != "plan expired" {
		t.Fatalf("done %v", d)
	}
}

func TestJobProgressIsRateLimited(t *testing.T) {
	fx := filesHub(t)
	old := progressEvery
	progressEvery = time.Hour
	t.Cleanup(func() { progressEvery = old })
	os.WriteFile(filepath.Join(fx.root, "home", "big"), []byte(strings.Repeat("z", 4<<20)), 0o644)
	plan(t, fx, map[string]any{"id": "p1", "server": "fs", "op": "download", "sources": []string{"/home/big"}, "dest": t.TempDir()})
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "p1", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		m := <-fx.notes
		if m.method == "files.progress" {
			n++
		}
		if m.method == "files.done" {
			break
		}
	}
	if n > 1 {
		t.Fatalf("%d progress notes with a 1 h interval", n)
	}
}

// TestJobPlanningStalledWalkIsForceStoppedAfterGrace: a job stuck in
// "planning" must still be force-stopped by cancelGrace, since pkg/sftp's
// walk calls (Stat, ReadDir, ...) ignore ctx. No hook in sshtest stalls a
// walk mid-flight (GateSFTP only gates ReadAt/WriteAt, which planning never
// calls), so this builds a fileJob by hand with a real, already-open SFTP
// channel and state "planning" -- standing in for one whose planWalk
// goroutine is still blocked inside files.PlanDownload's walk when end()
// runs -- and checks end()'s grace timer force-closes that channel. Before
// the fix, end()'s switch had no case for "planning", so this must time out.
func TestJobPlanningStalledWalkIsForceStoppedAfterGrace(t *testing.T) {
	fx := filesHub(t)
	old := cancelGrace
	cancelGrace = 30 * time.Millisecond
	t.Cleanup(func() { cancelGrace = old })

	mgr, dc, err := fx.h.pinnedClient("fs")
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := mgr.NewSFTPOn()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	j := &fileJob{id: "stuck", server: "fs", op: files.OpDownload, dc: dc, h: fx.h,
		c: c, ctx: ctx, cancel: cancel, state: "planning", done: make(chan struct{})}

	j.end("cancelled") // as if a cancel or server change arrived mid-walk

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := c.Getwd(); err != nil {
			return // force-closed: PASS
		}
		if time.Now().After(deadline) {
			t.Fatal(`a job stuck in "planning" was never force-closed`)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestJobEndedByServerSave: servers.save (SaveServer), not just delete or
// forgetHostKey, ends a running job with "server changed" when it changes
// something that closes the connection (here, the port).
func TestJobEndedByServerSave(t *testing.T) {
	fx := filesHub(t)
	os.WriteFile(filepath.Join(fx.root, "home", "big"), []byte(strings.Repeat("z", 1<<20)), 0o644)
	plan(t, fx, map[string]any{"id": "sv1", "server": "fs", "op": "download", "sources": []string{"/home/big"}, "dest": t.TempDir()})
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "sv1", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	gate <- struct{}{}

	f, err := config.Load(fx.store)
	if err != nil {
		t.Fatal(err)
	}
	s, ok := f.FindServer("fs")
	if !ok {
		t.Fatal("server fs not found")
	}
	in := config.ServerInput{Name: s.Name, Host: s.Host, Port: s.Port + 1, User: s.User, Auth: s.Auth, KeyPath: s.KeyPath, AIVisible: s.AIVisible}
	if err := fx.h.SaveServer("fs", in); err != nil {
		t.Fatal(err)
	}
	close(gate) // the job is ended by now; this lets Run see the cancel
	d := waitNote(t, fx.notes, "files.done", "sv1")
	if d["cancelled"] != true || d["reason"] != "server changed" {
		t.Fatalf("done %v", d)
	}
}

// manyTree writes nDirs folders (nested two deep) with perDir files each, of
// varied size, mode and mtime, and returns its root.
func manyTree(t *testing.T, nDirs, perDir int) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "tree")
	mt := time.Unix(1_700_000_000, 0)
	for d := 0; d < nDirs; d++ {
		dir := filepath.Join(root, fmt.Sprintf("d%02d", d), "in")
		os.MkdirAll(dir, 0o755)
		for f := 0; f < perDir; f++ {
			mode := os.FileMode(0o644)
			if f%5 == 0 {
				mode = 0o755
			}
			p := filepath.Join(dir, fmt.Sprintf("f%02d", f))
			os.WriteFile(p, bytes.Repeat([]byte{byte(d*perDir + f)}, 1+(d*perDir+f)*37%9000), mode)
			os.Chmod(p, mode)
			os.Chtimes(p, mt.Add(time.Duration(d*perDir+f)*time.Second), mt.Add(time.Duration(d*perDir+f)*time.Second))
		}
	}
	return root
}

// sameTree fails unless a and b hold the same files with equal bytes, permission bits and mtimes.
func sameTree(t *testing.T, a, b string) {
	t.Helper()
	n := 0
	filepath.WalkDir(a, func(p string, de fs.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(a, p)
		n++
		ai, _ := os.Stat(p)
		bi, err := os.Stat(filepath.Join(b, rel))
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			return nil
		}
		ab, _ := os.ReadFile(p)
		bb, _ := os.ReadFile(filepath.Join(b, rel))
		if !bytes.Equal(ab, bb) || ai.Mode().Perm() != bi.Mode().Perm() || !ai.ModTime().Truncate(time.Second).Equal(bi.ModTime()) {
			t.Errorf("%s differs: mode %v/%v mtime %v/%v", rel, ai.Mode().Perm(), bi.Mode().Perm(), ai.ModTime(), bi.ModTime())
		}
		return nil
	})
	if n == 0 {
		t.Fatal("empty tree")
	}
}

// runCollect is run, but it also returns every files.progress "done" in the order sent.
func runCollect(t *testing.T, fx filesFixture, id, conflict string) (map[string]any, []float64) {
	t.Helper()
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": id, "conflict": conflict}, nil); err != nil {
		t.Fatal(err)
	}
	var prog []float64
	deadline := time.After(30 * time.Second)
	for {
		select {
		case n := <-fx.notes:
			var p map[string]any
			json.Unmarshal(n.params, &p)
			if p["id"] != id {
				continue
			}
			if n.method == "files.progress" {
				prog = append(prog, p["done"].(float64))
			}
			if n.method == "files.done" {
				return p, prog
			}
		case <-deadline:
			t.Fatalf("no files.done for %s", id)
		}
	}
}

func TestJobManyFilesRoundTripAndProgress(t *testing.T) {
	fx := filesHub(t)
	old := progressEvery
	progressEvery = 0
	t.Cleanup(func() { progressEvery = old })
	src := manyTree(t, 12, 20)
	p := plan(t, fx, map[string]any{"id": "m1", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	total := p["bytes"].(float64)
	d, prog := runCollect(t, fx, "m1", "skip")
	if d["copied"] != float64(240) || d["errorCount"] != float64(0) || d["bytes"] != total {
		t.Fatalf("done %v", d)
	}
	sameTree(t, src, filepath.Join(fx.root, "home", "tree"))
	noPartFiles(t, filepath.Join(fx.root, "home"))
	for i := 1; i < len(prog); i++ {
		if prog[i] < prog[i-1] {
			t.Fatalf("upload progress went back: %v then %v", prog[i-1], prog[i])
		}
	}
	if len(prog) == 0 || prog[len(prog)-1] != total {
		t.Fatalf("upload progress ends at %v, want %v", prog, total)
	}

	dest := t.TempDir()
	plan(t, fx, map[string]any{"id": "m2", "server": "fs", "op": "download", "sources": []string{"/home/tree"}, "dest": dest})
	d, prog = runCollect(t, fx, "m2", "skip")
	if d["copied"] != float64(240) || d["errorCount"] != float64(0) {
		t.Fatalf("done %v", d)
	}
	sameTree(t, src, filepath.Join(dest, "tree"))
	noPartFiles(t, dest)
	for i := 1; i < len(prog); i++ {
		if prog[i] < prog[i-1] {
			t.Fatalf("download progress went back: %v then %v", prog[i-1], prog[i])
		}
	}
	if len(prog) == 0 || prog[len(prog)-1] != total {
		t.Fatalf("download progress ends at %v, want %v", prog, total)
	}
}

func TestJobManyFilesSkipAndOverwrite(t *testing.T) {
	fx := filesHub(t)
	src := manyTree(t, 6, 20)
	plan(t, fx, map[string]any{"id": "o1", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	run(t, fx, "o1", "skip")
	// change every source file; a second run without overwrite must leave the server alone
	filepath.WalkDir(src, func(p string, de fs.DirEntry, _ error) error {
		if !de.IsDir() {
			os.WriteFile(p, []byte("new"), 0o644)
			os.Chtimes(p, time.Unix(1_700_000_000, 0), time.Unix(1_700_000_000, 0))
		}
		return nil
	})
	p := plan(t, fx, map[string]any{"id": "o2", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	if p["conflicts"].(map[string]any)["count"] != float64(120) {
		t.Fatalf("planned %v", p)
	}
	if d := run(t, fx, "o2", "skip"); d["skipped"] != float64(120) || d["copied"] != float64(0) {
		t.Fatalf("done %v", d)
	}
	if b, _ := os.ReadFile(filepath.Join(fx.root, "home", "tree", "d03", "in", "f07")); string(b) == "new" {
		t.Fatal("skip replaced a file")
	}
	plan(t, fx, map[string]any{"id": "o3", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	if d := run(t, fx, "o3", "overwrite"); d["copied"] != float64(120) || d["errorCount"] != float64(0) {
		t.Fatalf("done %v", d)
	}
	sameTree(t, src, filepath.Join(fx.root, "home", "tree"))
	noPartFiles(t, filepath.Join(fx.root, "home"))
}

// treeDirs lists the top-level folders of a manyTree, to use as plan sources.
func treeDirs(root string, n int) []string {
	var out []string
	for d := 0; d < n; d++ {
		out = append(out, filepath.Join(root, fmt.Sprintf("d%02d", d)))
	}
	return out
}

// TestJobManyFilesFailedFolder: a folder whose mkdir fails (something took its
// name after the plan) fails itself and everything under it with the parent
// error, in plan order; every other folder's files copy.
func TestJobManyFilesFailedFolder(t *testing.T) {
	src := manyTree(t, 6, 10)
	for _, op := range []string{"upload", "download"} {
		fx := filesHub(t)
		var sources []string
		var dest, taken, check string
		if op == "upload" {
			sources, dest = treeDirs(src, 6), "/home"
			taken, check = filepath.Join(fx.root, "home", "d02"), filepath.Join(fx.root, "home")
		} else {
			plan(t, fx, map[string]any{"id": "pre", "server": "fs", "op": "upload", "sources": treeDirs(src, 6), "dest": "/home"})
			run(t, fx, "pre", "skip")
			dest = t.TempDir()
			sources = []string{"/home/d00", "/home/d01", "/home/d02", "/home/d03", "/home/d04", "/home/d05"}
			taken, check = filepath.Join(dest, "d02"), dest
		}
		plan(t, fx, map[string]any{"id": "f1", "server": "fs", "op": op, "sources": sources, "dest": dest})
		os.WriteFile(taken, []byte("x"), 0o644)
		d := run(t, fx, "f1", "skip")
		// d02 itself, its "in" folder and its 10 files
		if d["copied"] != float64(50) || d["errorCount"] != float64(12) {
			t.Fatalf("%s: done %v", op, d)
		}
		errs := d["errors"].([]any)
		if !strings.HasPrefix(errs[0].(string), "d02: ") || !strings.HasPrefix(errs[1].(string), "d02/in: the containing folder") || !strings.HasPrefix(errs[2].(string), "d02/in/f") {
			t.Fatalf("%s: errors %v", op, errs[:3])
		}
		if b, _ := os.ReadFile(filepath.Join(check, "d05", "in", "f09")); len(b) == 0 {
			t.Fatalf("%s: d05 not copied", op)
		}
		noPartFiles(t, check)
	}
}

// TestJobManyFailuresKeepCapAndOrder: more failing files than the error cap;
// the cap holds and two runs of the same failing tree list the same errors.
func TestJobManyFailuresKeepCapAndOrder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0 only sets read-only on Windows, so the reads do not fail")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable files")
	}
	src := manyTree(t, 6, 20)
	filepath.WalkDir(src, func(p string, de fs.DirEntry, _ error) error {
		if !de.IsDir() && strings.ContainsAny(filepath.Base(p)[2:], "357") { // f03 f05 f07 f13 ...: 6 of every 20
			os.Chmod(p, 0)
		}
		return nil
	})
	fx := filesHub(t)
	var lists [2][]any
	for i := range lists {
		dest := fmt.Sprintf("/home/run%d", i)
		os.Mkdir(filepath.Join(fx.root, dest), 0o755)
		id := fmt.Sprintf("e%d", i)
		plan(t, fx, map[string]any{"id": id, "server": "fs", "op": "upload", "sources": []string{src}, "dest": dest})
		d := run(t, fx, id, "skip")
		if d["errorCount"].(float64) <= files.MaxErrors || len(d["errors"].([]any)) != files.MaxErrors {
			t.Fatalf("done %v", d)
		}
		lists[i] = d["errors"].([]any)
	}
	noPartFiles(t, filepath.Join(fx.root, "home"))
	if fmt.Sprint(lists[0]) != fmt.Sprint(lists[1]) {
		t.Fatalf("error lists differ:\n%v\n%v", lists[0], lists[1])
	}
}

// TestJobManyFilesCancelLeavesNothing: a cancel while many files are in
// flight ends the job within the grace and leaves no part file or staging folder.
func TestJobManyFilesCancelLeavesNothing(t *testing.T) {
	fx := filesHub(t)
	src := manyTree(t, 6, 20)
	// top-level files too, so some uploads stage beside their destination
	var sources []string
	for i := 0; i < 10; i++ {
		f := filepath.Join(src, fmt.Sprintf("top%d", i))
		os.WriteFile(f, bytes.Repeat([]byte("t"), 5000), 0o644)
		sources = append(sources, f)
	}
	sources = append(sources, treeDirs(src, 6)...)
	plan(t, fx, map[string]any{"id": "x1", "server": "fs", "op": "upload", "sources": sources, "dest": "/home"})
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "x1", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		gate <- struct{}{} // let a few writes through: several files are mid-flight
	}
	start := time.Now()
	sendNote(t, fx.w, "files.cancel", map[string]any{"id": "x1"})
	close(gate)
	d := waitNote(t, fx.notes, "files.done", "x1")
	if d["cancelled"] != true || time.Since(start) > cancelGrace+time.Second {
		t.Fatalf("done %v after %v", d, time.Since(start))
	}
	noPartFiles(t, filepath.Join(fx.root, "home"))
}

// TestJobManyFilesEndedByServerSave: a server save while many files are in
// flight ends the job with "server changed".
func TestJobManyFilesEndedByServerSave(t *testing.T) {
	fx := filesHub(t)
	src := manyTree(t, 6, 20)
	plan(t, fx, map[string]any{"id": "sv2", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "sv2", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	gate <- struct{}{}
	f, err := config.Load(fx.store)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := f.FindServer("fs")
	in := config.ServerInput{Name: s.Name, Host: s.Host, Port: s.Port + 1, User: s.User, Auth: s.Auth, KeyPath: s.KeyPath, AIVisible: s.AIVisible}
	if err := fx.h.SaveServer("fs", in); err != nil {
		t.Fatal(err)
	}
	close(gate)
	d := waitNote(t, fx.notes, "files.done", "sv2")
	if d["cancelled"] != true || d["reason"] != "server changed" {
		t.Fatalf("done %v", d)
	}
	// part files may remain: the connection is gone, so nothing can remove them
}

// TestJobUploadPlanAgainstExistingTree: the plan reads each remote folder
// once instead of asking about every item, and must say what asking would.
func TestJobUploadPlanAgainstExistingTree(t *testing.T) {
	fx := filesHub(t)
	src := filepath.Join(t.TempDir(), "proj")
	for f, body := range map[string]string{
		"a.txt": "a", "same/b.txt": "b", "same/c.txt": "c", "new/d.txt": "d", "new/deep/e.txt": "e",
		"blocked/f.txt": "f", "Mixed/g.txt": "g",
	} {
		os.MkdirAll(filepath.Dir(filepath.Join(src, f)), 0o755)
		os.WriteFile(filepath.Join(src, f), []byte(body), 0o644)
	}
	home := filepath.Join(fx.root, "home", "proj")
	os.MkdirAll(filepath.Join(home, "same"), 0o755)
	os.WriteFile(filepath.Join(home, "a.txt"), []byte("old"), 0o644)
	os.WriteFile(filepath.Join(home, "same", "c.txt"), []byte("old"), 0o644)
	os.WriteFile(filepath.Join(home, "blocked"), []byte("a file"), 0o644) // where the upload has a folder

	p := plan(t, fx, map[string]any{"id": "e1", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	// proj, same, new, new/deep, Mixed are folders; blocked and its file are the error
	if p["files"] != float64(6) || p["dirs"] != float64(5) || p["bytes"] != float64(6) {
		t.Fatalf("planned %v", p)
	}
	if c := p["conflicts"].(map[string]any); c["count"] != float64(2) {
		t.Fatalf("conflicts %v", c)
	}
	if p["errorCount"] != float64(1) || !strings.HasPrefix(p["errors"].([]any)[0].(string), "proj/blocked: ") {
		t.Fatalf("errors %v", p["errors"])
	}
	if d := run(t, fx, "e1", "skip"); d["copied"] != float64(4) || d["skipped"] != float64(2) {
		t.Fatalf("done %v", d)
	}
	if b, _ := os.ReadFile(filepath.Join(home, "a.txt")); string(b) != "old" {
		t.Fatal("skip replaced a file")
	}
	if b, _ := os.ReadFile(filepath.Join(home, "new", "deep", "e.txt")); string(b) != "e" {
		t.Fatal("new tree not uploaded")
	}

	os.Remove(filepath.Join(home, "blocked"))
	p = plan(t, fx, map[string]any{"id": "e2", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	if p["files"] != float64(7) || p["dirs"] != float64(6) || p["errorCount"] != float64(0) || p["conflicts"].(map[string]any)["count"] != float64(6) {
		t.Fatalf("planned %v", p)
	}
	if d := run(t, fx, "e2", "overwrite"); d["copied"] != float64(7) || d["errorCount"] != float64(0) {
		t.Fatalf("done %v", d)
	}
	if b, _ := os.ReadFile(filepath.Join(home, "same", "c.txt")); string(b) != "c" {
		t.Fatal("overwrite did not replace")
	}
	noPartFiles(t, filepath.Join(fx.root, "home"))
}

// TestJobUploadPlanManyTopLevelSources: more than a few sources are checked
// against one listing of the destination, with the same result as one by one.
func TestJobUploadPlanManyTopLevelSources(t *testing.T) {
	fx := filesHub(t)
	dir := t.TempDir()
	var sources []string
	for i := 0; i < 12; i++ {
		p := filepath.Join(dir, fmt.Sprintf("f%02d", i))
		os.WriteFile(p, []byte("new"), 0o644)
		sources = append(sources, p)
	}
	os.MkdirAll(filepath.Join(fx.root, "home", "f03"), 0o755) // a folder where the upload has a file
	os.WriteFile(filepath.Join(fx.root, "home", "f05"), []byte("old"), 0o644)

	p := plan(t, fx, map[string]any{"id": "t1", "server": "fs", "op": "upload", "sources": sources, "dest": "/home"})
	if p["files"] != float64(11) || p["errorCount"] != float64(1) || p["conflicts"].(map[string]any)["count"] != float64(1) {
		t.Fatalf("planned %v", p)
	}
	if !strings.HasPrefix(p["errors"].([]any)[0].(string), "f03: ") {
		t.Fatalf("errors %v", p["errors"])
	}
	if d := run(t, fx, "t1", "skip"); d["copied"] != float64(10) || d["skipped"] != float64(1) {
		t.Fatalf("done %v", d)
	}
}

// wideJobTree writes tree/wNN/{f0..f3,sub/f0..f3} for n sibling folders, the
// folders with their own mode and mtime, and returns its root.
func wideJobTree(t *testing.T, n int) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "tree")
	mt := time.Unix(1_700_000_000, 0)
	var dirs []string
	for i := 0; i < n; i++ {
		for _, d := range []string{fmt.Sprintf("w%02d", i), filepath.Join(fmt.Sprintf("w%02d", i), "sub")} {
			dir := filepath.Join(root, d)
			os.MkdirAll(dir, 0o755)
			dirs = append(dirs, dir)
			for f := 0; f < 4; f++ {
				os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d", f)), bytes.Repeat([]byte{byte(i + f)}, 100+i*f), 0o644)
			}
		}
	}
	dirs = append(dirs, root)
	for i := len(dirs) - 1; i >= 0; i-- { // children first: a file write moves its folder's mtime
		os.Chmod(dirs[i], 0o750)
		os.Chtimes(dirs[i], mt, mt)
	}
	return root
}

// sameDirs fails unless every folder under a is under b with the same
// permission bits and mtime.
func sameDirs(t *testing.T, a, b string) {
	t.Helper()
	n := 0
	filepath.WalkDir(a, func(p string, de fs.DirEntry, err error) error {
		if err != nil || !de.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(a, p)
		n++
		ai, _ := os.Stat(p)
		bi, err := os.Stat(filepath.Join(b, rel))
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			return nil
		}
		if ai.Mode().Perm() != bi.Mode().Perm() || !ai.ModTime().Equal(bi.ModTime()) {
			t.Errorf("folder %s differs: mode %v/%v mtime %v/%v", rel, ai.Mode().Perm(), bi.Mode().Perm(), ai.ModTime(), bi.ModTime())
		}
		return nil
	})
	if n != 51 {
		t.Fatalf("%d folders compared, want 51", n)
	}
}

// TestJobWideTreeRoundTrip: 25 sibling folders are made concurrently; every
// file and folder, upload and download, comes out with its bytes, mode and
// mtime, and the folders keep theirs although files were written into them.
func TestJobWideTreeRoundTrip(t *testing.T) {
	fx := filesHub(t)
	src := wideJobTree(t, 25)
	plan(t, fx, map[string]any{"id": "w1", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	d := run(t, fx, "w1", "skip")
	if d["copied"] != float64(200) || d["errorCount"] != float64(0) {
		t.Fatalf("done %v", d)
	}
	sameTree(t, src, filepath.Join(fx.root, "home", "tree"))
	sameDirs(t, src, filepath.Join(fx.root, "home", "tree"))
	noPartFiles(t, filepath.Join(fx.root, "home"))

	dest := t.TempDir()
	plan(t, fx, map[string]any{"id": "w2", "server": "fs", "op": "download", "sources": []string{"/home/tree"}, "dest": dest})
	d = run(t, fx, "w2", "skip")
	if d["copied"] != float64(200) || d["errorCount"] != float64(0) {
		t.Fatalf("done %v", d)
	}
	sameTree(t, src, filepath.Join(dest, "tree"))
	sameDirs(t, src, filepath.Join(dest, "tree"))
	noPartFiles(t, dest)
}

// TestJobWideFailedFoldersKeepOrderAndCap: several sibling folders fail to be
// made (something took their names after the plan); each fails with
// everything beneath it, the other folders copy, the error cap holds, and two
// runs list the same errors in the same order.
func TestJobWideFailedFoldersKeepOrderAndCap(t *testing.T) {
	fx := filesHub(t)
	src := wideJobTree(t, 25)
	var sources []string
	for i := 0; i < 25; i++ {
		sources = append(sources, filepath.Join(src, fmt.Sprintf("w%02d", i)))
	}
	var lists [2][]string
	for i := range lists {
		dest := fmt.Sprintf("/home/run%d", i)
		os.Mkdir(filepath.Join(fx.root, dest), 0o755)
		id := fmt.Sprintf("wf%d", i)
		plan(t, fx, map[string]any{"id": id, "server": "fs", "op": "upload", "sources": sources, "dest": dest})
		for _, b := range []string{"w03", "w11", "w17"} {
			os.WriteFile(filepath.Join(fx.root, dest, b), []byte("x"), 0o644)
		}
		d := run(t, fx, id, "skip")
		// each failed folder: itself, its 4 files, "sub" and its 4 files
		if d["copied"] != float64(22*8) || d["errorCount"] != float64(30) || len(d["errors"].([]any)) != files.MaxErrors {
			t.Fatalf("done %v", d)
		}
		for j, e := range d["errors"].([]any) {
			msg := strings.ReplaceAll(e.(string), fmt.Sprintf("run%d", i), "runN") // the server's message names the destination
			if j == 0 && !strings.HasPrefix(msg, "w03: ") {
				t.Fatalf("first error %q, want w03's own", msg)
			}
			if j > 0 && !strings.Contains(msg, "could not be created") && !strings.HasPrefix(msg, "w11: ") {
				t.Fatalf("error %d is %q", j, msg)
			}
			lists[i] = append(lists[i], msg)
		}
		if b, _ := os.ReadFile(filepath.Join(fx.root, dest, "w24", "sub", "f3")); len(b) == 0 {
			t.Fatal("w24 not copied")
		}
		noPartFiles(t, filepath.Join(fx.root, dest))
	}
	if strings.Join(lists[0], "\n") != strings.Join(lists[1], "\n") {
		t.Fatalf("error lists differ:\n%v\n%v", lists[0], lists[1])
	}
}

// TestJobWideCancelLeavesNothing: a cancel while sibling folders are being
// made and filled ends the job within the grace and leaves no part file or
// staging folder.
func TestJobWideCancelLeavesNothing(t *testing.T) {
	fx := filesHub(t)
	src := wideJobTree(t, 25)
	plan(t, fx, map[string]any{"id": "wc", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "wc", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		gate <- struct{}{}
	}
	start := time.Now()
	sendNote(t, fx.w, "files.cancel", map[string]any{"id": "wc"})
	close(gate)
	d := waitNote(t, fx.notes, "files.done", "wc")
	if d["cancelled"] != true || time.Since(start) > cancelGrace+time.Second {
		t.Fatalf("done %v after %v", d, time.Since(start))
	}
	noPartFiles(t, filepath.Join(fx.root, "home"))
}
