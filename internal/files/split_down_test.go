package files

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

// downRig is a split rig whose server holds one big remote file, and a local
// destination folder.
type downRig struct {
	*splitRig
	remote string
	want   []byte
	dest   string
}

func newDownRig(t *testing.T, size int) *downRig {
	t.Helper()
	g := newSplitRig(t)
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i*7 + i>>8)
	}
	rp := filepath.Join(g.root, "home", "big.bin")
	if err := os.WriteFile(rp, b, 0o640); err != nil {
		t.Fatal(err)
	}
	os.Chmod(rp, 0o640)
	return &downRig{splitRig: g, remote: rp, want: b, dest: t.TempDir()}
}

func (d *downRig) plan(t *testing.T, channels bool) *Plan {
	t.Helper()
	p, err := PlanDownload(context.Background(), d.c, []string{"/home/big.bin"}, d.dest)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if channels {
		p.Channels = d.channels
	}
	return p
}

func (d *downRig) nothingLocal(t *testing.T) {
	t.Helper()
	if ents, _ := os.ReadDir(d.dest); len(ents) != 0 {
		t.Fatalf("left in the destination: %v", ents)
	}
}

func TestSplitDownloadIsByteIdenticalWithModeAndTimes(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	d := newDownRig(t, 3<<20+12345)
	mt := time.Date(2021, 5, 6, 7, 8, 9, 0, time.UTC)
	os.Chtimes(d.remote, mt, mt)
	p := d.plan(t, true)
	var prog []int64
	var pm sync.Mutex
	r := p.Run(context.Background(), d.c, false, func(_ string, done, _ int64) { pm.Lock(); prog = append(prog, done); pm.Unlock() })
	if r.Copied != 1 || r.Errors.Count != 0 || r.Fatal != nil || r.Bytes != int64(len(d.want)) {
		t.Fatalf("%+v", r)
	}
	if n := d.asked.Load(); n != splitWorkers-1 {
		t.Fatalf("extra channels asked %d, want %d", n, splitWorkers-1)
	}
	got := filepath.Join(d.dest, "big.bin")
	if b, _ := os.ReadFile(got); !bytes.Equal(b, d.want) {
		t.Fatal("content differs")
	}
	if fi, _ := os.Stat(got); (posixModes && fi.Mode().Perm() != 0o640) || !fi.ModTime().Equal(mt) {
		t.Fatalf("mode %v mtime %v", fi.Mode(), fi.ModTime())
	}
	noParts(t, d.dest)
	for i := 1; i < len(prog); i++ {
		if prog[i] < prog[i-1] {
			t.Fatalf("progress went back: %v", prog)
		}
	}
	if prog[len(prog)-1] != int64(len(d.want)) {
		t.Fatalf("progress ends at %d, want %d", prog[len(prog)-1], len(d.want))
	}
}

func TestSplitDownloadBelowThresholdUsesOneChannel(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	d := newDownRig(t, 1<<20-1)
	p := d.plan(t, true)
	if r := p.Run(context.Background(), d.c, false, nil); r.Copied != 1 || r.Errors.Count != 0 {
		t.Fatalf("%+v", r)
	}
	if d.asked.Load() != 0 {
		t.Fatal("a file below the threshold asked for extra channels")
	}
	if b, _ := os.ReadFile(filepath.Join(d.dest, "big.bin")); !bytes.Equal(b, d.want) {
		t.Fatal("content differs")
	}
}

// An AI download carries Check (the secret scan); it never splits.
func TestSplitDownloadWithCheckStaysOnOne(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	d := newDownRig(t, 3<<20)
	p := d.plan(t, true)
	p.Check = func(io.Reader) (map[string]int, error) { return nil, nil }
	if r := p.Run(context.Background(), d.c, false, nil); r.Copied != 1 || r.Errors.Count != 0 {
		t.Fatalf("%+v", r)
	}
	if d.asked.Load() != 0 {
		t.Fatal("a download with Check asked for extra channels")
	}
	if b, _ := os.ReadFile(filepath.Join(d.dest, "big.bin")); !bytes.Equal(b, d.want) {
		t.Fatal("content differs")
	}
}

