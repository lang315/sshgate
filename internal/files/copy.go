package files

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pkg/sftp"
)

// Result is what a Run did. Errors starts with the plan's own errors.
type Result struct {
	Copied, Skipped, Deleted int
	Bytes                    int64
	Errors                   Errors
	Cancelled                bool
	Fatal                    error     // ended the job early (connection lost, disk full)
	Refused                  []Refusal // first MaxErrors
	RefusedCount             int
}

// Refusal is a downloaded file Check refused, with its hit kinds.
type Refusal struct {
	Path  string         `json:"path"`
	Kinds map[string]int `json:"kinds"`
}

type refusedError struct{ kinds map[string]int }

func (e *refusedError) Error() string { return "holds a secret; not saved" }

// Progress reports bytes done of the plan's total, with the current file.
// For an upload, pkg/sftp's concurrent writer calls it from a goroutine
// other than the one that called Run; a caller must be goroutine-safe.
type Progress func(file string, done, total int64)

var (
	errSymlinkDest   = errors.New("destination is a symlink; not written through")
	errAppeared      = errors.New("destination appeared after the plan; not replaced")
	errNoReplace     = errors.New("the server cannot replace files (no posix-rename)")
	errParentMissing = errors.New("the containing folder could not be created")
	errDirReplaced   = errors.New("a folder was replaced before it could be made private")
)

func hasPosixRename(c *sftp.Client) bool {
	_, ok := c.HasExtension("posix-rename@openssh.com")
	return ok
}

// Run carries out the plan once. overwrite applies to files that existed at
// plan time; nothing else is ever replaced.
func (p *Plan) Run(ctx context.Context, c *sftp.Client, overwrite bool, progress Progress) Result {
	r := Result{Errors: p.Errors}
	if progress == nil {
		progress = func(string, int64, int64) {}
	}
	if p.Op == OpDelete {
		p.runDelete(ctx, c, &r)
	} else {
		p.runCopy(ctx, c, overwrite, progress, &r)
	}
	r.Cancelled = ctx.Err() != nil
	return r
}

// fileWorkers is how many files of one transfer are in flight at once.
const fileWorkers = 32 // 100 small files at 100 ms RTT: 4 → 3.9, 8 → 6.3, 16 → 8.8, 32 → 11.7, 64 → 12.9 files/s

// dirState tells the items under a folder when it is ready: done is closed
// once the folder is made (made: by this run, so private until the end) or
// has failed. failed and made are written before done closes and read only
// after it.
type dirState struct {
	done   chan struct{}
	failed bool
	made   bool
}

// outcome is what became of one plan item; the run folds them in item order,
// so results do not depend on which worker finished first.
type outcome struct {
	set     bool // decided; an item never decided ends the fold
	skipped bool
	file    bool // a file that was copied or tried
	n       int64
	err     error
	fatal   bool
	aborted bool // cut short by a cancel; the serial loop would not have recorded it
}

