package hub

import (
	"context"
	"crypto/rand"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/files"
)

// TestTransferSpeed measures SFTP transfer speed through the hub behind a
// latency relay. Opt-in: SSHGATE_BENCH=1; SSHGATE_BENCH_RTT is a comma-separated
// list of RTTs in ms (default 0,20,100,200).
//
// The small workload is 100 files, not ~500: a serial upload costs about 9
// round trips per file, so 500 files at 200 ms RTT would take about 15 minutes
// per case.
func TestTransferSpeed(t *testing.T) {
	if os.Getenv("SSHGATE_BENCH") == "" {
		t.Skip("set SSHGATE_BENCH=1 to run the transfer speed benchmark")
	}
	rtts := benchRTTs(t)

	// Source data, built once: root/small (100 x 4 KiB over 10 nested folders)
	// and root/large (one 64 MiB random file).
	srcRoot := t.TempDir()
	dir := filepath.Join(srcRoot, "small")
	for i := 0; i < 10; i++ {
		dir = filepath.Join(dir, "d"+strconv.Itoa(i))
		must(t, os.MkdirAll(dir, 0o755))
		for j := 0; j < 10; j++ {
			b := make([]byte, 4<<10)
			_, err := rand.Read(b)
			must(t, err)
			must(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d", j)), b, 0o644))
		}
	}
	// root/flat: 100 x 4 KiB top-level files, uploaded as 100 separate sources
	// into an existing folder (each gets its own staging folder).
	must(t, os.MkdirAll(filepath.Join(srcRoot, "flat"), 0o755))
	var flatNames []string
	for i := 0; i < 100; i++ {
		b := make([]byte, 4<<10)
		_, err := rand.Read(b)
		must(t, err)
		flatNames = append(flatNames, fmt.Sprintf("f%d", i))
		must(t, os.WriteFile(filepath.Join(srcRoot, "flat", flatNames[i]), b, 0o644))
	}
	// root/wide: 100 x 4 KiB files in 25 sibling folders under one top folder,
	// so folder creation can overlap (small is a chain, which cannot).
	for i := 0; i < 25; i++ {
		d := filepath.Join(srcRoot, "wide", "w"+strconv.Itoa(i))
		must(t, os.MkdirAll(d, 0o755))
		for j := 0; j < 4; j++ {
			b := make([]byte, 4<<10)
			_, err := rand.Read(b)
			must(t, err)
			must(t, os.WriteFile(filepath.Join(d, fmt.Sprintf("f%d", j)), b, 0o644))
		}
	}
	must(t, os.MkdirAll(filepath.Join(srcRoot, "large"), 0o755))
	big := make([]byte, 64<<20)
	_, err := rand.Read(big)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(srcRoot, "large", "big.bin"), big, 0o644))
	big = nil
	loads := []struct {
		name  string
		files int
		bytes int64
	}{{"small", 100, 100 * 4 << 10}, {"flat", 100, 100 * 4 << 10}, {"wide", 100, 100 * 4 << 10}, {"large", 1, 64 << 20}}

	n := 0
	for _, path := range []string{"job", "ai"} {
		for _, dirn := range []string{"upload", "download"} {
			for _, ld := range loads {
				if (ld.name == "flat" || ld.name == "wide") && dirn == "download" {
					continue
				}
				for _, rtt := range rtts {
					n++
					name := fmt.Sprintf("%s/%s/%s/%dms", path, dirn, ld.name, rtt.Milliseconds())
					id := "b" + strconv.Itoa(n)
					t.Run(name, func(t *testing.T) {
						fx, proj := aiFiles(t)
						port := latencyRelay(t, fx.srv.Addr(), rtt)
						if err := config.Update(fx.store, fx.h.deps.MasterKey, func(f *config.File) error {
							f.Servers[0].Port = port
							return nil
						}); err != nil {
							t.Fatal(err)
						}
						if err := fx.h.Reload(); err != nil {
							t.Fatal(err)
						}
						home := filepath.Join(fx.root, "home")
						var checkDir string     // where the transferred tree must end up
						var timed func() phases // runs the transfer, returns its timings
						var remoteSrc, localDest string
						if dirn == "upload" {
							must(t, os.MkdirAll(filepath.Join(home, "dst"), 0o755))
							checkDir = filepath.Join(home, "dst")
						} else {
							copyTree(t, filepath.Join(srcRoot, ld.name), filepath.Join(home, "src", ld.name))
							remoteSrc = "/home/src/" + ld.name
							localDest = filepath.Join(proj, "out")
							must(t, os.MkdirAll(localDest, 0o755))
							checkDir = localDest
						}
						var flatSrc, flatLocal []string
						for _, f := range flatNames {
							flatSrc = append(flatSrc, filepath.Join(srcRoot, "flat", f))
							flatLocal = append(flatLocal, "flat/"+f)
						}
						switch path + "/" + dirn {
						case "job/upload":
							srcs := []string{filepath.Join(srcRoot, ld.name)}
							if ld.name == "flat" {
								srcs = flatSrc
							}
							timed = jobRun(t, fx, id, map[string]any{"server": "fs", "op": "upload", "sources": srcs, "dest": "/home/dst"})
						case "job/download":
							timed = jobRun(t, fx, id, map[string]any{"server": "fs", "op": "download", "sources": []string{remoteSrc}, "dest": localDest})
						case "ai/upload":
							locals := []string{ld.name}
							if ld.name == "flat" {
								locals = flatLocal
							}
							timed = aiRun(t, fx, TransferRequest{Client: "bench", Server: "fs", Op: files.OpUpload, Root: srcRoot, Local: locals, Remote: []string{"/home/dst"}, TimeoutSec: 3600})
						case "ai/download":
							timed = aiRun(t, fx, TransferRequest{Client: "bench", Server: "fs", Op: files.OpDownload, Root: proj, Local: []string{"out"}, Remote: []string{remoteSrc}, TimeoutSec: 3600})
						}
						ph := timed()
						secs := ph.total.Seconds()
						gotFiles, gotBytes := treeSize(checkDir)
						if gotFiles != ld.files || gotBytes != ld.bytes {
							t.Fatalf("transferred %d files %d bytes, want %d files %d bytes", gotFiles, gotBytes, ld.files, ld.bytes)
						}
						// One greppable line per case. plan/run: job path only ("-" for ai).
						// total: job = plan+run, ai = Decide to result (dial, SFTP setup, plan
						// walk and run). files/s and MiB/s are computed from total, so job and
						// ai rows compare.
						planS, runS := "-", "-"
						if path == "job" {
							planS, runS = fmt.Sprintf("%.2f", ph.plan.Seconds()), fmt.Sprintf("%.2f", ph.run.Seconds())
						}
						t.Logf("path=%s dir=%s load=%s rtt=%dms files=%d bytes=%d plan=%s run=%s total=%.2f files/s=%.1f MiB/s=%.2f",
							path, dirn, ld.name, rtt.Milliseconds(), gotFiles, gotBytes, planS, runS, secs,
							float64(gotFiles)/secs, float64(gotBytes)/(1<<20)/secs)
					})
				}
			}
		}
	}
}

