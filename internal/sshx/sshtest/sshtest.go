// Package sshtest is an in-process SSH server for tests that must not need
// Docker. It accepts any password or public key. A "shell" echoes its input
// back until stdin closes, then exits 0; an input line "flood <N>" also
// makes it write N bytes of 80-column "yyyy" lines, then "FLOOD-DONE". An "exec" reports its command on
// Execs, waits for Release to be closed, writes the command to stdout (or, for the command "stdin-echo", its stdin), and
// exits 0. It serves direct-tcpip and loopback tcpip-forward channels.
package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

type Server struct {
	Host               string
	Port               int
	Execs              chan string   // commands received via exec
	Release            chan struct{} // close to let blocked execs finish
	HostKeyFingerprint string
	done               chan struct{}
	t                  testing.TB     // set by Start; nil from Listen
	stop               func()         // closes the server (once)
	sftpServes         sync.WaitGroup // running sftp subsystems
	mu                 sync.Mutex
	stopped            bool // set under mu by stop; no sftp subsystem starts after it
	cfg                *ssh.ServerConfig
	hostKey            ssh.PublicKey
	sftpRoot           string             // "" refuses the sftp subsystem
	sftpGate           chan struct{}      // nil: ungated; else each SFTP ReadAt/WriteAt takes one value
	sftpFailWrite      func([]byte) error // nil: off; see FailSFTPWrite
	sftpHostile        []string           // names listed in /hostile (see sftp.go)
	sftpStall          bool               // accept the subsystem request but never serve it
	sftpOpens          int                // sftp subsystem requests so far
	sftpStats          int                // SFTP stat and fstat requests so far
	sftpLive           int                // accepted sftp channels (served or stalled) not yet closed
	conns              int                // SSH connections that finished the handshake
	live               map[net.Conn]bool
	refuseAuth         bool           // every login is refused
	authTries          int            // logins refused by refuseAuth
	hangUp             bool           // a refused login also closes its connection
	silent             bool           // accept and never answer
	Silenced           chan struct{}  // gets a value when a connection arrives while silent
	sftpRefuseFrom     int            // 0: off; else requests numbered above sftpRefuseFrom-1 are refused
	sftpStallFrom      int            // 0: off; else requests numbered above sftpStallFrom-1 are stalled
	sftpDeny           []string       // FileCmd methods refused with permission denied (see DenySFTP)
	sftpOnOpen         func(p string) // called with the root-relative path of each file opened for writing
	mkdirGate          chan struct{}  // nil: ungated; else each Mkdir reply waits for one value (see GateMkdir)
	refuseFwd          bool           // tcpip-forward always fails
	stallDirect        bool           // direct-tcpip channel opens are never answered
}

// Listen starts a server without the testing package. stop closes it.
func Listen() (*Server, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	s := &Server{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port,
		Execs: make(chan string, 16), Release: make(chan struct{}), done: make(chan struct{}), Silenced: make(chan struct{}, 1)}
	if err := s.rotate(); err != nil {
		ln.Close()
		return nil, nil, err
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			s.mu.Lock()
			s.stopped = true
			s.mu.Unlock()
			close(s.done)
			ln.Close()
		})
	}
	s.stop = stop
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			cfg, silent := *s.cfg, s.silent
			s.mu.Unlock()
			if silent {
				go func() { <-s.done; nc.Close() }()
				select {
				case s.Silenced <- struct{}{}:
				default:
				}
				continue
			}
			go s.serveConn(nc, &cfg)
		}
	}()
	return s, stop, nil
}

func Start(t testing.TB) *Server {
	t.Helper()
	s, stop, err := Listen()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	s.t = t
	return s
}

// rotate generates a fresh host key and installs a new ssh.ServerConfig,
// updating HostKeyFingerprint under s.mu so it always reflects the key new
// connections see.
func (s *Server) rotate() error {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return err
	}
	cfg := &ssh.ServerConfig{} // serveConn adds the login callbacks
	cfg.AddHostKey(signer)
	s.mu.Lock()
	s.cfg = cfg
	s.HostKeyFingerprint = ssh.FingerprintSHA256(signer.PublicKey())
	s.hostKey = signer.PublicKey()
	s.mu.Unlock()
	return nil
}

// RotateHostKey makes new connections see a fresh host key, as a MITM would.
func (s *Server) RotateHostKey(t testing.TB) {
	t.Helper()
	if err := s.rotate(); err != nil {
		t.Fatal(err)
	}
}

// Fingerprint returns the current host key fingerprint. Safe to call
// concurrently with RotateHostKey.
func (s *Server) Fingerprint() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.HostKeyFingerprint
}

// PublicKey returns the current host key. Safe to call concurrently with
// RotateHostKey.
func (s *Server) PublicKey() ssh.PublicKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hostKey
}