func (p *Plan) runCopy(ctx context.Context, c *sftp.Client, overwrite bool, progress Progress, r *Result) {
	// sem bounds every in-flight worker: files, folders being made, and the
	// final folder modes.
	sem := make(chan struct{}, fileWorkers)
	// split lets one split file at a time use the extra channels.
	split := make(chan struct{}, 1)
	created := make([]bool, len(p.items)) // folders this run made; their final mode is set last
	dirs := map[string]*dirState{}        // by path; read only by the dispatching goroutine
	// A no-replace server would fail every conflicting upload at commit time
	// anyway; check once so those files are never sent just to fail.
	noReplace := p.Op == OpUpload && overwrite && !hasPosixRename(c)
	defer func() {
		// Deepest first, so a restrictive mode on a folder never blocks its
		// children; the folders of one depth are independent, so each level
		// runs in parallel. Every worker is done by now (wg.Wait below), so
		// no file is still being written into any of them.
		levels := map[int][]item{}
		deepest := 0
		for i, it := range p.items {
			if created[i] {
				d := strings.Count(it.rel, "/")
				levels[d] = append(levels[d], it)
				deepest = max(deepest, d)
			}
		}
		for d := deepest; d >= 0; d-- {
			var lw sync.WaitGroup
			for _, it := range levels[d] {
				sem <- struct{}{}
				lw.Add(1)
				go func() {
					defer lw.Done()
					defer func() { <-sem }()
					p.setDirMode(c, it)
				}()
			}
			lw.Wait()
		}
	}()
	// A fatal error cancels the siblings in flight through wctx.
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex // keeps progress totals in step with the callbacks
	var total int64
	out := make([]outcome, len(p.items))
	var wg sync.WaitGroup
	// every worker is done before the deferred folder modes run
	defer wg.Wait()
	// waitParent blocks until the item's folder is made or has failed, and
	// reports the outcome that ends the item early, if any: a cancel, or a
	// folder that could not be made.
	waitParent := func(parent *dirState) (outcome, bool) {
		if parent != nil {
			select {
			case <-parent.done:
			case <-wctx.Done():
			}
		}
		switch {
		case wctx.Err() != nil:
			return outcome{set: true, aborted: true}, true
		case parent != nil && parent.failed:
			return outcome{set: true, err: errParentMissing}, true
		}
		return outcome{}, false
	}
dispatch:
	for i, it := range p.items {
		if wctx.Err() != nil {
			break
		}
		o := &out[i]
		parent := dirs[path.Dir(it.rel)]
		if it.dir {
			st := &dirState{done: make(chan struct{})}
			dirs[it.rel] = st
			if it.exists {
				o.set = true
				close(st.done)
				continue
			}
			select {
			case sem <- struct{}{}:
			case <-wctx.Done():
				break dispatch
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				defer close(st.done)
				if early, stop := waitParent(parent); stop {
					*o, st.failed = early, true
					return
				}
				if err := p.mkdir(c, it.rel); err != nil {
					*o = outcome{set: true, err: err}
					st.failed = true
					// as for files: a mkdir the cancel's force-close cut short is
					// aborted, not a lost connection
					switch {
					case ctx.Err() != nil:
						o.aborted = true
					case isFatal(err):
						o.fatal = true
						cancel()
					case wctx.Err() != nil:
						o.aborted = true
					}
					return
				}
				*o = outcome{set: true}
				st.made = true
				created[i] = true
			}()
			continue
		}
		if it.exists {
			if !overwrite {
				*o = outcome{set: true, skipped: true}
				continue
			}
			if noReplace {
				*o = outcome{set: true, err: errNoReplace}
				continue
			}
		}
		select {
		case sem <- struct{}{}:
		case <-wctx.Done():
			break dispatch
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if early, stop := waitParent(parent); stop {
				*o = early
				return
			}
			inPrivate := parent != nil && parent.made
			var last int64 // this file's bytes so far; callbacks may arrive out of order
			prog := func(n int64) {
				mu.Lock()
				defer mu.Unlock()
				if n > last {
					total += n - last
					last = n
					progress(it.rel, total, p.Bytes)
				}
			}
			var n int64
			var err error
			if p.Op == OpDownload {
				n, err = p.download(wctx, c, it, overwrite && it.exists, split, prog)
			} else {
				n, err = p.upload(wctx, c, it, overwrite && it.exists, inPrivate, split, prog)
			}
			*o = outcome{set: true, file: true, n: n, err: err}
			if err == nil {
				return
			}
			switch {
			case ctx.Err() != nil:
				o.aborted = true
			case isFatal(err):
				o.fatal = true
				cancel()
			case wctx.Err() != nil: // a sibling went fatal; the serial loop never started this file
				o.aborted = true
			}
		}()
	}
	wg.Wait()
	// Items are dispatched in order, so the undecided ones are a tail. Every
	// decided one is folded, even past a fatal or an aborted sibling: a file
	// that committed before the failure must still count (the audit's ground
	// truth). The first fatal in item order is the run's.
	for i, o := range out {
		if !o.set {
			break
		}
		switch {
		case o.aborted:
		case o.skipped:
			r.Skipped++
		case o.fatal:
			if r.Fatal == nil {
				r.Fatal = o.err
			}
		case o.err != nil:
			var re *refusedError
			if errors.As(o.err, &re) {
				r.RefusedCount++
				if len(r.Refused) < MaxErrors {
					r.Refused = append(r.Refused, Refusal{Path: p.items[i].rel, Kinds: re.kinds})
				}
				continue
			}
			r.Errors.Add(p.items[i].rel, o.err)
		case o.file:
			r.Copied++
			r.Bytes += o.n
		}
	}
}

func (p *Plan) mkdir(c *sftp.Client, rel string) error {
	if p.Op == OpDownload {
		return bare(p.local.Mkdir(filepath.FromSlash(rel), 0o700))
	}
	d := path.Join(p.dest, rel)
	if err := c.Mkdir(d); err != nil {
		return err
	}
	return makePrivate(c, d)
}

// makePrivate chmods a folder the run just made to 0700, before anything is
// put in it. A setgid bit it inherited is kept: chmod clears it on Linux,
// and files in a setgid folder must get the folder's group. A folder that
// is no longer a folder (swapped for a link since the mkdir) is refused.
func makePrivate(c *sftp.Client, d string) error {
	fi, err := c.Lstat(d)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errDirReplaced
	}
	return c.Chmod(d, 0o700|fi.Mode()&fs.ModeSetgid)
}

