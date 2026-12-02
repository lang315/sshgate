package hub

import (
	"context"
	"crypto/rand"
	"encoding/json"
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

	// Source data, built once: root/small (100 x 4 KiB over 10 nested folders)
	// and root/large (one 64 MiB random file).
	srcRoot := t.TempDir()
	dir := filepath.Join(srcRoot, "small")
	for i := 0; i < 10; i++ {
		dir = filepath.Join(dir, "d"+strconv.Itoa(i))
		os.MkdirAll(dir, 0o755)
		for j := 0; j < 10; j++ {
			b := make([]byte, 4<<10)
			rand.Read(b)
			os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d", j)), b, 0o644)
		}
	}
	os.MkdirAll(filepath.Join(srcRoot, "large"), 0o755)
	big := make([]byte, 64<<20)
	rand.Read(big)
	os.WriteFile(filepath.Join(srcRoot, "large", "big.bin"), big, 0o644)
	big = nil
	loads := []struct {
		name  string
		files int
		bytes int64
	}{{"small", 100, 100 * 4 << 10}, {"large", 1, 64 << 20}}

	n := 0
	for _, path := range []string{"job", "ai"} {
		for _, dirn := range []string{"upload", "download"} {
			for _, ld := range loads {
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
						var checkDir string            // where the transferred tree must end up
						var timed func() time.Duration // runs the transfer, returns the run's duration only
						var remoteSrc, localDest string
						if dirn == "upload" {
							os.MkdirAll(filepath.Join(home, "dst"), 0o755)
							checkDir = filepath.Join(home, "dst")
						} else {
							copyTree(t, filepath.Join(srcRoot, ld.name), filepath.Join(home, "src", ld.name))
							remoteSrc = "/home/src/" + ld.name
							localDest = filepath.Join(proj, "out")
							os.MkdirAll(localDest, 0o755)
							checkDir = localDest
						}
						switch path + "/" + dirn {
						case "job/upload":
							timed = jobRun(t, fx, id, map[string]any{"server": "fs", "op": "upload", "sources": []string{filepath.Join(srcRoot, ld.name)}, "dest": "/home/dst"})
						case "job/download":
							timed = jobRun(t, fx, id, map[string]any{"server": "fs", "op": "download", "sources": []string{remoteSrc}, "dest": localDest})
						case "ai/upload":
							timed = aiRun(t, fx, TransferRequest{Client: "bench", Server: "fs", Op: files.OpUpload, Root: srcRoot, Local: []string{ld.name}, Remote: []string{"/home/dst"}, TimeoutSec: 3600})
						case "ai/download":
							timed = aiRun(t, fx, TransferRequest{Client: "bench", Server: "fs", Op: files.OpDownload, Root: proj, Local: []string{"out"}, Remote: []string{remoteSrc}, TimeoutSec: 3600})
						}
						secs := timed().Seconds()
						gotFiles, gotBytes := treeSize(checkDir)
						if gotFiles != ld.files || gotBytes != ld.bytes {
							t.Fatalf("transferred %d files %d bytes, want %d files %d bytes", gotFiles, gotBytes, ld.files, ld.bytes)
						}
						t.Logf("path=%s dir=%s load=%s rtt=%dms files=%d bytes=%d secs=%.2f files/s=%.1f MiB/s=%.2f",
							path, dirn, ld.name, rtt.Milliseconds(), gotFiles, gotBytes, secs,
							float64(gotFiles)/secs, float64(gotBytes)/(1<<20)/secs)
					})
				}
			}
		}
	}
}

// jobRun plans the job over the UI door now and returns a func that runs it
// and reports how long files.run took to reach files.done.
func jobRun(t *testing.T, fx filesFixture, id string, params map[string]any) func() time.Duration {
	params["id"] = id
	if err := fx.c.Call(context.Background(), "files.plan", params, nil); err != nil {
		t.Fatal(err)
	}
	waitNoteFor(t, fx.notes, "files.planned", id, time.Hour) // planning stats every remote path: slow at high RTT
	return func() time.Duration {
		start := time.Now()
		if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": id, "conflict": "skip"}, nil); err != nil {
			t.Fatal(err)
		}
		d := waitNoteFor(t, fx.notes, "files.done", id, time.Hour) // waitNote's 10 s is too short at 200 ms RTT
		el := time.Since(start)
		if d["cancelled"] != false {
			t.Fatalf("done %v", d)
		}
		return el
	}
}

// aiRun starts Hub.Transfer, waits for its pending request, and returns a func
// that approves it (the timer starts there) and waits for the result.
func aiRun(t *testing.T, fx filesFixture, r TransferRequest) func() time.Duration {
	type res struct {
		r   TransferResponse
		err error
	}
	c := make(chan res, 1)
	go func() { r, err := fx.h.Transfer(context.Background(), r); c <- res{r, err} }()
	waitPending(t, fx.h.Broker(), 1)
	return func() time.Duration {
		start := time.Now()
		fx.h.Broker().Decide(fx.h.Broker().Pending()[0].ID, broker.Decision{Outcome: broker.Allowed})
		got := <-c
		el := time.Since(start)
		if got.err != nil || got.r.RefusedCount != 0 {
			t.Fatalf("transfer %+v err %v", got.r, got.err)
		}
		return el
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

func waitNoteFor(t *testing.T, notes chan note, method, id string, limit time.Duration) map[string]any {
	t.Helper()
	deadline := time.After(limit)
	for {
		select {
		case n := <-notes:
			if n.method != method {
				continue
			}
			var p map[string]any
			json.Unmarshal(n.params, &p)
			if p["id"] == id {
				return p
			}
		case <-deadline:
			t.Fatalf("no %s for %s", method, id)
		}
	}
}
