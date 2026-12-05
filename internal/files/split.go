package files

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pkg/sftp"
)

// A file of splitMin bytes or more is sent as splitWorkers byte ranges over
// as many SFTP channels (the transfer's own plus extra ones from
// Plan.Channels). One number each, no user knob.
const (
	// 64 MiB job upload to OpenSSH, MiB/s at 20/100/200 ms RTT: N=1 61.7/13.3/6.7, 2 78.5/17.1/8.5, 3 94.7/19.2/10.2, 4 100.1/21.8/11.3, 6 111.4/24.2/12.6, 8 111.8/25.2/13.1 (before the path check below)
	splitWorkers = 4
	// N=4 vs 1, MiB/s at 20/100/200 ms: 16 MiB 27.1/6.1/3.1 vs 29.4/7.0/3.6; 32 MiB 53.8/11.1/5.7 vs 48.0/10.4/5.1; 64 MiB 87.0/19.6/9.9 vs 59.6/12.9/6.6
	splitMin = 64 << 20
)

// splitMinSize and splitCount are the constants as vars, so a test can split
// a small file or try another count.
var splitMinSize, splitCount atomic.Int64

func init() { splitMinSize.Store(splitMin); splitCount.Store(splitWorkers) }

// The two are atomics only as a race guard: a stalled transfer of an earlier
// test may still read them when the next test sets them. Only tests and the
// benchmark set them.

// SetSplitMinForTest changes the split threshold and returns the undo. Tests only.
func SetSplitMinForTest(n int64) (restore func()) { return SetSplitForTest(n, int(splitCount.Load())) }

// SetSplitForTest changes the threshold and the channel count and returns the
// undo. Only the OpenSSH benchmark changes the count (to choose it); every
// other test keeps the default.
func SetSplitForTest(minSize int64, workers int) (restore func()) {
	oldMin, oldN := splitMinSize.Swap(minSize), splitCount.Swap(int64(workers))
	return func() { splitMinSize.Store(oldMin); splitCount.Store(oldN) }
}

// safeRealDir returns the real path of dir when no other user can redirect a
// path below it. Range workers reopen the part file by path, because SFTP
// handles do not cross channels, so whoever can rename a folder above it could
// swap in a folder of their own whose part file is a symlink. Every folder
// from "/" down must be a real folder (Lstat), owned by uid (the owner of the
// part file just made) or root, and either closed to group and other writes
// or sticky. Any doubt, any error: false, and the file goes on one handle.
func safeRealDir(c *sftp.Client, dir string, uid uint32) (string, bool) {
	real, err := c.RealPath(dir)
	if err != nil || !path.IsAbs(real) {
		return "", false
	}
	prefixes := []string{"/"}
	cur := "/"
	for _, el := range strings.Split(strings.Trim(real, "/"), "/") {
		if el != "" {
			cur = path.Join(cur, el)
			prefixes = append(prefixes, cur)
		}
	}
	// The folders are asked at once: one round trip, not one per level.
	infos := make([]fs.FileInfo, len(prefixes))
	errs := make([]error, len(prefixes))
	var wg sync.WaitGroup
	for i, pre := range prefixes {
		wg.Add(1)
		go func() { defer wg.Done(); infos[i], errs[i] = c.Lstat(pre) }()
	}
	wg.Wait()
	for i, fi := range infos {
		if errs[i] != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return "", false
		}
		st, ok := fi.Sys().(*sftp.FileStat)
		if !ok || (st.UID != uid && st.UID != 0) {
			return "", false
		}
		if fi.Mode().Perm()&0o022 != 0 && fi.Mode()&fs.ModeSticky == 0 {
			return "", false
		}
	}
	return real, true
}

var errSourceChanged = errors.New("the source changed while it was being sent")

// rangeReader reads one byte range of the source, stops at the next chunk
// once ctx is done, and adds what it read to the file's one running total.
type rangeReader struct {
	ctx   context.Context
	r     io.Reader
	total *atomic.Int64
	prog  func(int64)
}

func (r *rangeReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(b)
	if n > 0 {
		r.prog(r.total.Add(int64(n)))
	}
	return n, err
}

// putRanges writes size bytes of src into part (created by the caller, whose
// open handle is dst) as splitWorkers ranges. dst, on the transfer's own
// channel c, is the first range worker; the others open part without create
// or truncate, each on an extra channel from p.Channels. A range is claimed
// by whichever worker is free, so a channel that cannot be had just leaves
// its ranges to the workers there are, at least dst. Every worker has
// stopped and every extra channel is closed when it returns; the caller
// does mode, times and commit once, after a nil return. It reports the
// bytes sent.
func (p *Plan) putRanges(ctx context.Context, dst *sftp.File, part string, src io.ReaderAt, size int64, prog func(int64)) (int64, error) {
	count := splitCount.Load()
	sctx, stop := context.WithCancel(ctx)
	defer stop()
	// octx ends the opening of extra channels once every range is claimed;
	// a channel already open keeps working on its range.
	octx, noMore := context.WithCancel(sctx)
	defer noMore()
	var next, sent atomic.Int64
	var mu sync.Mutex
	var first error
	fail := func(err error) {
		mu.Lock()
		if first == nil {
			first = err
		}
		mu.Unlock()
		stop()
	}
	work := func(f *sftp.File) {
		for {
			i := next.Add(1) - 1
			if i >= count || sctx.Err() != nil {
				return
			}
			off, end := size*i/count, size*(i+1)/count
			if _, err := f.Seek(off, io.SeekStart); err != nil {
				fail(err)
				return
			}
			r := &rangeReader{ctx: sctx, r: io.NewSectionReader(src, off, end-off), total: &sent, prog: prog}
			n, err := f.ReadFromWithConcurrency(r, 64)
			if err == nil && n != end-off {
				err = errSourceChanged
			}
			if err != nil {
				fail(err)
				return
			}
		}
	}
	var wg sync.WaitGroup
	for k := int64(1); k < count; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cl, err := p.Channels(octx)
			if err != nil {
				return // refused or too late: the other workers carry on
			}
			defer cl.Close()
			f, err := cl.OpenFile(part, os.O_WRONLY)
			if err != nil {
				return
			}
			work(f)
			if err := f.Close(); err != nil {
				fail(err)
			}
		}()
	}
	work(dst)
	noMore()
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	switch {
	case first != nil:
		return sent.Load(), first
	case sent.Load() != size: // a stop between ranges leaves some unsent
		if err := ctx.Err(); err != nil {
			return sent.Load(), err
		}
		return sent.Load(), errSourceChanged
	}
	return size, nil
}