func (p *Plan) setDirMode(c *sftp.Client, it item) {
	if p.Op == OpDownload {
		p.local.Chmod(filepath.FromSlash(it.rel), downloadMode(it.mode))
		p.local.Chtimes(filepath.FromSlash(it.rel), it.mtime, it.mtime)
		return
	}
	d := path.Join(p.dest, it.rel)
	c.Chmod(d, uploadMode(it.mode))
	c.Chtimes(d, it.mtime, it.mtime)
}

// ctxWriter and ctxReader stop a copy at the next chunk once ctx is done,
// and report bytes so far.
type ctxWriter struct {
	ctx  context.Context
	w    io.Writer
	n    int64
	prog func(int64)
}

func (w *ctxWriter) Write(b []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.w.Write(b)
	w.n += int64(n)
	w.prog(w.n)
	return n, err
}

type ctxReader struct {
	ctx  context.Context
	r    io.Reader
	n    int64
	prog func(int64)
}

func (r *ctxReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(b)
	r.n += int64(n)
	r.prog(r.n)
	return n, err
}

func (p *Plan) download(ctx context.Context, c *sftp.Client, it item, replace bool, split chan struct{}, prog func(int64)) (int64, error) {
	dir, name := path.Split(it.rel)
	part := filepath.FromSlash(path.Join(dir, partName(name)))
	final := filepath.FromSlash(it.rel)
	src, err := c.Open(it.src)
	if err != nil {
		return 0, err
	}
	defer src.Close()
	// An AI download (Check set) never splits: its scan wants one pass.
	var orig fs.FileInfo
	real := ""
	// it.size is the planned size: a file that cannot split by it costs no stat.
	if p.Channels != nil && p.Check == nil && it.size >= splitMinSize.Load() && (p.Extras == nil || p.Extras() >= 1) {
		if fi, serr := src.Stat(); serr == nil && fi.Mode().IsRegular() && fi.Size() >= splitMinSize.Load() {
			// Range workers reopen the source by its real path.
			if r, rerr := c.RealPath(it.src); rerr == nil && path.IsAbs(r) {
				orig, real = fi, r
				select {
				case split <- struct{}{}:
					defer func() { <-split }()
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			}
		}
	}
	dst, err := p.local.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, bare(err)
	}
	w := &ctxWriter{ctx: ctx, w: dst, prog: prog}
	if real != "" {
		w.n, err = p.getRanges(ctx, src, orig, real, dst, prog)
		// The ranges stop at the size seen at the start; a source that has
		// changed size since would be committed cut or padded.
		if err == nil {
			if now, serr := src.Stat(); serr != nil || now.Size() != orig.Size() {
				err = errSourceChanged
			}
		}
	} else {
		_, err = src.WriteTo(w)
	}
	if err == nil {
		mode := downloadMode(it.mode)
		if p.NoExec {
			mode = it.mode & 0o644
		}
		err = dst.Chmod(mode)
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = p.local.Chtimes(part, it.mtime, it.mtime)
	}
	if err == nil && p.Check != nil {
		err = p.check(part)
	}
	if err == nil {
		err = commitLocal(p.local, part, final, replace)
	}
	if err != nil {
		p.local.Remove(part)
		var re *refusedError
		if errors.As(err, &re) {
			return w.n, re
		}
		return w.n, bare(err)
	}
	return w.n, nil
}

func (p *Plan) check(part string) error {
	f, err := p.local.Open(part)
	if err != nil {
		return err
	}
	defer f.Close()
	kinds, err := p.Check(f)
	if err != nil {
		return err
	}
	if len(kinds) > 0 {
		return &refusedError{kinds}
	}
	return nil
}

func commitLocal(root *os.Root, part, final string, replace bool) error {
	if fi, err := root.Lstat(final); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return errSymlinkDest
	}
	if replace {
		return root.Rename(part, final)
	}
	if err := root.Link(part, final); err == nil {
		return root.Remove(part)
	}
	// Link failed: either the name exists, or this filesystem has no hard
	// links (exFAT, some network shares). Check, then rename.
	if _, err := root.Lstat(final); err == nil {
		return errAppeared
	}
	return root.Rename(part, final)
}

