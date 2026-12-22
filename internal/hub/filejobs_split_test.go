package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/files"
)

// splitSource writes a random file of size bytes, mode 0640, to a new folder.
func splitSource(t *testing.T, size int) (string, []byte) {
	t.Helper()
	b := make([]byte, size)
	rand.Read(b)
	p := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(p, b, 0o640); err != nil {
		t.Fatal(err)
	}
	os.Chmod(p, 0o640)
	return p, b
}

// jobExtras waits until job id holds at least n extra channels and returns them.
func jobExtras(t *testing.T, fx filesFixture, id string, n int) []io.Closer {
	t.Helper()
	var got []io.Closer
	if !waitFor(t, "extra channels of "+id, func() bool {
		fx.h.files.mu.Lock()
		defer fx.h.files.mu.Unlock()
		for e := range fx.h.files.all {
			if j, ok := e.(*fileJob); ok && j.id == id {
				j.extra.mu.Lock()
				defer j.extra.mu.Unlock()
				got = got[:0]
				for c := range j.extra.all {
					got = append(got, c)
				}
				return len(got) >= n
			}
		}
		return false
	}) {
		t.FailNow()
	}
	return got
}

// extrasHeld reports whether any connection still holds extra-channel budget.
func extrasHeld() bool {
	extraMu.Lock()
	defer extraMu.Unlock()
	return len(extraUsed) != 0
}

// wantFileAudit checks that the file records are exactly one start and one end
// per job, in the usual shape, and returns the end records.
func wantFileAudit(t *testing.T, fx filesFixture, jobs int) []map[string]any {
	t.Helper()
	var recs []map[string]any
	if !waitFor(t, "the end audit records", func() bool {
		_, all := readAudit(t, fx.store)
		recs = recs[:0]
		for _, r := range all {
			if r["kind"] == "file" {
				recs = append(recs, r)
			}
		}
		return len(recs) >= 2*jobs
	}) {
		t.FailNow()
	}
	var ends []map[string]any
	starts := 0
	for _, r := range recs {
		if (r["action"] != "upload" && r["action"] != "download") || r["server"] != "fs" {
			t.Fatalf("unexpected file record %v", r)
		}
		for k := range r {
			switch k {
			case "time", "kind", "phase", "action", "server", "host", "port", "remote", "local", "conflict", "files", "bytes", "skipped", "errorCount", "cancelled", "reason", "copied", "seq":
			default:
				t.Fatalf("new audit field %q in %v", k, r)
			}
		}
		switch r["phase"] {
		case "start":
			starts++
		case "end":
			ends = append(ends, r)
		default:
			t.Fatalf("phase %v", r["phase"])
		}
	}
	if starts != jobs || len(ends) != jobs {
		t.Fatalf("%d start and %d end records for %d jobs", starts, len(ends), jobs)
	}
	return ends
}

// needSplit skips a test that needs an upload to split: files.safeRealDir
// refuses folders Go reports as 0777 on Windows, so the in-process server never
// gets a split there (the one-channel fallback is the right behaviour).
func needSplit(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX modes: the upload does not split")
	}
}