// phases are the timings of one transfer. plan and run are set for the job path
// only (job: files.plan sent to files.planned, then files.run sent to
// files.done). total is plan+run for a job; for the AI path it is Decide to the
// result, which includes dial, SFTP setup and the plan walk inside
// Hub.Transfer, so the AI plan/run split is not measurable without product
// changes.
type phases struct{ plan, run, total time.Duration }

// jobRun sends files.plan now and returns a func that waits for files.planned
// (timing plan), runs the job and waits for files.done (timing run).
func jobRun(t *testing.T, fx filesFixture, id string, params map[string]any) func() phases {
	params["id"] = id
	planStart := time.Now()
	if err := fx.c.Call(context.Background(), "files.plan", params, nil); err != nil {
		t.Fatal(err)
	}
	return func() phases {
		// planning stats every remote path: slow at high RTT; a failed plan sends files.done only
		waitNoteFor(t, fx.notes, "files.planned", id, time.Hour, true)
		plan := time.Since(planStart)
		runStart := time.Now()
		if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": id, "conflict": "skip"}, nil); err != nil {
			t.Fatal(err)
		}
		d := waitNoteFor(t, fx.notes, "files.done", id, time.Hour, false) // waitNote's 10 s is too short at 200 ms RTT
		run := time.Since(runStart)
		if d["cancelled"] != false || d["errorCount"] != float64(0) {
			t.Fatalf("done %v", d)
		}
		return phases{plan, run, plan + run}
	}
}

// aiRun starts Hub.Transfer, waits for its pending request, and returns a func
// that approves it (the timer starts there) and waits for the result.
func aiRun(t *testing.T, fx filesFixture, r TransferRequest) func() phases {
	type res struct {
		r   TransferResponse
		err error
	}
	c := make(chan res, 1)
	go func() { r, err := fx.h.Transfer(context.Background(), r); c <- res{r, err} }()
	waitPending(t, fx.h.Broker(), 1)
	return func() phases {
		start := time.Now()
		fx.h.Broker().Decide(fx.h.Broker().Pending()[0].ID, broker.Decision{Outcome: broker.Allowed})
		got := <-c
		el := time.Since(start)
		if got.err != nil || got.r.RefusedCount != 0 {
			t.Fatalf("transfer %+v err %v", got.r, got.err)
		}
		return phases{total: el}
	}
}

func treeSize(dir string) (n int, bytes int64) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			n++
			if fi, err := d.Info(); err == nil {
				bytes += fi.Size()
			}
		}
		return nil
	})
	return
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// benchRTTs reads SSHGATE_BENCH_RTT, a comma-separated list of RTTs in ms
// (default 0,20,100,200).
func benchRTTs(t *testing.T) []time.Duration {
	rtts := []time.Duration{0, 20 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond}
	if s := os.Getenv("SSHGATE_BENCH_RTT"); s != "" {
		rtts = nil
		for _, f := range strings.Split(s, ",") {
			ms, err := strconv.Atoi(strings.TrimSpace(f))
			if err != nil || ms < 0 {
				t.Fatalf("SSHGATE_BENCH_RTT: bad value %q", f)
			}
			rtts = append(rtts, time.Duration(ms)*time.Millisecond)
		}
	}
	return rtts
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