// Addr is host:port for ssh.Dial.
func (s *Server) Addr() string { return net.JoinHostPort(s.Host, strconv.Itoa(s.Port)) }

// ServeSFTP turns on the sftp subsystem, rooted in root (home is <root>/home).
// The home directory is created immediately so a caller may write into it
// before any SFTP connection opens.
func (s *Server) ServeSFTP(root string) {
	os.MkdirAll(filepath.Join(root, "home"), 0o755)
	s.mu.Lock()
	s.sftpRoot = root
	t := s.t
	s.mu.Unlock()
	if t != nil {
		// Registered after the caller made root, so it runs before root is
		// removed: stop the server and let every SFTP request still being
		// served finish, so none writes into a folder being deleted.
		t.Cleanup(func() { s.stop(); s.sftpServes.Wait() })
	}
}

// GateSFTP makes each SFTP ReadAt/WriteAt wait for one value from gate (nil: no gate).
func (s *Server) GateSFTP(gate chan struct{}) { s.mu.Lock(); s.sftpGate = gate; s.mu.Unlock() }

// FailSFTPWrite makes each SFTP write of a file opened from now on fail with
// what fn returns for its bytes; the client gets the error's text.
func (s *Server) FailSFTPWrite(fn func(b []byte) error) {
	s.mu.Lock()
	s.sftpFailWrite = fn
	s.mu.Unlock()
}

// DenySFTP makes the listed SFTP commands ("Mkdir", "Rmdir", ...) fail with
// permission denied, like an sftp-server run with -P.
func (s *Server) DenySFTP(methods ...string) { s.mu.Lock(); s.sftpDeny = methods; s.mu.Unlock() }

// GateMkdir makes each SFTP Mkdir make its folder and then hold its reply until
// it takes one value from gate (nil: no gate), so a test can see a mkdir in
// flight on disk.
func (s *Server) GateMkdir(gate chan struct{}) { s.mu.Lock(); s.mkdirGate = gate; s.mu.Unlock() }

// OnSFTPOpen calls fn with the root-relative path of each file the client
// opens for writing, before the server opens it.
func (s *Server) OnSFTPOpen(fn func(p string)) { s.mu.Lock(); s.sftpOnOpen = fn; s.mu.Unlock() }

// HostileSFTP sets the names /hostile lists.
func (s *Server) HostileSFTP(names ...string) { s.mu.Lock(); s.sftpHostile = names; s.mu.Unlock() }

// StallSFTP makes the sftp subsystem request succeed but never serve the
// channel, so the client's setup handshake hangs. For testing setup timeouts.
func (s *Server) StallSFTP() { s.mu.Lock(); s.sftpStall = true; s.mu.Unlock() }

// RefuseSFTPAfter makes the sftp subsystem refuse every request after the
// first k from now (RefuseSFTPAfter(0) refuses all later ones), like a server
// at its session limit. It does not touch sessions already open.
func (s *Server) RefuseSFTPAfter(k int) {
	s.mu.Lock()
	s.sftpRefuseFrom = s.sftpOpens + k + 1
	s.mu.Unlock()
}

// StallSFTPAfter is StallSFTP for the sftp subsystem requests after the
// first k from now.
func (s *Server) StallSFTPAfter(k int) {
	s.mu.Lock()
	s.sftpStallFrom = s.sftpOpens + k + 1
	s.mu.Unlock()
}

// SFTPOpens is how many sftp subsystem requests the server has seen.
func (s *Server) SFTPOpens() int { s.mu.Lock(); defer s.mu.Unlock(); return s.sftpOpens }

// SFTPStats is how many SFTP stat and fstat requests the server has served.
func (s *Server) SFTPStats() int { s.mu.Lock(); defer s.mu.Unlock(); return s.sftpStats }

// SFTPLive is how many accepted sftp channels, served or stalled, are not
// closed yet.
func (s *Server) SFTPLive() int { s.mu.Lock(); defer s.mu.Unlock(); return s.sftpLive }

// Conns is how many SSH connections have completed the handshake.
func (s *Server) Conns() int { s.mu.Lock(); defer s.mu.Unlock(); return s.conns }

// DropConns closes every open connection, as a network cut would.
func (s *Server) DropConns() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.live {
		c.Close()
	}
}

// RefuseAuth makes every later login fail; AuthTries counts them.
func (s *Server) RefuseAuth()    { s.mu.Lock(); s.refuseAuth = true; s.mu.Unlock() }
func (s *Server) AuthTries() int { s.mu.Lock(); defer s.mu.Unlock(); return s.authTries }

// HangUpOnAuth makes every later login close its connection with no answer.
func (s *Server) HangUpOnAuth() { s.mu.Lock(); s.refuseAuth, s.hangUp = true, true; s.mu.Unlock() }

// Silence makes the server accept connections and never answer on them.
func (s *Server) Silence() { s.mu.Lock(); s.silent = true; s.mu.Unlock() }