// The destination appears only after every range is in, and an existing one is
// replaced only when overwrite was chosen.
func TestSplitDownloadCommitsOnlyAfterEveryRange(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	d := newDownRig(t, 2<<20)
	p := d.plan(t, true)
	gate := make(chan struct{})
	d.srv.GateSFTP(gate)
	done := make(chan Result, 1)
	go func() { done <- p.Run(context.Background(), d.c, false, nil) }()
	for range 3 {
		gate <- struct{}{}
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Lstat(filepath.Join(d.dest, "big.bin")); err == nil {
		t.Fatal("destination appeared before every range finished")
	}
	close(gate)
	if r := <-done; r.Copied != 1 || r.Errors.Count != 0 {
		t.Fatalf("%+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(d.dest, "big.bin")); !bytes.Equal(b, d.want) {
		t.Fatal("content differs")
	}
}

func TestSplitDownloadExistingNotReplacedWithoutOverwrite(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	d := newDownRig(t, 2<<20)
	dst := filepath.Join(d.dest, "big.bin")
	os.WriteFile(dst, []byte("mine"), 0o644)
	p := d.plan(t, true)
	if r := p.Run(context.Background(), d.c, false, nil); r.Copied != 0 {
		t.Fatalf("replaced without overwrite: %+v", r)
	}
	if b, _ := os.ReadFile(dst); string(b) != "mine" {
		t.Fatal("the existing file was replaced")
	}
	noParts(t, d.dest)
	p = d.plan(t, true)
	if r := p.Run(context.Background(), d.c, true, nil); r.Copied != 1 || r.Errors.Count != 0 {
		t.Fatalf("%+v", r)
	}
	if b, _ := os.ReadFile(dst); !bytes.Equal(b, d.want) {
		t.Fatal("overwrite did not replace")
	}
}

func TestSplitDownloadFailedRangeLeavesNothing(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	d := newDownRig(t, 3<<20)
	p := d.plan(t, true)
	gate := make(chan struct{})
	d.srv.GateSFTP(gate)
	done := make(chan Result, 1)
	go func() { done <- p.Run(context.Background(), d.c, false, nil) }()
	deadline := time.Now().Add(5 * time.Second)
	for d.asked.Load() < splitWorkers-1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // the extras are open and reading, held by the gate
	d.mu.Lock()
	d.extra[0].Close()
	d.mu.Unlock()
	close(gate)
	r := <-done
	if r.Copied != 0 || (r.Errors.Count == 0 && r.Fatal == nil) {
		t.Fatalf("a file with a dead range was counted: %+v", r)
	}
	d.nothingLocal(t)
}

func TestSplitDownloadRefusedChannelsFallBack(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	for _, allow := range []int{0, 1} {
		d := newDownRig(t, 3<<20+7)
		d.srv.RefuseSFTPAfter(allow)
		p := d.plan(t, true)
		if r := p.Run(context.Background(), d.c, false, nil); r.Copied != 1 || r.Errors.Count != 0 || r.Fatal != nil {
			t.Fatalf("allow %d: %+v", allow, r)
		}
		if b, _ := os.ReadFile(filepath.Join(d.dest, "big.bin")); !bytes.Equal(b, d.want) {
			t.Fatalf("allow %d: content differs", allow)
		}
	}
}

// The path is swapped for another file of the same size between the first
// open and the extra opens: ranges of two files must never be stitched.
func TestSplitDownloadSwappedSourceFailsTheFile(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	d := newDownRig(t, 3<<20)
	other := filepath.Join(d.root, "home", "other.bin")
	os.WriteFile(other, bytes.Repeat([]byte{9}, len(d.want)), 0o640)
	mt := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	os.Chtimes(other, mt, mt)
	p := d.plan(t, false)
	var once sync.Once
	var renameErr error
	p.Channels = func(ctx context.Context) (*sftp.Client, error) {
		once.Do(func() { renameErr = os.Rename(other, d.remote) })
		return d.channels(ctx)
	}
	r := p.Run(context.Background(), d.c, false, nil)
	if renameErr != nil { // Windows cannot rename over a file the server holds open
		t.Skipf("the source cannot be swapped: %v", renameErr)
	}
	if r.Copied != 0 || r.Errors.Count != 1 {
		t.Fatalf("a swapped source was committed: %+v", r)
	}
	d.nothingLocal(t)
}

// The source grows after the plan: the file fails rather than land cut.
func TestSplitDownloadSourceGrowingFailsTheFile(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	d := newDownRig(t, 2<<20)
	p := d.plan(t, true)
	gate := make(chan struct{})
	d.srv.GateSFTP(gate)
	done := make(chan Result, 1)
	go func() { done <- p.Run(context.Background(), d.c, false, nil) }()
	deadline := time.Now().Add(5 * time.Second)
	for d.asked.Load() < splitWorkers-1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	f, err := os.OpenFile(d.remote, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("appended while it is being read")
	f.Close()
	close(gate)
	r := <-done
	if r.Copied != 0 || r.Errors.Count != 1 {
		t.Fatalf("a grown source was committed or not reported: %+v", r)
	}
	d.nothingLocal(t)
}

// A download takes the transfer's one split slot only when it will split: with
// no extra channel free it must not wait for another file's slot.
func TestSplitDownloadSlotOnlyForFilesThatSplit(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	for _, tc := range []struct {
		name   string
		extras func() int
		waits  bool
	}{{"no extras free", func() int { return 0 }, false}, {"extras free", func() int { return 1 }, true}} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDownRig(t, 2<<20)
			p := d.plan(t, true)
			p.Extras = tc.extras
			split := make(chan struct{}, 1)
			split <- struct{}{} // another split file holds it
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			it := p.items[0]
			_, err := p.download(ctx, d.c, it, false, split, func(int64) {})
			if tc.waits {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("a splitting file did not wait for the slot: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("a declined split waited for the slot: %v", err)
			}
			if got, _ := os.ReadFile(filepath.Join(d.dest, "big.bin")); !bytes.Equal(got, d.want) {
				t.Fatal("content differs")
			}
			if d.asked.Load() != 0 {
				t.Fatal("a declined split asked for extra channels")
			}
		})
	}
}

// A file that cannot split (below the threshold, or no extra channel free) is
// copied exactly as before the split: no stat of the opened file, which would
// cost a round trip per file. A splitting file does stat, which proves the count.
func TestSplitDownloadNoStatForFilesThatWillNotSplit(t *testing.T) {
	defer SetSplitMinForTest(1 << 20)()
	for _, tc := range []struct {
		name   string
		size   int
		extras func() int
		more   bool // more than the one stat of WriteTo
	}{
		{"below threshold", 1<<20 - 1, nil, false},
		{"no extras free", 2 << 20, func() int { return 0 }, false},
		{"splits", 2 << 20, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDownRig(t, tc.size)
			p := d.plan(t, true)
			p.Extras = tc.extras
			base := d.srv.SFTPStats()
			if r := p.Run(context.Background(), d.c, false, nil); r.Copied != 1 || r.Errors.Count != 0 {
				t.Fatalf("%+v", r)
			}
			if got := d.srv.SFTPStats() - base; (got > 1) != tc.more {
				t.Fatalf("%d stat requests during the run, want more than 1: %v", got, tc.more)
			}
		})
	}
}