func TestJobSplitUploadRoundTrip(t *testing.T) {
	needSplit(t)
	defer files.SetSplitMinForTest(1 << 20)()
	old := progressEvery
	progressEvery = 0
	t.Cleanup(func() { progressEvery = old })
	fx := filesHub(t)
	src, want := splitSource(t, 3<<20+4321)
	mt := time.Date(2020, 3, 4, 5, 6, 7, 0, time.UTC)
	os.Chtimes(src, mt, mt)
	p := plan(t, fx, map[string]any{"id": "s1", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	base := fx.srv.SFTPOpens() // the job's own channel
	d, prog := runCollect(t, fx, "s1", "skip")
	if d["copied"] != float64(1) || d["errorCount"] != float64(0) || d["bytes"] != p["bytes"] || d["cancelled"] != false {
		t.Fatalf("done %v", d)
	}
	if n := fx.srv.SFTPOpens() - base; n != 3 {
		t.Fatalf("%d extra channels opened, want 3", n)
	}
	dst := filepath.Join(fx.root, "home", "big.bin")
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
	if fi, _ := os.Stat(dst); (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o640) || !fi.ModTime().Equal(mt) {
		t.Fatalf("mode %v mtime %v", fi.Mode(), fi.ModTime())
	}
	noPartFiles(t, filepath.Join(fx.root, "home"))
	for i := 1; i < len(prog); i++ {
		if prog[i] < prog[i-1] {
			t.Fatalf("progress went back: %v then %v", prog[i-1], prog[i])
		}
	}
	if len(prog) == 0 || prog[len(prog)-1] != p["bytes"].(float64) {
		t.Fatalf("progress ends at %v, want %v", prog, p["bytes"])
	}
}

func TestJobSplitBelowThresholdTakesTheOldPath(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	fx := filesHub(t)
	src, want := splitSource(t, 1<<20-1)
	plan(t, fx, map[string]any{"id": "s2", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	base := fx.srv.SFTPOpens()
	if d := run(t, fx, "s2", "skip"); d["copied"] != float64(1) {
		t.Fatalf("done %v", d)
	}
	if n := fx.srv.SFTPOpens() - base; n != 0 {
		t.Fatalf("%d extra channels opened for a file below the threshold", n)
	}
	if got, _ := os.ReadFile(filepath.Join(fx.root, "home", "big.bin")); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
}

// A server that refuses extra channels (all of them, or all but one) still completes.
func TestJobSplitServerRefusesExtraChannels(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	for _, allow := range []int{0, 1} {
		fx := filesHub(t)
		src, want := splitSource(t, 3<<20+99)
		plan(t, fx, map[string]any{"id": "s3", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
		fx.srv.RefuseSFTPAfter(allow)
		d := run(t, fx, "s3", "skip")
		if d["copied"] != float64(1) || d["errorCount"] != float64(0) || d["cancelled"] != false {
			t.Fatalf("allow %d: done %v", allow, d)
		}
		if got, _ := os.ReadFile(filepath.Join(fx.root, "home", "big.bin")); !bytes.Equal(got, want) {
			t.Fatalf("allow %d: content differs", allow)
		}
		noPartFiles(t, filepath.Join(fx.root, "home"))
	}
}

// A range that fails fails the file and leaves no part file, staging folder or destination.
func TestJobSplitFailedRangeLeavesNothing(t *testing.T) {
	needSplit(t)
	defer files.SetSplitMinForTest(1 << 20)()
	fx := filesHub(t)
	src, _ := splitSource(t, 3<<20)
	plan(t, fx, map[string]any{"id": "s4", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "s4", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	extras := jobExtras(t, fx, "s4", 3)
	time.Sleep(200 * time.Millisecond) // every range is writing, held by the gate
	extras[0].Close()                  // one range's channel dies
	close(gate)
	d := waitNote(t, fx.notes, "files.done", "s4")
	if d["copied"] != float64(0) || (d["errorCount"] == float64(0) && d["reason"] == "") {
		t.Fatalf("a file with a dead range counted: %v", d)
	}
	if ents, _ := os.ReadDir(filepath.Join(fx.root, "home")); len(ents) != 0 {
		t.Fatalf("left in home: %v", ents)
	}
}

// Cancel ends within the grace period although an extra open never answers and the
// transfer's own channel is stalled mid-write.
func TestJobSplitCancelWhileAnExtraOpenIsStalled(t *testing.T) {
	needSplit(t)
	defer files.SetSplitMinForTest(1 << 20)()
	fx := filesHub(t)
	src, _ := splitSource(t, 3<<20)
	plan(t, fx, map[string]any{"id": "s5", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	base := fx.srv.SFTPOpens()
	fx.srv.StallSFTPAfter(0)
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "s5", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, "the extra opens to reach the server", func() bool { return fx.srv.SFTPOpens()-base == 3 }) {
		return
	}
	start := time.Now()
	sendNote(t, fx.w, "files.cancel", map[string]any{"id": "s5"})
	d := waitNote(t, fx.notes, "files.done", "s5")
	if d["cancelled"] != true {
		t.Fatalf("done %v", d)
	}
	if el := time.Since(start); el > cancelGrace+2*time.Second {
		t.Fatalf("files.done after %v", el)
	}
	close(gate) // frees the served channel's blocked write; the stalled ones never read it
	// every stalled session is closed by the grace, not left to the 30 s setup watchdog
	for fx.srv.SFTPLive() != 0 {
		if time.Since(start) > cancelGrace+2*time.Second {
			t.Fatalf("%d sftp sessions still live %v after the cancel", fx.srv.SFTPLive(), time.Since(start))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !waitFor(t, "the stalled extras' budget to be returned", func() bool { return !extrasHeld() }) {
		t.Fatal("extraUsed still has an entry after the cancel")
	}
	if e := wantFileAudit(t, fx, 1)[0]; e["cancelled"] != true {
		t.Fatalf("end record %v", e)
	}
	if ents, _ := os.ReadDir(filepath.Join(fx.root, "home")); len(ents) != 0 {
		t.Logf("left in home (the stalled server could not be asked to remove them): %v", ents)
	}
}

// A server save mid-transfer ends it with "server changed", and every extra channel is closed.
func TestJobSplitEndedByServerSaveClosesEveryChannel(t *testing.T) {
	needSplit(t)
	defer files.SetSplitMinForTest(1 << 20)()
	fx := filesHub(t)
	src, _ := splitSource(t, 3<<20)
	plan(t, fx, map[string]any{"id": "s6", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "s6", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	extras := jobExtras(t, fx, "s6", 3)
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
	d := waitNote(t, fx.notes, "files.done", "s6")
	if d["cancelled"] != true || d["reason"] != "server changed" {
		t.Fatalf("done %v", d)
	}
	_ = extras
	if !waitFor(t, "every sftp session, the extras included, to be closed", func() bool { return fx.srv.SFTPLive() == 0 }) {
		t.Fatalf("%d sftp sessions still live", fx.srv.SFTPLive())
	}
}

// Transfers on one connection share its 3 extra channels, so terminals keep a
// session; a transfer that finds none free runs on its own channel.
func TestJobSplitExtrasAreSharedPerConnection(t *testing.T) {
	needSplit(t)
	defer files.SetSplitMinForTest(1 << 20)()
	fx := filesHub(t)
	src1, want1 := splitSource(t, 3<<20+7)
	src2, want2 := splitSource(t, 3<<20+11)
	src2b := filepath.Join(filepath.Dir(src2), "big2.bin")
	if err := os.Rename(src2, src2b); err != nil {
		t.Fatal(err)
	}
	plan(t, fx, map[string]any{"id": "m1", "server": "fs", "op": "upload", "sources": []string{src1}, "dest": "/home"})
	plan(t, fx, map[string]any{"id": "m2", "server": "fs", "op": "upload", "sources": []string{src2b}, "dest": "/home"})
	baseOpens, baseLive := fx.srv.SFTPOpens(), fx.srv.SFTPLive() // the two own channels, and any shared client
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	for _, id := range []string{"m1", "m2"} {
		if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": id, "conflict": "skip"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if !waitFor(t, "the extra opens to reach the server", func() bool { return fx.srv.SFTPOpens()-baseOpens >= 3 }) {
		t.FailNow()
	}
	time.Sleep(300 * time.Millisecond) // a fourth open, if the budget let one through, lands now
	if n, live := fx.srv.SFTPOpens()-baseOpens, fx.srv.SFTPLive()-baseLive; n != 3 || live > 3 {
		t.Fatalf("%d extra channels opened, %d live beyond the own ones; want 3 and at most 3", n, live)
	}
	close(gate)
	for pending := 2; pending > 0; { // either job may end first; waitNote would drop the other's note
		select {
		case n := <-fx.notes:
			if n.method != "files.done" {
				continue
			}
			var d map[string]any
			json.Unmarshal(n.params, &d)
			if d["copied"] != float64(1) || d["errorCount"] != float64(0) {
				t.Fatalf("done %v", d)
			}
			pending--
		case <-time.After(10 * time.Second):
			t.Fatal("a job did not finish")
		}
	}
	for name, want := range map[string][]byte{"big.bin": want1, "big2.bin": want2} {
		if got, _ := os.ReadFile(filepath.Join(fx.root, "home", name)); !bytes.Equal(got, want) {
			t.Fatalf("%s: content differs", name)
		}
	}
	noPartFiles(t, filepath.Join(fx.root, "home"))
	if !waitFor(t, "the connection's extra budget to be returned", func() bool { return !extrasHeld() }) {
		t.Fatal("extraUsed still has an entry after both jobs ended")
	}
	for _, e := range wantFileAudit(t, fx, 2) {
		if e["errorCount"] != nil || e["cancelled"] != nil {
			t.Fatalf("end record %v", e)
		}
	}
	// the returned budget is whole again: a later split gets all 3
	src3, _ := splitSource(t, 3<<20+13)
	plan(t, fx, map[string]any{"id": "m3", "server": "fs", "op": "upload", "sources": []string{src3}, "dest": "/home"})
	gate3 := make(chan struct{})
	fx.srv.GateSFTP(gate3)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "m3", "conflict": "overwrite"}, nil); err != nil {
		t.Fatal(err)
	}
	jobExtras(t, fx, "m3", 3)
	close(gate3)
	waitNote(t, fx.notes, "files.done", "m3")
}

// With no extra channel free a large file takes the unsplit path: it opens no
// session beyond its own, and the content is right.
func TestJobSplitWithNoBudgetStaysOnOne(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	extraMu.Lock()
	old := maxExtraChannels
	maxExtraChannels = 0
	extraMu.Unlock()
	defer func() { extraMu.Lock(); maxExtraChannels = old; extraMu.Unlock() }()
	fx := filesHub(t)
	src, want := splitSource(t, 3<<20+5)
	plan(t, fx, map[string]any{"id": "z1", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	base := fx.srv.SFTPOpens()
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "z1", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	d := waitNote(t, fx.notes, "files.done", "z1")
	if d["copied"] != float64(1) || d["errorCount"] != float64(0) {
		t.Fatalf("done %v", d)
	}
	if n := fx.srv.SFTPOpens() - base; n != 0 {
		t.Fatalf("%d extra sftp sessions opened with no budget", n)
	}
	if got, _ := os.ReadFile(filepath.Join(fx.root, "home", "big.bin")); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
	wantFileAudit(t, fx, 1)
}
