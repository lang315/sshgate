package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/files"
	"github.com/lang315/sshgate/internal/sshx"
)

// aiSplitFixture: an AI-visible "fs" and a project folder holding big.bin
// (size bytes, mode 0640, a fixed mtime). mode is "approved" or "auto".
func aiSplitFixture(t *testing.T, size int, mode string) (filesFixture, string, []byte, time.Time) {
	t.Helper()
	fx, proj := aiFiles(t)
	b := make([]byte, size)
	rand.Read(b)
	src := filepath.Join(proj, "big.bin")
	if err := os.WriteFile(src, b, 0o640); err != nil {
		t.Fatal(err)
	}
	os.Chmod(src, 0o640)
	mt := time.Date(2020, 3, 4, 5, 6, 7, 0, time.UTC)
	os.Chtimes(src, mt, mt)
	if mode == "auto" {
		if err := fx.h.SetAutoAllow("fs", "15m"); err != nil {
			t.Fatal(err)
		}
	}
	return fx, proj, b, mt
}

type aiRes struct {
	r   TransferResponse
	err error
}

// startTransfer runs h.Transfer in the background; in approved mode it also
// allows the pending request once it shows up.
func startTransfer(t *testing.T, ctx context.Context, h *Hub, r TransferRequest, mode string) chan aiRes {
	t.Helper()
	c := make(chan aiRes, 1)
	go func() { resp, err := h.Transfer(ctx, r); c <- aiRes{resp, err} }()
	if mode != "auto" {
		waitPending(t, h.Broker(), 1)
		h.Broker().Decide(h.Broker().Pending()[0].ID, broker.Decision{Outcome: broker.Allowed})
	}
	return c
}

func upReq(proj string) TransferRequest {
	return TransferRequest{Client: "c", Server: "fs", Op: files.OpUpload, Root: proj, Local: []string{"big.bin"}, Remote: []string{"/home"}}
}

const aiOpensWhole = 4 // the transfer's own channel and 3 extras

func TestTransferSplitUpload(t *testing.T) {
	needSplit(t)
	defer files.SetSplitMinForTest(1 << 20)()
	for _, mode := range []string{"approved", "auto"} {
		t.Run(mode, func(t *testing.T) {
			fx, proj, want, mt := aiSplitFixture(t, 3<<20+4321, mode)
			base := fx.srv.SFTPOpens()
			resp, err := (<-startTransfer(t, context.Background(), fx.h, upReq(proj), mode)).unpack()
			if err != nil || resp.Files != 1 || resp.Bytes != int64(len(want)) {
				t.Fatalf("resp %+v err %v", resp, err)
			}
			if n := fx.srv.SFTPOpens() - base; n != aiOpensWhole {
				t.Fatalf("%d channels opened, want %d", n, aiOpensWhole)
			}
			dst := filepath.Join(fx.root, "home", "big.bin")
			if got, _ := os.ReadFile(dst); !bytes.Equal(got, want) {
				t.Fatal("content differs")
			}
			if fi, _ := os.Stat(dst); (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o640) || !fi.ModTime().Equal(mt) {
				t.Fatalf("mode %v mtime %v", fi.Mode(), fi.ModTime())
			}
			noPartFiles(t, filepath.Join(fx.root, "home"))
			recs := fileRecords(t, fx.store)
			if len(recs) != 1 {
				t.Fatalf("%d file audit records, want 1: %v", len(recs), recs)
			}
			r := recs[0]
			if r["outcome"] != "allowed" || r["action"] != "upload" || r["client"] != "c" || r["files"] != float64(1) || r["bytes"] != float64(len(want)) || (mode == "auto") != (r["approval"] == "auto") {
				t.Fatalf("audit %v", r)
			}
			fx.h.mu.Lock()
			running := fx.h.running
			fx.h.mu.Unlock()
			if running != 0 {
				t.Fatalf("running = %d after the transfer", running)
			}
			if !waitFor(t, "every sftp channel closed", func() bool { return fx.srv.SFTPLive() == 0 }) {
				t.Fatalf("%d live", fx.srv.SFTPLive())
			}
		})
	}
}

// With no extra-channel budget an AI upload opens no extra sessions. A
// budget-refused open also opens nothing, so this stays green even with the
// Plan.Extras line in Transfer removed; files.TestSplitSlotOnlyForFilesThatSplit
// covers the Extras decision itself.
func TestTransferSplitWithNoBudgetStaysOnOne(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	extraMu.Lock()
	old := maxExtraChannels
	maxExtraChannels = 0
	extraMu.Unlock()
	defer func() { extraMu.Lock(); maxExtraChannels = old; extraMu.Unlock() }()
	fx, proj, want, _ := aiSplitFixture(t, 3<<20+5, "auto")
	base := fx.srv.SFTPOpens()
	resp, err := fx.h.Transfer(context.Background(), upReq(proj))
	if err != nil || resp.Files != 1 {
		t.Fatalf("resp %+v err %v", resp, err)
	}
	if n := fx.srv.SFTPOpens() - base; n != 1 {
		t.Fatalf("%d channels opened, want 1 (the transfer's own)", n)
	}
	if got, _ := os.ReadFile(filepath.Join(fx.root, "home", "big.bin")); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
	if recs := fileRecords(t, fx.store); len(recs) != 1 {
		t.Fatalf("%d file audit records, want 1: %v", len(recs), recs)
	}
}

