package hub

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/lang315/sshgate/internal/config"
)

// TestOpenSSHSpeed: one large file over SFTP against the system OpenSSH, behind
// the latency relay. Opt-in: SSHGATE_BENCH_OPENSSH=1 (SSHGATE_BENCH_RTT as in
// TestTransferSpeed). Per RTT and direction it measures (1) the hub job path
// (one SFTP channel, today's product) and (2) a raw experiment outside product
// code: N SFTP clients on N session channels of ONE ssh.Client, each moving one
// byte range of the same file.
func TestOpenSSHSpeed(t *testing.T) {
	if os.Getenv("SSHGATE_BENCH_OPENSSH") == "" {
		t.Skip("set SSHGATE_BENCH_OPENSSH=1 to run the OpenSSH large-file benchmark")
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
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	hostKey, clientKey := filepath.Join(dir, "host"), filepath.Join(dir, "client")
	for _, k := range []string{hostKey, clientKey} {
		if out, err := exec.Command("/usr/bin/ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", k).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v\n%s", err, out)
		}
	}
	ak := filepath.Join(dir, "authorized_keys")
	pub, _ := os.ReadFile(clientKey + ".pub")
	os.WriteFile(ak, pub, 0o600)
	hpub, _ := os.ReadFile(hostKey + ".pub")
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
	os.WriteFile(conf, []byte(strings.Join([]string{
		"Port " + port, "ListenAddress 127.0.0.1", "HostKey " + hostKey, "PidFile " + filepath.Join(dir, "sshd.pid"),
		"AuthorizedKeysFile " + ak, "PasswordAuthentication no", "KbdInteractiveAuthentication no", "UsePAM no",
		"Subsystem sftp " + sftpServer, "StrictModes no", "",
	}, "\n")), 0o600)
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
	sshdPort, _ := strconv.Atoi(port)
	t.Logf("sshd: /usr/sbin/sshd -D -e -f %s (port %d, MaxSessions default)", conf, sshdPort)

	srcRoot, _ := filepath.EvalSymlinks(t.TempDir())
	srcFile := filepath.Join(srcRoot, "large", "big.bin")
	os.MkdirAll(filepath.Dir(srcFile), 0o755)
	big := make([]byte, 64<<20)
	rand.Read(big)
	os.WriteFile(srcFile, big, 0o644)
	const size = 64 << 20

	signer, err := func() (ssh.Signer, error) {
		b, _ := os.ReadFile(clientKey)
		return ssh.ParsePrivateKey(b)
	}()
	if err != nil {
		t.Fatal(err)
	}

	for _, rtt := range rtts {
		relay := latencyRelay(t, "127.0.0.1:"+port, rtt)
		ceiling := 2.0 / maxf(rtt.Seconds(), 1e-9) // MiB/s: one 2 MiB window per RTT
		cl := "inf"
		if rtt > 0 {
			cl = fmt.Sprintf("%.1f", ceiling)
		}

		// 1. Product path: hub job, one SFTP channel.
		for _, dirn := range []string{"upload", "download"} {
			t.Run(fmt.Sprintf("job/%s/%dms", dirn, rtt.Milliseconds()), func(t *testing.T) {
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
				rdir := filepath.Join(dir, "job-"+dirn+strconv.Itoa(int(rtt.Milliseconds())))
				os.MkdirAll(rdir, 0o755)
				var timed func() time.Duration
				var check string
				if dirn == "upload" {
					timed = jobRun(t, fx, "u1", map[string]any{"server": "fs", "op": "upload", "sources": []string{filepath.Dir(srcFile)}, "dest": rdir})
					check = filepath.Join(rdir, "large", "big.bin")
				} else {
					os.MkdirAll(filepath.Join(rdir, "src"), 0o755)
					copyTree(t, filepath.Dir(srcFile), filepath.Join(rdir, "src", "large"))
					ldest := filepath.Join(rdir, "out")
					os.MkdirAll(ldest, 0o755)
					timed = jobRun(t, fx, "d1", map[string]any{"server": "fs", "op": "download", "sources": []string{filepath.Join(rdir, "src", "large")}, "dest": ldest})
					check = filepath.Join(ldest, "large", "big.bin")
				}
				secs := timed().Seconds()
				if fi, err := os.Stat(check); err != nil || fi.Size() != size {
					t.Fatalf("result %v %v", fi, err)
				}
				t.Logf("RESULT path=job dir=%s rtt=%dms channels=1 secs=%.2f MiB/s=%.2f ceiling(2MiB/RTT)=%s", dirn, rtt.Milliseconds(), secs, 64/secs, cl)
			})
		}

		// 2. Raw: N SFTP clients on one SSH connection, one byte range each.
		for _, dirn := range []string{"upload", "download"} {
			for _, n := range []int{1, 2, 4, 8} {
				t.Run(fmt.Sprintf("raw/%s/%dms/N%d", dirn, rtt.Milliseconds(), n), func(t *testing.T) {
					conn, err := ssh.Dial("tcp", "127.0.0.1:"+strconv.Itoa(relay), &ssh.ClientConfig{
						User: me.Username, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.FixedHostKey(hk), Timeout: 30 * time.Second})
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					clients := make([]*sftp.Client, n)
					for i := range clients {
						if clients[i], err = sftp.NewClient(conn); err != nil {
							t.Fatalf("client %d: %v", i, err)
						}
						defer clients[i].Close()
					}
					remote := filepath.Join(dir, fmt.Sprintf("raw-%s-%d-%d.bin", dirn, rtt.Milliseconds(), n))
					local := filepath.Join(dir, fmt.Sprintf("raw-%s-%d-%d.local", dirn, rtt.Milliseconds(), n))
					var start time.Time
					if dirn == "download" {
						os.WriteFile(remote, big, 0o644)
						lf, _ := os.Create(local)
						defer lf.Close()
						start = time.Now()
						err = ranges(n, func(i int, off, ln int64) error {
							rf, err := clients[i].Open(remote)
							if err != nil {
								return err
							}
							defer rf.Close()
							// ReadAt with a big buffer fans out up to 64 concurrent 32 KiB requests, as the product's WriteTo does.
							buf := make([]byte, 8<<20)
							for done := int64(0); done < ln; {
								m, err := rf.ReadAt(buf[:min(int64(len(buf)), ln-done)], off+done)
								if m > 0 {
									if _, werr := lf.WriteAt(buf[:m], off+done); werr != nil {
										return werr
									}
									done += int64(m)
								}
								if err != nil && !(err == io.EOF && done == ln) {
									return err
								}
							}
							return nil
						})
					} else {
						f0, err := clients[0].OpenFile(remote, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
						if err != nil {
							t.Fatal(err)
						}
						f0.Close()
						lf, _ := os.Open(srcFile)
						defer lf.Close()
						start = time.Now()
						err = ranges(n, func(i int, off, ln int64) error {
							wf, err := clients[i].OpenFile(remote, os.O_WRONLY)
							if err != nil {
								return err
							}
							if _, err := wf.Seek(off, io.SeekStart); err != nil {
								wf.Close()
								return err
							}
							if _, err := wf.ReadFromWithConcurrency(io.NewSectionReader(lf, off, ln), 64); err != nil {
								wf.Close()
								return err
							}
							return wf.Close()
						})
					}
					secs := time.Since(start).Seconds()
					if err != nil {
						t.Fatal(err)
					}
					got := remote
					if dirn == "download" {
						got = local
					}
					if gb, _ := os.ReadFile(got); !bytes.Equal(gb, big) {
						t.Fatal("content mismatch")
					}
					os.Remove(remote)
					os.Remove(local)
					t.Logf("RESULT path=raw dir=%s rtt=%dms channels=%d secs=%.2f MiB/s=%.2f ceiling(2MiB/RTT, per channel)=%s", dirn, rtt.Milliseconds(), n, secs, 64/secs, cl)
				})
			}
		}
	}
}

func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// ranges splits 64 MiB into n equal byte ranges and runs fn on each at once.
func ranges(n int, fn func(i int, off, ln int64) error) error {
	const size = 64 << 20
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = fn(i, int64(i)*size/int64(n), size/int64(n))
		}()
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}