func (s *Server) login(conn net.Conn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.refuseAuth {
		return nil
	}
	s.authTries++
	if s.hangUp {
		conn.Close()
	}
	return errors.New("refused")
}

func (s *Server) sftpLiveAdd(n int) { s.mu.Lock(); s.sftpLive += n; s.mu.Unlock() }

func (s *Server) serveConn(nc net.Conn, cfg *ssh.ServerConfig) {
	// Before the handshake: a client can be done with it, and a test drop the
	// connection, before NewServerConn returns here.
	s.mu.Lock()
	if s.live == nil {
		s.live = map[net.Conn]bool{}
	}
	s.live[nc] = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.live, nc); s.mu.Unlock() }()
	cfg.PasswordCallback = func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, s.login(nc) }
	cfg.PublicKeyCallback = func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return nil, s.login(nc) }
	conn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		nc.Close()
		return
	}
	s.mu.Lock()
	s.conns++
	s.mu.Unlock()
	go func() { <-s.done; conn.Close() }()
	go s.globalRequests(conn, reqs)
	for nch := range chans {
		switch nch.ChannelType() {
		case "session":
			ch, creqs, err := nch.Accept()
			if err != nil {
				continue
			}
			go s.session(ch, creqs)
		case "direct-tcpip":
			go s.directTCPIP(nch)
		default:
			nch.Reject(ssh.UnknownChannelType, "")
		}
	}
}

func (s *Server) session(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	finish := func() {
		ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
		ch.Close()
	}
	for req := range reqs {
		switch req.Type {
		case "pty-req", "window-change", "env":
			req.Reply(true, nil)
		case "shell":
			req.Reply(true, nil)
			go func() { shell(ch); finish() }()
		case "exec":
			var p struct{ Cmd string }
			ssh.Unmarshal(req.Payload, &p)
			req.Reply(true, nil)
			go func() {
				select {
				case s.Execs <- p.Cmd:
				case <-s.done:
					return
				}
				select {
				case <-s.Release:
				case <-s.done:
					return
				}
				if p.Cmd == "stdin-echo" {
					b, _ := io.ReadAll(ch) // until the client closes stdin
					ch.Write(b)
				} else {
					io.WriteString(ch, p.Cmd)
				}
				finish()
			}()
		case "subsystem":
			var p struct{ Name string }
			ssh.Unmarshal(req.Payload, &p)
			s.mu.Lock()
			root := s.sftpRoot
			stall := s.sftpStall
			refuse := false
			if p.Name == "sftp" && root != "" {
				s.sftpOpens++
				refuse = s.sftpRefuseFrom > 0 && s.sftpOpens >= s.sftpRefuseFrom
				stall = stall || s.sftpStallFrom > 0 && s.sftpOpens >= s.sftpStallFrom
			}
			s.mu.Unlock()
			if p.Name != "sftp" || root == "" || refuse {
				req.Reply(false, nil)
				continue
			}
			req.Reply(true, nil)
			s.sftpLiveAdd(1)
			if stall {
				// accepted, never answered; counted until the client closes it
				go func() { io.Copy(io.Discard, ch); s.sftpLiveAdd(-1) }()
				continue
			}
			s.mu.Lock()
			if s.stopped {
				s.mu.Unlock()
				s.sftpLiveAdd(-1)
				continue
			}
			s.sftpServes.Add(1)
			s.mu.Unlock()
			go func() {
				defer s.sftpServes.Done()
				defer s.sftpLiveAdd(-1)
				s.serveSFTP(ch, root)
			}()
		default:
			req.Reply(false, nil)
		}
	}
}

// shell echoes input until EOF. A complete line "flood <N>" (after the
// echo) writes N bytes of output, blocking on the SSH window like any
// writer, then "FLOOD-DONE". Input is read serially, so anything typed
// during a flood echoes after it.
func shell(ch ssh.Channel) {
	buf := make([]byte, 4096)
	var line []byte
	for {
		n, err := ch.Read(buf)
		if n > 0 {
			ch.Write(buf[:n])
			for _, b := range buf[:n] {
				if b != '\r' && b != '\n' {
					if len(line) < 256 {
						line = append(line, b)
					}
					continue
				}
				f := strings.Fields(string(line))
				line = line[:0]
				if len(f) == 2 && f[0] == "flood" {
					if size, err := strconv.Atoi(f[1]); err == nil && size >= 0 {
						flood(ch, size)
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func flood(w io.Writer, n int) {
	row := strings.Repeat("y", 78) + "\r\n"
	block := []byte(strings.Repeat(row, 32768/len(row)))
	for n > 0 {
		b := block[:min(n, len(block))]
		if _, err := w.Write(b); err != nil {
			return
		}
		n -= len(b)
	}
	io.WriteString(w, "\r\nFLOOD-DONE\r\n")
}
