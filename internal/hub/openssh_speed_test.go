package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/files"
)

// TestOpenSSHSpeed: one large file uploaded or downloaded by an app job (files.plan and
// files.run) to or from the system OpenSSH, behind the latency relay. Opt-in:
// SSHGATE_BENCH_OPENSSH=1; SSHGATE_BENCH_RTT as in TestTransferSpeed.
// SSHGATE_BENCH_OPENSSH_N is a comma-separated list of channel counts (default
// "0": the shipped constants; 1 sends the file whole, as before the split existed);
// SSHGATE_BENCH_OPENSSH_DIR "upload" (default), "download" or "upload,download";
// SSHGATE_BENCH_OPENSSH_MIB the file's size (default 64); SSHGATE_BENCH_OPENSSH_RUNS
// the runs per cell (default 1). SSHGATE_BENCH_OPENSSH_PATH is a comma-separated
// list of "job" (an app-job upload, the default) and "ai" (an auto-allowed AI
// upload, timed whole). Each run prints one RESULT line.
func TestOpenSSHSpeed(t *testing.T) {
	if os.Getenv("SSHGATE_BENCH_OPENSSH") == "" {
		t.Skip("set SSHGATE_BENCH_OPENSSH=1 to run the OpenSSH large-file benchmark")
	}
	rtts := benchRTTs(t)
	sftpServer := ""
	for _, p := range []string{"/usr/libexec/sftp-server", "/usr/lib/openssh/sftp-server", "/usr/libexec/openssh/sftp-server"} {
		if _, err := os.Stat(p); err == nil {
			sftpServer = p
			break
		}
	}
	for _, p := range []string{"/usr/sbin/sshd", "/usr/bin/ssh-keygen"} {
		if _, err := os.Stat(p); err != nil {
			t.Skip("no", p)
		}
	}
	if sftpServer == "" {
		t.Skip("no sftp-server")
	}
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	// Private sshd on loopback; nothing of the user's real config is read.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	hostKey, clientKey := filepath.Join(dir, "host"), filepath.Join(dir, "client")
	for _, k := range []string{hostKey, clientKey} {
		if out, err := exec.Command("/usr/bin/ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", k).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v\n%s", err, out)
		}
	}
	ak := filepath.Join(dir, "authorized_keys")
	pub, err := os.ReadFile(clientKey + ".pub")
	must(t, err)
	must(t, os.WriteFile(ak, pub, 0o600))
	hpub, err := os.ReadFile(hostKey + ".pub")
	must(t, err)
	hk, _, _, _, err := ssh.ParseAuthorizedKey(hpub)
	if err != nil {
		t.Fatal(err)
	}
	fp := ssh.FingerprintSHA256(hk)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()
	conf := filepath.Join(dir, "sshd_config")
	must(t, os.WriteFile(conf, []byte(strings.Join([]string{
		"Port " + port, "ListenAddress 127.0.0.1", "HostKey " + hostKey, "PidFile " + filepath.Join(dir, "sshd.pid"),
		"AuthorizedKeysFile " + ak, "PasswordAuthentication no", "KbdInteractiveAuthentication no", "UsePAM no",
		"Subsystem sftp " + sftpServer, "StrictModes no", "",
	}, "\n")), 0o600))
	var sshdLog bytes.Buffer
	d := exec.Command("/usr/sbin/sshd", "-D", "-e", "-f", conf)
	d.Stderr = &sshdLog
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Process.Kill(); d.Wait() })
	for i := 0; ; i++ {
		c, err := net.Dial("tcp", "127.0.0.1:"+port)
		if err == nil {
			c.Close()
			break
		}
		if i > 100 {
			t.Fatalf("sshd did not start: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("sshd: /usr/sbin/sshd -D -e -f %s (port %s, MaxSessions default)", conf, port)

	sizeMiB := envInt(t, "SSHGATE_BENCH_OPENSSH_MIB", 64)
	runs := envInt(t, "SSHGATE_BENCH_OPENSSH_RUNS", 1)
	var ns []int
	nenv := os.Getenv("SSHGATE_BENCH_OPENSSH_N")
	if nenv == "" {
		nenv = "0"
	}
	for _, f := range strings.Split(nenv, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n < 0 {
			t.Fatalf("SSHGATE_BENCH_OPENSSH_N: bad value %q", f)
		}
		ns = append(ns, n)
	}
	dirs := strings.Split(strings.Trim(os.Getenv("SSHGATE_BENCH_OPENSSH_DIR"), " ,"), ",")
	if dirs[0] == "" {
		dirs = []string{"upload"}
	}
	for _, d := range dirs {
		if d != "upload" && d != "download" {
			t.Fatalf("SSHGATE_BENCH_OPENSSH_DIR: bad value %q", d)
		}
	}
	paths := strings.Split(strings.TrimSpace(os.Getenv("SSHGATE_BENCH_OPENSSH_PATH")), ",")
	if paths[0] == "" {
		paths = []string{"job"}
	}
	for _, p := range paths {
		if p != "job" && p != "ai" {
			t.Fatalf("SSHGATE_BENCH_OPENSSH_PATH: bad value %q", p)
		}
	}
	size := sizeMiB << 20
	srcRoot, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	srcFile := filepath.Join(srcRoot, "large", "big.bin")
	must(t, os.MkdirAll(filepath.Dir(srcFile), 0o755))
	big := make([]byte, size)
	_, err = rand.Read(big)
	must(t, err)
	must(t, os.WriteFile(srcFile, big, 0o644))

	for _, rtt := range rtts {
		relay := latencyRelay(t, "127.0.0.1:"+port, rtt)
		cl := "inf" // MiB/s one channel cannot pass: one 2 MiB window per RTT
		if rtt > 0 {
			cl = fmt.Sprintf("%.1f", 2/rtt.Seconds())
		}
		for _, path := range paths {
			for _, dirn := range dirs {
				for _, n := range ns {
					for run := 1; run <= runs; run++ {
						t.Run(fmt.Sprintf("%s/%s/%dms/N%d/run%d", path, dirn, rtt.Milliseconds(), n, run), func(t *testing.T) {
							if path == "ai" && dirn == "download" {
								t.Skip("an AI download never splits; nothing to measure")
							}
							setSplit(t, size, n)
							fx, _ := aiFiles(t)
							if err := config.Update(fx.store, fx.h.deps.MasterKey, func(f *config.File) error {
								s := &f.Servers[0]
								s.Host, s.Port, s.User, s.Auth = "127.0.0.1", relay, me.Username, "key"
								s.KeyPath, s.HostKey, s.HostKeyAlgo = clientKey, fp, "ssh-ed25519"
								return nil
							}); err != nil {
								t.Fatal(err)
							}
							if err := fx.h.Reload(); err != nil {
								t.Fatal(err)
							}
							var secs float64
							switch {
							case path == "ai":
								rdir := filepath.Join(dir, fmt.Sprintf("ai-%d-%d-%d", rtt.Milliseconds(), n, run))
								must(t, os.MkdirAll(rdir, 0o755))
								must(t, fx.h.SetAutoAllow("fs", "15m"))
								start := time.Now()
								resp, err := fx.h.Transfer(context.Background(), TransferRequest{Client: "bench", Server: "fs", Op: files.OpUpload, Root: srcRoot, Local: []string{"large"}, Remote: []string{rdir}})
								secs = time.Since(start).Seconds()
								if err != nil || resp.Files != 1 {
									t.Fatalf("transfer: %+v %v", resp, err)
								}
								got, err := os.ReadFile(filepath.Join(rdir, "large", "big.bin"))
								if err != nil || !bytes.Equal(got, big) {
									t.Fatalf("result differs: %v", err)
								}
							case dirn == "upload":
								rdir := filepath.Join(dir, fmt.Sprintf("job-%d-%d-%d", rtt.Milliseconds(), n, run))
								must(t, os.MkdirAll(rdir, 0o755))
								ph := jobRun(t, fx, "u1", map[string]any{"server": "fs", "op": "upload", "sources": []string{filepath.Dir(srcFile)}, "dest": rdir})()
								secs = ph.run.Seconds() // run only: the plan is a different cost
								got, err := os.ReadFile(filepath.Join(rdir, "large", "big.bin"))
								if err != nil || !bytes.Equal(got, big) {
									t.Fatalf("result differs: %v", err)
								}
							default:
								ldir := t.TempDir()
								ph := jobRun(t, fx, "u1", map[string]any{"server": "fs", "op": "download", "sources": []string{srcFile}, "dest": ldir})()
								secs = ph.run.Seconds()
								got, err := os.ReadFile(filepath.Join(ldir, "big.bin"))
								if err != nil || !bytes.Equal(got, big) {
									t.Fatalf("result differs: %v", err)
								}
							}
							t.Logf("RESULT path=%s dir=%s rtt=%dms mib=%d channels=%d run=%d secs=%.2f MiB/s=%.2f ceiling(2MiB/RTT, per channel)=%s", path, dirn, rtt.Milliseconds(), sizeMiB, n, run, secs, float64(sizeMiB)/secs, cl)
						})
					}
				}
			}
		}
	}
}

func envInt(t *testing.T, name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		t.Fatalf("%s: bad value %q", name, v)
	}
	return n
}

// setSplit makes uploads of a file of size bytes or more use n channels for
// the rest of the test (n 1 sends it whole, as before the split existed; 0
// leaves the shipped constants).
func setSplit(t *testing.T, size, n int) {
	t.Helper()
	switch n {
	case 0:
	case 1:
		t.Cleanup(files.SetSplitForTest(1<<62, 4))
	default:
		t.Cleanup(files.SetSplitForTest(int64(size), n))
		// the per-connection budget would otherwise cap n at 4
		extraMu.Lock()
		was := maxExtraChannels
		maxExtraChannels = n - 1
		extraMu.Unlock()
		t.Cleanup(func() { extraMu.Lock(); maxExtraChannels = was; extraMu.Unlock() })
	}
}