func (p *Plan) upload(ctx context.Context, c *sftp.Client, it item, replace, inPrivate bool, split chan struct{}, prog func(int64)) (int64, error) {
	final := path.Join(p.dest, it.rel)
	part := path.Join(path.Dir(final), partName(path.Base(final)))
	// it.root.Open follows an in-root symlink; a source swapped for one after
	// the plan must not be read as if it were still the original file.
	lfi, err := it.root.Lstat(it.src)
	if err != nil {
		return 0, bare(err)
	}
	if !lfi.Mode().IsRegular() {
		return 0, errNotRegular
	}
	src, err := it.root.Open(it.src)
	if err != nil {
		return 0, bare(err)
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(lfi, st) {
		return 0, errNotRegular
	}
	splitting := p.Channels != nil && st.Size() >= splitMinSize.Load() && (p.Extras == nil || p.Extras() >= 1)
	// pkg/sftp v1.13.11 has no create-with-attributes open: the server creates
	// the part file at its own default mode, and a chmod cannot revoke an fd
	// another user opens before it. So the part file is created only inside
	// a 0700 folder: one this run made (inPrivate), else a staging folder
	// of the part file's name beside final, so the commit's link or rename
	// never crosses a filesystem.
	// ponytail: one staging folder per top-level file (3 round trips); share
	// one per parent if many top-level files measurably hurt.
	exposed := false
	if !inPrivate {
		stage := part
		if err := c.Mkdir(stage); err != nil {
			// A server that refuses folders (sftp-server -P mkdir, an
			// upload-only account) gets the part file beside final as before,
			// at the server's default mode until the chmod below.
			exposed = true
		} else {
			defer c.RemoveDirectory(stage)
			if err := makePrivate(c, stage); err != nil {
				return 0, err
			}
			part = path.Join(stage, "data")
		}
	}
	dst, err := c.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return 0, err
	}
	if exposed {
		if err := dst.Chmod(0o600); err != nil {
			dst.Close()
			c.Remove(part)
			return 0, err
		}
	}
	var sent int64
	// Range workers reopen the part file by its real path; see safeRealDir.
	splitPart := ""
	if splitting && !exposed {
		if fi, serr := dst.Stat(); serr == nil {
			if fst, ok := fi.Sys().(*sftp.FileStat); ok {
				if real, ok := safeRealDir(c, path.Dir(part), fst.UID); ok {
					splitPart = path.Join(real, path.Base(part))
				}
			}
		}
	}
	if splitPart != "" {
		// The next file that splits waits for the transfer's one split slot
		// (a pool slot is held meanwhile); a file that does not split never does.
		select {
		case split <- struct{}{}:
			defer func() { <-split }()
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if err != nil {
		// cancelled while waiting for the split slot
	} else if splitPart != "" {
		sent, err = p.putRanges(ctx, dst, splitPart, src, st.Size(), prog)
		// The ranges stop at the size seen at the start; a source that has
		// grown since would be committed without its tail.
		if err == nil {
			if now, serr := src.Stat(); serr != nil || now.Size() != st.Size() {
				err = errSourceChanged
			}
		}
	} else {
		r := &ctxReader{ctx: ctx, r: src, prog: prog}
		_, err = dst.ReadFromWithConcurrency(r, 64)
		sent = r.n
	}
	if err == nil {
		err = dst.Chmod(uploadMode(it.mode))
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = c.Chtimes(part, it.mtime, it.mtime) // by path: pkg/sftp has no File.Chtimes; part is ours (O_EXCL)
	}
	if err == nil {
		err = commitRemote(c, part, final, replace)
	}
	if err != nil {
		c.Remove(part)
		return sent, bare(err)
	}
	return sent, nil
}

func commitRemote(c *sftp.Client, part, final string, replace bool) error {
	if fi, err := c.Lstat(final); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return errSymlinkDest
	}
	if replace {
		if _, ok := c.HasExtension("posix-rename@openssh.com"); !ok {
			return errNoReplace
		}
		return c.PosixRename(part, final)
	}
	if err := c.Link(part, final); err == nil {
		return c.Remove(part)
	}
	if _, err := c.Lstat(final); err == nil {
		return errAppeared
	}
	return c.Rename(part, final) // plain SFTP rename never replaces on OpenSSH
}

func (p *Plan) runDelete(ctx context.Context, c *sftp.Client, r *Result) {
	for _, it := range p.items {
		if ctx.Err() != nil {
			return
		}
		var err error
		if it.dir {
			err = c.RemoveDirectory(it.rel)
		} else {
			err = c.Remove(it.rel) // a symlink goes as the link itself
		}
		if err != nil {
			if isFatal(err) {
				r.Fatal = err
				return
			}
			r.Errors.Add(it.rel, err)
			continue
		}
		r.Deleted++
	}
}
