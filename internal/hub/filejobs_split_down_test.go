package hub

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/files"
)

// splitRemote puts a random file big.bin, mode 0640, into the test server's home.
func splitRemote(t *testing.T, fx filesFixture, size int) (string, []byte) {
	t.Helper()
	src, b := splitSource(t, size)
	p := filepath.Join(fx.root, "home", "big.bin")
	if err := os.WriteFile(p, b, 0o640); err != nil {
		t.Fatal(err)
	}
	os.Chmod(p, 0o640)
	os.Remove(src)
	return p, b
}

func planDown(t *testing.T, fx filesFixture, id, dest string) map[string]any {
	t.Helper()
	return plan(t, fx, map[string]any{"id": id, "server": "fs", "op": "download", "sources": []string{"/home/big.bin"}, "dest": dest})
}

func TestJobSplitDownloadRoundTrip(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	old := progressEvery
	progressEvery = 0
	t.Cleanup(func() { progressEvery = old })
	fx := filesHub(t)
	rp, want := splitRemote(t, fx, 3<<20+4321)
	mt := time.Date(2020, 3, 4, 5, 6, 7, 0, time.UTC)
	os.Chtimes(rp, mt, mt)
	dest := t.TempDir()
	p := planDown(t, fx, "d1", dest)
	base := fx.srv.SFTPOpens()
	d, prog := runCollect(t, fx, "d1", "skip")
	if d["copied"] != float64(1) || d["errorCount"] != float64(0) || d["bytes"] != p["bytes"] || d["cancelled"] != false {
		t.Fatalf("done %v", d)
	}
	if n := fx.srv.SFTPOpens() - base; n != 3 {
		t.Fatalf("%d extra channels opened, want 3", n)
	}
	dst := filepath.Join(dest, "big.bin")
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
	if fi, _ := os.Stat(dst); (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o640) || !fi.ModTime().Equal(mt) {
		t.Fatalf("mode %v mtime %v", fi.Mode(), fi.ModTime())
	}
	noPartFiles(t, dest)
	for i := 1; i < len(prog); i++ {
		if prog[i] < prog[i-1] {
			t.Fatalf("progress went back: %v then %v", prog[i-1], prog[i])
		}
	}
	if len(prog) == 0 || prog[len(prog)-1] != p["bytes"].(float64) {
		t.Fatalf("progress ends at %v, want %v", prog, p["bytes"])
	}
}

func TestJobSplitDownloadBelowThresholdTakesTheOldPath(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	fx := filesHub(t)
	_, want := splitRemote(t, fx, 1<<20-1)
	dest := t.TempDir()
	planDown(t, fx, "d2", dest)
	base := fx.srv.SFTPOpens()
	if d := run(t, fx, "d2", "skip"); d["copied"] != float64(1) {
		t.Fatalf("done %v", d)
	}
	if n := fx.srv.SFTPOpens() - base; n != 0 {
		t.Fatalf("%d extra channels opened for a file below the threshold", n)
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "big.bin")); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
}

// An AI download carries the secret scan and never splits: the server sees only
// the transfer's own channel.
func TestTransferDownloadNeverSplits(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	fx, proj := aiFiles(t)
	_, want := splitRemote(t, fx, 3<<20)
	base := fx.srv.SFTPOpens()
	if _, err := decideTransfer(t, fx.h, TransferRequest{Server: "fs", Op: files.OpDownload, Root: proj, Local: []string{"."}, Remote: []string{"/home/big.bin"}}, broker.Decision{Outcome: broker.Allowed}); err != nil {
		t.Fatal(err)
	}
	if n := fx.srv.SFTPOpens() - base; n != 1 {
		t.Fatalf("the server saw %d sftp opens, want 1 (the transfer's own)", n)
	}
	if got, _ := os.ReadFile(filepath.Join(proj, "big.bin")); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
}

// Without the overwrite choice an existing local file stays.
func TestJobSplitDownloadNoOverwriteWithoutTheChoice(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	fx := filesHub(t)
	splitRemote(t, fx, 3<<20)
	dest := t.TempDir()
	dst := filepath.Join(dest, "big.bin")
	os.WriteFile(dst, []byte("mine"), 0o644)
	planDown(t, fx, "d3", dest)
	run(t, fx, "d3", "skip")
	if b, _ := os.ReadFile(dst); string(b) != "mine" {
		t.Fatal("the existing file was replaced")
	}
	noPartFiles(t, dest)
}

