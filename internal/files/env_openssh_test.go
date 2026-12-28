package files

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"
	"golang.org/x/crypto/ssh"
)

// OpenSSH's own sftp-server: the in-process one cannot show that the owner
// and group stay. The login user may write the file but does not own it.
func TestSetEnvOnOpenSSHKeepsOwnerModeAndInode(t *testing.T) {
	if testing.Short() {
		t.Skip("integration")
	}
	ctx := context.Background()
	ct, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true, ContainerRequest: testcontainers.ContainerRequest{
		Image: "lscr.io/linuxserver/openssh-server:latest", ExposedPorts: []string{"2222/tcp"},
		Env:        map[string]string{"PASSWORD_ACCESS": "true", "USER_NAME": "test", "USER_PASSWORD": "testpass"},
		WaitingFor: wait.ForListeningPort("2222/tcp").WithStartupTimeout(60 * time.Second),
	}})
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	defer ct.Terminate(ctx)
	sh := func(cmd string) string {
		t.Helper()
		code, r, err := ct.Exec(ctx, []string{"sh", "-c", cmd}, tcexec.Multiplexed())
		if err != nil || code != 0 {
			t.Fatalf("%s: %v code %d", cmd, err, code)
		}
		b, _ := io.ReadAll(r)
		return string(b)
	}
	host, _ := ct.Host(ctx)
	port, _ := ct.MappedPort(ctx, "2222")
	cfg := &ssh.ClientConfig{User: "test", Auth: []ssh.AuthMethod{ssh.Password("testpass")}, HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second}
	var conn *ssh.Client
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(250 * time.Millisecond) { // the port answers before sshd does
		if conn, err = ssh.Dial("tcp", net.JoinHostPort(host, port.Port()), cfg); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	defer conn.Close()
	c, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	sh(`mkdir -p /srv/shop && printf 'A=1\nB=2' > /srv/shop/.env && chown "0:$(id -g test)" /srv/shop/.env && chmod 664 /srv/shop/.env`)
	const stat = `stat -c '%i %u %g %a' /srv/shop/.env`
	before := sh(stat)
	if _, err := SetEnv(ctx, c, "/srv/shop/.env", map[string]string{"PAY_KEY": "v1"}); err != nil {
		t.Fatal(err)
	}
	if after := sh(stat); after != before || !strings.Contains(after, " 0 ") {
		t.Fatalf("inode, owner, group, mode: %q -> %q", before, after)
	}
	if got := sh("cat /srv/shop/.env"); got != "A=1\nB=2\nPAY_KEY=v1\n" {
		t.Fatalf("file %q", got)
	}
	// A shorter value: the file shrinks, and is still the same file.
	sh(`printf 'A=1\nLONG = a-much-longer-old-value\nB=2\n' > /srv/shop/.env`)
	res, err := SetEnv(ctx, c, "/srv/shop/.env", map[string]string{"LONG": "x"})
	if err != nil || len(res.Replaced) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if after := sh(stat); after != before {
		t.Fatalf("after a shorter replacement: %q -> %q", before, after)
	}
	if got := sh("cat /srv/shop/.env"); got != "A=1\nLONG=x\nB=2\n" {
		t.Fatalf("file %q", got)
	}

	// A missing file is made by the login user, 0600, with nothing left beside it.
	sh(`mkdir -p /srv/new && chown "$(id -u test):$(id -g test)" /srv/new && chmod 755 /srv/new`)
	if res, err := SetEnv(ctx, c, "/srv/new/.env", map[string]string{"KEY": "a b"}); err != nil || !res.Created {
		t.Fatalf("%+v %v", res, err)
	}
	if got := sh(`stat -c '%U %a' /srv/new/.env; ls -A /srv/new; cat /srv/new/.env`); got != "test 600\n.env\nKEY='a b'\n" {
		t.Fatalf("created %q", got)
	}
	if _, err := SetEnv(ctx, c, "/srv/shop/new.env", map[string]string{"KEY": "v"}); err != ErrEnvCreatePermission {
		t.Fatalf("no permission to create: %v", err)
	}

	sh("chmod 600 /srv/shop/.env")
	if _, err := SetEnv(ctx, c, "/srv/shop/.env", map[string]string{"OTHER": "v"}); err != ErrEnvPermission {
		t.Fatalf("no permission: %v", err)
	}
}