func (r aiRes) unpack() (TransferResponse, error) { return r.r, r.err }

func TestTransferSplitBelowThresholdUsesOneChannel(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	fx, proj, want, _ := aiSplitFixture(t, 1<<20-1, "auto")
	base := fx.srv.SFTPOpens()
	resp, err := fx.h.Transfer(context.Background(), upReq(proj))
	if err != nil || resp.Files != 1 {
		t.Fatalf("resp %+v err %v", resp, err)
	}
	if n := fx.srv.SFTPOpens() - base; n != 1 {
		t.Fatalf("%d channels opened, want 1", n)
	}
	if got, _ := os.ReadFile(filepath.Join(fx.root, "home", "big.bin")); !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}
}

func TestTransferSplitDownloadUsesOneChannel(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	fx, proj := aiFiles(t)
	b := make([]byte, 3<<20)
	rand.Read(b)
	os.WriteFile(filepath.Join(fx.root, "home", "big.bin"), b, 0o644)
	os.MkdirAll(filepath.Join(proj, "dl"), 0o755)
	if err := fx.h.SetAutoAllow("fs", "15m"); err != nil {
		t.Fatal(err)
	}
	base := fx.srv.SFTPOpens()
	resp, err := fx.h.Transfer(context.Background(), TransferRequest{Server: "fs", Op: files.OpDownload, Root: proj, Local: []string{"dl"}, Remote: []string{"/home/big.bin"}})
	if err != nil || resp.Files != 1 {
		t.Fatalf("resp %+v err %v", resp, err)
	}
	if n := fx.srv.SFTPOpens() - base; n != 1 {
		t.Fatalf("%d channels opened for a download, want 1", n)
	}
	if got, _ := os.ReadFile(filepath.Join(proj, "dl", "big.bin")); !bytes.Equal(got, b) {
		t.Fatal("content differs")
	}
}

// A server that refuses extra channels (all of them, or all but one) still completes.
func TestTransferSplitServerRefusesExtraChannels(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	for _, allow := range []int{1, 2} { // the transfer's own channel, then 0 or 1 extra
		fx, proj, want, _ := aiSplitFixture(t, 3<<20+99, "auto")
		fx.srv.RefuseSFTPAfter(allow)
		resp, err := fx.h.Transfer(context.Background(), upReq(proj))
		if err != nil || resp.Files != 1 || resp.ErrorCount != 0 {
			t.Fatalf("allow %d: resp %+v err %v", allow, resp, err)
		}
		if got, _ := os.ReadFile(filepath.Join(fx.root, "home", "big.bin")); !bytes.Equal(got, want) {
			t.Fatalf("allow %d: content differs", allow)
		}
		noPartFiles(t, filepath.Join(fx.root, "home"))
	}
}

// gated holds every SFTP read and write, so a split transfer sits with all its
// channels open; the returned func lets them go.
func gated(fx filesFixture, t *testing.T) func() {
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	var once bool
	release := func() {
		if !once {
			once = true
			close(gate)
		}
	}
	t.Cleanup(release)
	return release
}

func waitAllOpen(t *testing.T, fx filesFixture, base int) bool {
	return waitFor(t, "the extra opens to reach the server", func() bool { return fx.srv.SFTPOpens()-base == aiOpensWhole })
}