func TestJobSplitDownloadServerRefusesExtraChannels(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	for _, allow := range []int{0, 1} {
		fx := filesHub(t)
		_, want := splitRemote(t, fx, 3<<20+99)
		dest := t.TempDir()
		planDown(t, fx, "d4", dest)
		fx.srv.RefuseSFTPAfter(allow)
		d := run(t, fx, "d4", "skip")
		if d["copied"] != float64(1) || d["errorCount"] != float64(0) || d["cancelled"] != false {
			t.Fatalf("allow %d: done %v", allow, d)
		}
		if got, _ := os.ReadFile(filepath.Join(dest, "big.bin")); !bytes.Equal(got, want) {
			t.Fatalf("allow %d: content differs", allow)
		}
	}
}

func TestJobSplitDownloadFailedRangeLeavesNothing(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	fx := filesHub(t)
	splitRemote(t, fx, 3<<20)
	dest := t.TempDir()
	planDown(t, fx, "d5", dest)
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "d5", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	extras := jobExtras(t, fx, "d5", 3)
	time.Sleep(200 * time.Millisecond) // every range is reading, held by the gate
	extras[0].Close()
	close(gate)
	d := waitNote(t, fx.notes, "files.done", "d5")
	if d["copied"] != float64(0) || (d["errorCount"] == float64(0) && d["reason"] == "") {
		t.Fatalf("a file with a dead range counted: %v", d)
	}
	if ents, _ := os.ReadDir(dest); len(ents) != 0 {
		t.Fatalf("left in the destination: %v", ents)
	}
}

func TestJobSplitDownloadCancelWhileAnExtraOpenIsStalled(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	fx := filesHub(t)
	splitRemote(t, fx, 3<<20)
	dest := t.TempDir()
	planDown(t, fx, "d6", dest)
	base := fx.srv.SFTPOpens()
	fx.srv.StallSFTPAfter(0)
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "d6", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, "the extra opens to reach the server", func() bool { return fx.srv.SFTPOpens()-base == 3 }) {
		return
	}
	start := time.Now()
	sendNote(t, fx.w, "files.cancel", map[string]any{"id": "d6"})
	d := waitNote(t, fx.notes, "files.done", "d6")
	if d["cancelled"] != true {
		t.Fatalf("done %v", d)
	}
	if el := time.Since(start); el > cancelGrace+2*time.Second {
		t.Fatalf("files.done after %v", el)
	}
	close(gate)
	for fx.srv.SFTPLive() != 0 {
		if time.Since(start) > cancelGrace+2*time.Second {
			t.Fatalf("%d sftp sessions still live %v after the cancel", fx.srv.SFTPLive(), time.Since(start))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if ents, _ := os.ReadDir(dest); len(ents) != 0 {
		t.Fatalf("left in the destination: %v", ents)
	}
}

func TestJobSplitDownloadEndedByServerSaveClosesEveryChannel(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	fx := filesHub(t)
	splitRemote(t, fx, 3<<20)
	dest := t.TempDir()
	planDown(t, fx, "d7", dest)
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "d7", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	jobExtras(t, fx, "d7", 3)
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
	d := waitNote(t, fx.notes, "files.done", "d7")
	if d["cancelled"] != true || d["reason"] != "server changed" {
		t.Fatalf("done %v", d)
	}
	if !waitFor(t, "every sftp session, the extras included, to be closed", func() bool { return fx.srv.SFTPLive() == 0 }) {
		t.Fatalf("%d sftp sessions still live", fx.srv.SFTPLive())
	}
	if ents, _ := os.ReadDir(dest); len(ents) != 0 {
		t.Fatalf("left in the destination: %v", ents)
	}
}

// With no extra channel free a large download takes the unsplit path: it opens
// no session beyond its own, and the content is right.
func TestJobSplitDownloadWithNoBudgetStaysOnOne(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	extraMu.Lock()
	old := maxExtraChannels
	maxExtraChannels = 0
	extraMu.Unlock()
	defer func() { extraMu.Lock(); maxExtraChannels = old; extraMu.Unlock() }()
	fx := filesHub(t)
	_, want := splitRemote(t, fx, 3<<20+5)
	dest := t.TempDir()
	planDown(t, fx, "z2", dest)
	base := fx.srv.SFTPOpens()
	d := run(t, fx, "z2", "skip")
	if d["copied"] != float64(1) || d["errorCount"] != float64(0) {
		t.Fatalf("done %v", d)
	}
	if n := fx.srv.SFTPOpens() - base; n != 0 {
		t.Fatalf("%d extra sftp sessions opened with no budget", n)
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "big.bin")); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
	noPartFiles(t, dest)
	wantFileAudit(t, fx, 1)
}
