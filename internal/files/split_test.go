package files

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/lang315/sshgate/internal/sshx/sshtest"
)

// splitRig is a test server with a main channel c and a Channels func that
// opens more on the same connection, in its own goroutine so that it can give
// up on ctx like the hub's does, and records every client it handed out.
type splitRig struct {
	c    *sftp.Client
	srv  *sshtest.Server
	root string
	conn *ssh.Client

	mu    sync.Mutex
	extra []*sftp.Client
	asked atomic.Int32
}

func newSplitRig(t *testing.T) *splitRig {
	t.Helper()
	c, srv, root := remote(t)
	cc := &ssh.ClientConfig{User: "u", Auth: []ssh.AuthMethod{ssh.Password("x")}, HostKeyCallback: ssh.InsecureIgnoreHostKey()}
	conn, err := ssh.Dial("tcp", srv.Addr(), cc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &splitRig{c: c, srv: srv, root: root, conn: conn}
}

type sessCloser struct {
	io.Writer
	s *ssh.Session
}

func (w sessCloser) Close() error { return w.s.Close() }

// open is a client on its own channel whose Close closes the channel, as
// sshx's does: a plain sftp.Client.Close waits for a stalled server.
func (g *splitRig) open() (*sftp.Client, error) {
	s, err := g.conn.NewSession()
	if err != nil {
		return nil, err
	}
	w, _ := s.StdinPipe()
	r, _ := s.StdoutPipe()
	if err := s.RequestSubsystem("sftp"); err != nil {
		s.Close()
		return nil, err
	}
	c, err := sftp.NewClientPipe(r, sessCloser{w, s})
	if err != nil {
		s.Close()
	}
	return c, err
}

func (g *splitRig) channels(ctx context.Context) (*sftp.Client, error) {
	g.asked.Add(1)
	type res struct {
		c   *sftp.Client
		err error
	}
	ch := make(chan res, 1)
	go func() { c, err := g.open(); ch <- res{c, err} }()
	select {
	case r := <-ch:
		if r.err == nil {
			g.mu.Lock()
			g.extra = append(g.extra, r.c)
			g.mu.Unlock()
		}
		return r.c, r.err
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.c != nil {
				r.c.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

func bigSource(t *testing.T, size int) (string, []byte) {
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

func splitPlan(t *testing.T, g *splitRig, src string, withChannels bool) *Plan {
	t.Helper()
	p, err := PlanUpload(context.Background(), g.c, []string{src}, "/home")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if withChannels {
		p.Channels = g.channels
	}
	return p
}

// needSplit skips a test that needs an upload to split: safeRealDir refuses
// folders Go reports as 0777 on Windows, so the test server never gets a split
// there (the one-channel fallback is the right behaviour).
func needSplit(t *testing.T) {
	t.Helper()
	if !posixModes {
		t.Skip("no POSIX modes: safeRealDir refuses the folders, so the upload does not split")
	}
}

func TestSplitUploadIsByteIdenticalWithModeAndTimes(t *testing.T) {
	needSplit(t)
	defer SetSplitMinForTest(1 << 20)()
	g := newSplitRig(t)
	src, want := bigSource(t, 3<<20+12345)
	mt := time.Date(2021, 5, 6, 7, 8, 9, 0, time.UTC)
	os.Chtimes(src, mt, mt)
	p := splitPlan(t, g, src, true)
	var prog []int64
	var pm sync.Mutex
	r := p.Run(context.Background(), g.c, false, func(_ string, done, _ int64) { pm.Lock(); prog = append(prog, done); pm.Unlock() })
	if r.Copied != 1 || r.Errors.Count != 0 || r.Fatal != nil || r.Bytes != int64(len(want)) {
		t.Fatalf("%+v", r)
	}
	if n := g.asked.Load(); n != splitWorkers-1 {
		t.Fatalf("extra channels asked %d, want %d", n, splitWorkers-1)
	}
	dst := filepath.Join(g.root, "home", "big.bin")
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
	if fi, _ := os.Stat(dst); (posixModes && fi.Mode().Perm() != 0o640) || !fi.ModTime().Equal(mt) {
		t.Fatalf("mode %v mtime %v", fi.Mode(), fi.ModTime())
	}
	noParts(t, filepath.Join(g.root, "home"))
	for i := 1; i < len(prog); i++ {
		if prog[i] < prog[i-1] {
			t.Fatalf("progress went back: %v", prog)
		}
	}
	if prog[len(prog)-1] != int64(len(want)) {
		t.Fatalf("progress ends at %d, want %d", prog[len(prog)-1], len(want))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.extra { // closed when the file ended
		if _, err := c.Stat("/home"); err == nil {
			t.Fatal("an extra channel is still open")
		}
	}
}

func TestSplitBelowThresholdUsesOneChannel(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	g := newSplitRig(t)
	src, want := bigSource(t, 1<<20-1)
	p := splitPlan(t, g, src, true)
	if r := p.Run(context.Background(), g.c, false, nil); r.Copied != 1 || r.Errors.Count != 0 {
		t.Fatalf("%+v", r)
	}
	if g.asked.Load() != 0 {
		t.Fatal("a file below the threshold asked for extra channels")
	}
	if got, _ := os.ReadFile(filepath.Join(g.root, "home", "big.bin")); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
}

func TestSplitWithoutChannelsStaysOnOne(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	g := newSplitRig(t)
	src, want := bigSource(t, 2<<20)
	p := splitPlan(t, g, src, false)
	if r := p.Run(context.Background(), g.c, false, nil); r.Copied != 1 || r.Errors.Count != 0 {
		t.Fatalf("%+v", r)
	}
	if got, _ := os.ReadFile(filepath.Join(g.root, "home", "big.bin")); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
}

// The destination appears only after every range is in, and an existing one
// is replaced only then (and only when overwrite was chosen).
func TestSplitCommitsOnlyAfterEveryRange(t *testing.T) {
	needSplit(t)
	defer SetSplitMinForTest(1 << 20)()
	g := newSplitRig(t)
	src, want := bigSource(t, 2<<20)
	dst := filepath.Join(g.root, "home", "big.bin")
	os.WriteFile(dst, []byte("old"), 0o644)
	p := splitPlan(t, g, src, true)
	gate := make(chan struct{})
	g.srv.GateSFTP(gate)
	done := make(chan Result, 1)
	go func() { done <- p.Run(context.Background(), g.c, true, nil) }()
	// let a few writes through, then look while the rest are held
	for range 3 {
		gate <- struct{}{}
	}
	time.Sleep(200 * time.Millisecond)
	if got, _ := os.ReadFile(dst); string(got) != "old" {
		t.Fatalf("destination changed before the last range finished: %d bytes", len(got))
	}
	close(gate)
	if r := <-done; r.Copied != 1 || r.Errors.Count != 0 {
		t.Fatalf("%+v", r)
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
	noParts(t, filepath.Join(g.root, "home"))
}

func TestSplitExistingDestinationNotReplacedWithoutOverwrite(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	g := newSplitRig(t)
	src, _ := bigSource(t, 2<<20)
	dst := filepath.Join(g.root, "home", "big.bin")
	os.WriteFile(dst, []byte("old"), 0o644)
	p := splitPlan(t, g, src, true)
	r := p.Run(context.Background(), g.c, false, nil)
	if r.Skipped != 1 || r.Copied != 0 || g.asked.Load() != 0 {
		t.Fatalf("%+v asked %d", r, g.asked.Load())
	}
	if got, _ := os.ReadFile(dst); string(got) != "old" {
		t.Fatal("destination replaced")
	}
}

// A range that fails fails the file: no destination, no part file, no staging folder.
func TestSplitFailedRangeLeavesNothing(t *testing.T) {
	needSplit(t)
	defer SetSplitMinForTest(1 << 20)()
	g := newSplitRig(t)
	src, _ := bigSource(t, 3<<20)
	p := splitPlan(t, g, src, true)
	gate := make(chan struct{})
	g.srv.GateSFTP(gate)
	done := make(chan Result, 1)
	go func() { done <- p.Run(context.Background(), g.c, false, nil) }()
	deadline := time.Now().Add(5 * time.Second)
	for g.asked.Load() < splitWorkers-1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // the extras are open and writing, held by the gate
	g.mu.Lock()
	g.extra[0].Close() // one range's channel dies
	g.mu.Unlock()
	close(gate)
	r := <-done
	if r.Copied != 0 || (r.Errors.Count == 0 && r.Fatal == nil) {
		t.Fatalf("a file with a dead range was counted: %+v", r)
	}
	home := filepath.Join(g.root, "home")
	if _, err := os.Lstat(filepath.Join(home, "big.bin")); err == nil {
		t.Fatal("destination exists")
	}
	if ents, _ := os.ReadDir(home); len(ents) != 0 {
		t.Fatalf("leftovers in home: %v", ents)
	}
}

// A server that refuses extra channels still completes the file on the channels it has.
func TestSplitRefusedChannelsFallBack(t *testing.T) {
	needSplit(t)
	defer SetSplitMinForTest(1 << 20)()
	for _, allow := range []int{0, 1} {
		g := newSplitRig(t)
		g.srv.RefuseSFTPAfter(allow)
		src, want := bigSource(t, 3<<20+7)
		p := splitPlan(t, g, src, true)
		if r := p.Run(context.Background(), g.c, false, nil); r.Copied != 1 || r.Errors.Count != 0 || r.Fatal != nil {
			t.Fatalf("allow %d: %+v", allow, r)
		}
		if got, _ := os.ReadFile(filepath.Join(g.root, "home", "big.bin")); !bytes.Equal(got, want) {
			t.Fatalf("allow %d: content differs", allow)
		}
		if g.asked.Load() != splitWorkers-1 {
			t.Fatalf("allow %d: asked %d", allow, g.asked.Load())
		}
	}
}

// Opens that never answer neither fail the file nor hold it up once its
// ranges are done.
func TestSplitStalledOpensDoNotHoldTheFile(t *testing.T) {
	needSplit(t)
	defer SetSplitMinForTest(1 << 20)()
	g := newSplitRig(t)
	g.srv.StallSFTPAfter(0)
	src, want := bigSource(t, 3<<20)
	p := splitPlan(t, g, src, true)
	start := time.Now()
	if r := p.Run(context.Background(), g.c, false, nil); r.Copied != 1 || r.Errors.Count != 0 || r.Fatal != nil {
		t.Fatalf("%+v", r)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("took %v", el)
	}
	if got, _ := os.ReadFile(filepath.Join(g.root, "home", "big.bin")); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
}

// Only one split file runs at a time per transfer: the second waits for the
// first's slot, so no more than splitWorkers-1 extra channels are ever open.
func TestSplitOneFileAtATime(t *testing.T) {
	needSplit(t)
	defer SetSplitMinForTest(1 << 20)()
	g := newSplitRig(t)
	dir := t.TempDir()
	want := map[string][]byte{}
	for _, n := range []string{"a", "b", "c"} {
		b := make([]byte, 2<<20)
		rand.Read(b)
		os.WriteFile(filepath.Join(dir, n), b, 0o644)
		want[n] = b
	}
	var open, peak atomic.Int32
	p, err := PlanUpload(context.Background(), g.c, []string{dir}, "/home")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.Channels = func(ctx context.Context) (*sftp.Client, error) {
		cl, err := g.channels(ctx)
		if err != nil {
			return nil, err
		}
		if n := open.Add(1); n > peak.Load() {
			peak.Store(n)
		}
		go func() { cl.Wait(); open.Add(-1) }()
		return cl, nil
	}
	r := p.Run(context.Background(), g.c, false, nil)
	if r.Copied != 3 || r.Errors.Count != 0 {
		t.Fatalf("%+v", r)
	}
	if g.asked.Load() != 3*(splitWorkers-1) {
		t.Fatalf("asked %d", g.asked.Load())
	}
	if peak.Load() > splitWorkers-1 {
		t.Fatalf("%d extra channels open at once, want at most %d", peak.Load(), splitWorkers-1)
	}
	for n, b := range want {
		if got, _ := os.ReadFile(filepath.Join(g.root, "home", filepath.Base(dir), n)); !bytes.Equal(got, b) {
			t.Fatalf("%s differs", n)
		}
	}
}

// A server that refuses folders gets the part file beside the destination, in
// a folder others may write: reopening it by path on another channel could
// follow a link swapped in, so that file is sent on the one handle.
func TestSplitNotWhenThePartFileIsExposed(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	g := newSplitRig(t)
	g.srv.DenySFTP("Mkdir")
	src, want := bigSource(t, 3<<20)
	p := splitPlan(t, g, src, true)
	if r := p.Run(context.Background(), g.c, false, nil); r.Copied != 1 || r.Errors.Count != 0 || r.Fatal != nil {
		t.Fatalf("%+v", r)
	}
	if got, _ := os.ReadFile(filepath.Join(g.root, "home", "big.bin")); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
	if n := g.asked.Load(); n != 0 {
		t.Fatalf("asked for %d extra channels with the part file exposed", n)
	}
}

// A source that grows while it is sent must not be committed cut short.
func TestSplitSourceGrowingFailsTheFile(t *testing.T) {
	needSplit(t)
	defer SetSplitMinForTest(1 << 20)()
	g := newSplitRig(t)
	src, _ := bigSource(t, 2<<20)
	p := splitPlan(t, g, src, true)
	gate := make(chan struct{})
	g.srv.GateSFTP(gate)
	done := make(chan Result, 1)
	go func() { done <- p.Run(context.Background(), g.c, false, nil) }()
	for range 3 {
		gate <- struct{}{}
	}
	f, err := os.OpenFile(src, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("appended after the plan")
	f.Close()
	close(gate)
	r := <-done
	if r.Copied != 0 || r.Errors.Count != 1 {
		t.Fatalf("a grown source was committed or not reported: %+v", r)
	}
	home := filepath.Join(g.root, "home")
	if ents, _ := os.ReadDir(home); len(ents) != 0 {
		t.Fatalf("left in home: %v", ents)
	}
}

// Range workers reopen the part file by path, so every folder above it must be
// out of reach of other users: not group/other writable unless sticky.
func TestSplitOnlyWhenNoOneCanRedirectThePartPath(t *testing.T) {
	if !posixModes {
		t.Skip("POSIX modes")
	}
	defer SetSplitMinForTest(1 << 20)()
	for _, tc := range []struct {
		name  string
		mode  os.FileMode
		split bool
	}{
		{"group-writable, no sticky bit", 0o775, false},
		{"world-writable, no sticky bit", 0o777, false},
		{"sticky world-writable", 0o777 | os.ModeSticky, true},
		{"plain 0755", 0o755, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newSplitRig(t)
			dir := filepath.Join(g.root, "home", "dest")
			os.MkdirAll(dir, 0o755)
			if err := os.Chmod(dir, tc.mode); err != nil {
				t.Fatal(err)
			}
			src, want := bigSource(t, 3<<20)
			p, err := PlanUpload(context.Background(), g.c, []string{src}, "/home/dest")
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			p.Channels = g.channels
			if r := p.Run(context.Background(), g.c, false, nil); r.Copied != 1 || r.Errors.Count != 0 {
				t.Fatalf("%+v", r)
			}
			if got := g.asked.Load() > 0; got != tc.split {
				t.Fatalf("split = %v (asked %d), want %v", got, g.asked.Load(), tc.split)
			}
			if got, _ := os.ReadFile(filepath.Join(dir, "big.bin")); !bytes.Equal(got, want) {
				t.Fatal("content differs")
			}
		})
	}
}

// A folder above the part file owned by someone else (not root) is just as
// redirectable: the test server's folders are ours, so ask as another uid.
func TestSafeRealDirNeedsOwnerOrRoot(t *testing.T) {
	if !posixModes {
		t.Skip("POSIX modes")
	}
	g := newSplitRig(t)
	dir := filepath.Join(g.root, "home", "d")
	os.MkdirAll(dir, 0o755)
	fi, _ := os.Stat(dir)
	uid := fileUID(t, fi)
	if real, ok := safeRealDir(g.c, "/home/d", uid); !ok || real != "/home/d" {
		t.Fatalf("own folders: %q %v", real, ok)
	}
	if _, ok := safeRealDir(g.c, "/home/d", uid+1); ok {
		t.Fatal("folders of another user passed")
	}
	if _, ok := safeRealDir(g.c, "/home/missing", uid); ok {
		t.Fatal("a missing folder passed")
	}
}

// A file that will not split never touches the transfer's split slot, and one
// that will waits for it. The slot is taken by hand, so nothing races.
func TestSplitSlotOnlyForFilesThatSplit(t *testing.T) {
	needSplit(t) // the "extras free" case waits for the slot only when the file splits
	defer SetSplitMinForTest(1 << 20)()
	for _, tc := range []struct {
		name   string
		extras func() int
		noDirs bool // the server refuses Mkdir: the part file is exposed, no split
		waits  bool
	}{{"no extras free", func() int { return 0 }, false, false}, {"server refuses Mkdir", func() int { return 1 }, true, false}, {"extras free", func() int { return 1 }, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			g := newSplitRig(t)
			src, want := bigSource(t, 2<<20)
			p := splitPlan(t, g, src, true)
			p.Extras = tc.extras
			if tc.noDirs {
				g.srv.DenySFTP("Mkdir")
			}
			split := make(chan struct{}, 1)
			split <- struct{}{} // another split file holds it
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			_, err := p.upload(ctx, g.c, p.items[0], false, false, split, func(int64) {})
			if tc.waits {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("a splitting file did not wait for the slot: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("a declined split waited for the slot: %v", err)
			}
			if got, _ := os.ReadFile(filepath.Join(g.root, "home", "big.bin")); !bytes.Equal(got, want) {
				t.Fatal("content differs")
			}
			if g.asked.Load() != 0 {
				t.Fatal("a declined split asked for extra channels")
			}
		})
	}
}