func waitNoLive(t *testing.T, fx filesFixture, since time.Time, within time.Duration) {
	t.Helper()
	for fx.srv.SFTPLive() != 0 {
		if time.Since(since) > within {
			t.Fatalf("%d sftp sessions still live %v after the end", fx.srv.SFTPLive(), time.Since(since))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A server save mid-transfer ends it with ErrServerChanged and closes every channel.
func TestTransferSplitEndedByServerSaveClosesEveryChannel(t *testing.T) {
	needSplit(t)
	defer files.SetSplitMinForTest(1 << 20)()
	for _, mode := range []string{"approved", "auto"} {
		t.Run(mode, func(t *testing.T) {
			fx, proj, _, _ := aiSplitFixture(t, 3<<20, mode)
			release := gated(fx, t)
			base := fx.srv.SFTPOpens()
			c := startTransfer(t, context.Background(), fx.h, upReq(proj), mode)
			if !waitAllOpen(t, fx, base) {
				release()
				<-c
				return
			}
			f, err := config.Load(fx.store)
			if err != nil {
				t.Fatal(err)
			}
			s, _ := f.FindServer("fs")
			in := config.ServerInput{Name: s.Name, Host: s.Host, Port: s.Port + 1, User: s.User, Auth: s.Auth, KeyPath: s.KeyPath, AIVisible: s.AIVisible}
			if err := fx.h.SaveServer("fs", in); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			select {
			case got := <-c:
				if !errors.Is(got.err, ErrServerChanged) {
					t.Fatalf("err = %v", got.err)
				}
			case <-time.After(cancelGrace + 5*time.Second):
				t.Fatal("transfer not stopped")
			}
			release()
			waitNoLive(t, fx, start, cancelGrace+2*time.Second)
			if recs := fileRecords(t, fx.store); len(recs) != 1 || recs[0]["outcome"] != "error" {
				t.Fatalf("audit %v", recs)
			}
		})
	}
}

// The timeout and a cancel end the transfer and close every channel, including an
// extra open the server never answers and a transfer channel stuck mid-write.
func TestTransferSplitTimeoutAndCancelCloseEveryChannel(t *testing.T) {
	needSplit(t)
	defer files.SetSplitMinForTest(1 << 20)()
	for _, how := range []string{"timeout", "cancel"} {
		for _, stall := range []bool{false, true} {
			name := how
			if stall {
				name += "/stalledOpen"
			}
			t.Run(name, func(t *testing.T) {
				fx, proj, _, _ := aiSplitFixture(t, 3<<20, "auto")
				if stall {
					fx.srv.StallSFTPAfter(1) // the transfer's own channel is served; every extra hangs
				}
				release := gated(fx, t)
				base := fx.srv.SFTPOpens()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r := upReq(proj)
				if how == "timeout" {
					r.TimeoutSec = 1
				}
				c := startTransfer(t, ctx, fx.h, r, "auto")
				if !waitAllOpen(t, fx, base) {
					release()
					cancel()
					<-c
					return
				}
				start := time.Now()
				if how == "cancel" {
					cancel()
				}
				select {
				case got := <-c:
					if how == "timeout" && !errors.Is(got.err, sshx.ErrTimeout) {
						t.Fatalf("err = %v", got.err)
					}
					if how == "cancel" && !errors.Is(got.err, ErrCancelledRunning) {
						t.Fatalf("err = %v", got.err)
					}
				case <-time.After(cancelGrace + 5*time.Second):
					t.Fatal("transfer not stopped")
				}
				release()
				waitNoLive(t, fx, start, cancelGrace+2*time.Second)
				if recs := fileRecords(t, fx.store); len(recs) != 1 {
					t.Fatalf("%d audit records, want 1: %v", len(recs), recs)
				}
			})
		}
	}
}

// The real AI path: an upload on the MCP door, then a cancel notification for its
// requestId, ends the transfer and closes every split channel.
func TestMCPDoorCancelEndsSplitUpload(t *testing.T) {
	needSplit(t)
	defer files.SetSplitMinForTest(1 << 20)()
	for _, stall := range []bool{false, true} {
		name := "open"
		if stall {
			name = "stalledOpen"
		}
		t.Run(name, func(t *testing.T) {
			fx, proj, _, _ := aiSplitFixture(t, 3<<20, "auto")
			if stall {
				fx.srv.StallSFTPAfter(1)
			}
			release := gated(fx, t)
			base := fx.srv.SFTPOpens()
			c := startDoor(t, fx.h)
			errc := make(chan error, 1)
			go func() {
				errc <- c.Call(context.Background(), "upload", map[string]any{"requestId": "u1", "client": "c", "server": "fs",
					"root": proj, "local": []string{"big.bin"}, "remote": []string{"/home"}}, nil)
			}()
			if !waitAllOpen(t, fx, base) {
				release()
				c.Call(context.Background(), "cancel", map[string]any{"requestId": "u1"}, nil)
				<-errc
				return
			}
			start := time.Now()
			if err := c.Call(context.Background(), "cancel", map[string]any{"requestId": "u1"}, nil); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-errc:
				if err == nil || !strings.Contains(err.Error(), ErrCancelledRunning.Error()) {
					t.Fatalf("err = %v, want %q", err, ErrCancelledRunning)
				}
			case <-time.After(cancelGrace + 5*time.Second):
				t.Fatal("upload not stopped by cancel")
			}
			release()
			waitNoLive(t, fx, start, cancelGrace+2*time.Second)
			if recs := fileRecords(t, fx.store); len(recs) != 1 {
				t.Fatalf("%d audit records, want 1: %v", len(recs), recs)
			}
		})
	}
}
