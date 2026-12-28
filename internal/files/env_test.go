package files

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestSetEnvAppends(t *testing.T) {
	c, _, root := remote(t)
	p := filepath.Join(root, "home", ".env")
	two := map[string]string{"PAY_PUBLIC_KEY": "pk_1", "PAY_PRIVATE_KEY": "sk/2+x="}
	for name, tc := range map[string]struct{ old, want string }{
		"plain":            {"A=1\nB='x y'\n", "A=1\nB='x y'\nPAY_PRIVATE_KEY=sk/2+x=\nPAY_PUBLIC_KEY=pk_1\n"},
		"no final newline": {"A=1", "A=1\nPAY_PRIVATE_KEY=sk/2+x=\nPAY_PUBLIC_KEY=pk_1\n"},
		"CRLF":             {"A=1\r\nB=2\r\n", "A=1\r\nB=2\r\nPAY_PRIVATE_KEY=sk/2+x=\r\nPAY_PUBLIC_KEY=pk_1\r\n"},
		"CRLF, no final":   {"A=1\r\nB=2", "A=1\r\nB=2\r\nPAY_PRIVATE_KEY=sk/2+x=\r\nPAY_PUBLIC_KEY=pk_1\r\n"},
		"mixed, last LF":   {"A=1\r\nB=2\nC=3", "A=1\r\nB=2\nC=3\nPAY_PRIVATE_KEY=sk/2+x=\nPAY_PUBLIC_KEY=pk_1\n"},
		"empty":            {"", "PAY_PRIVATE_KEY=sk/2+x=\nPAY_PUBLIC_KEY=pk_1\n"},
		"commented key":    {"# PAY_PUBLIC_KEY=\n#PAY_PRIVATE_KEY=old\n", "# PAY_PUBLIC_KEY=\n#PAY_PRIVATE_KEY=old\nPAY_PRIVATE_KEY=sk/2+x=\nPAY_PUBLIC_KEY=pk_1\n"},
		"longer names":     {"XPAY_PUBLIC_KEY=1\nPAY_PUBLIC_KEY_2=2\n", "XPAY_PUBLIC_KEY=1\nPAY_PUBLIC_KEY_2=2\nPAY_PRIVATE_KEY=sk/2+x=\nPAY_PUBLIC_KEY=pk_1\n"},
	} {
		t.Run(name, func(t *testing.T) {
			write(t, p, tc.old, 0o640)
			before, _ := os.Stat(p)
			res, err := SetEnv(context.Background(), c, "/home/.env", two)
			if err != nil || !slices.Equal(res.Added, []string{"PAY_PRIVATE_KEY", "PAY_PUBLIC_KEY"}) {
				t.Fatalf("res %+v err %v", res, err)
			}
			if got := read(t, p); got != tc.want {
				t.Fatalf("file %q, want %q", got, tc.want)
			}
			after, _ := os.Stat(p)
			if !os.SameFile(before, after) || before.Mode() != after.Mode() {
				t.Fatalf("file replaced or mode changed: %v -> %v", before.Mode(), after.Mode())
			}
		})
	}
}

func TestSetEnvFillsTheSizeCapExactly(t *testing.T) {
	c, _, root := remote(t)
	p := filepath.Join(root, "home", ".env")
	old := "A=" + strings.Repeat("x", 32<<10-len("A=\nNEW=v\n")) + "\n"
	write(t, p, old, 0o600)
	if _, err := SetEnv(context.Background(), c, "/home/.env", map[string]string{"NEW": "v"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, p); got != old+"NEW=v\n" || len(got) != 32<<10 {
		t.Fatalf("%d bytes", len(got))
	}
}

func TestSetEnvRefusalsLeaveTheFile(t *testing.T) {
	for name, tc := range map[string]struct {
		old   string
		value string // default "v"
		want  string
	}{
		"key there":            {old: "A=1\nNEW=old\n", want: "NEW is already in the file"},
		"exported key there":   {old: "  export  NEW=old\n", want: "NEW is already in the file"},
		"key there after BOM":  {old: "\ufeffNEW=old\n", want: "NEW is already in the file"},
		"key there, CRLF":      {old: "A=1\r\nNEW=\r\n", want: "NEW is already in the file"},
		"NUL byte":             {old: "A=1\x00\n", want: "NUL"},
		"too large":            {old: strings.Repeat("x", 32<<10+1), want: "32 KiB"},
		"too large with key":   {old: strings.Repeat("x", 32<<10-3), want: "32 KiB"},
		"value needs quotes":   {old: "A=1\n", value: "a b", want: "NEW"},
		"value with a quote":   {old: "A=1\n", value: "a'b", want: "NEW"},
		"value with a newline": {old: "A=1\n", value: "a\nB=2", want: "NEW"},
		"value with a dollar":  {old: "A=1\n", value: "a$b", want: "NEW"},
		"long value":           {old: "A=1\n", value: strings.Repeat("a", 8<<10+1), want: "NEW"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _, root := remote(t)
			p := filepath.Join(root, "home", ".env")
			write(t, p, tc.old, 0o600)
			if tc.value == "" {
				tc.value = "v"
			}
			_, err := SetEnv(context.Background(), c, "/home/.env", map[string]string{"NEW": tc.value})
			var ee EnvError
			if !errors.As(err, &ee) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v", err)
			}
			if len(tc.value) > 1 && strings.Contains(err.Error(), tc.value) {
				t.Fatalf("the error quotes the value: %v", err)
			}
			if got := read(t, p); got != tc.old {
				t.Fatalf("file changed: %q", got)
			}
		})
	}
}

func TestSetEnvRefusesWhatIsNotARegularFile(t *testing.T) {
	c, _, root := remote(t)
	home := filepath.Join(root, "home")
	set := func(p string) error {
		_, err := SetEnv(context.Background(), c, p, map[string]string{"NEW": "v"})
		return err
	}
	if err := set("/home"); err != ErrEnvNotRegular {
		t.Errorf("folder: %v", err)
	}
	if err := set("/home/missing"); err != ErrEnvMissing {
		t.Errorf("missing file: %v", err)
	}
	if err := set("/home/no/.env"); err != ErrEnvMissing {
		t.Errorf("missing folder: %v", err)
	}
	if ents, _ := os.ReadDir(home); len(ents) != 0 {
		t.Errorf("something was created: %v", ents)
	}
	write(t, filepath.Join(home, "real"), "A=1\n", 0o600)
	if err := os.Symlink("real", filepath.Join(home, "link")); err != nil {
		t.Skip("no symlinks here")
	}
	if err := set("/home/link"); err != ErrEnvSymlink {
		t.Errorf("symlink: %v", err)
	}
	if got := read(t, filepath.Join(home, "real")); got != "A=1\n" {
		t.Errorf("written through the link: %q", got)
	}
}

func TestSetEnvNoPermission(t *testing.T) {
	if runtime.GOOS != "windows" && os.Getuid() == 0 {
		t.Skip("root writes read-only files")
	}
	c, _, root := remote(t)
	p := filepath.Join(root, "home", ".env")
	write(t, p, "A=1\n", 0o400)
	if _, err := SetEnv(context.Background(), c, "/home/.env", map[string]string{"NEW": "v"}); err != ErrEnvPermission {
		t.Fatalf("err = %v", err)
	}
	if got := read(t, p); got != "A=1\n" {
		t.Fatalf("file %q", got)
	}
}

func TestSetEnvCancelledBeforeTheWrite(t *testing.T) {
	c, _, root := remote(t)
	p := filepath.Join(root, "home", ".env")
	write(t, p, "A=1\n", 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SetEnv(ctx, c, "/home/.env", map[string]string{"NEW": "v"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if got := read(t, p); got != "A=1\n" {
		t.Fatalf("file %q", got)
	}
}

// A server may put anything in an error's text, the bytes it was sent included.
func TestSetEnvDropsTheServersWriteErrorText(t *testing.T) {
	c, s, root := remote(t)
	write(t, filepath.Join(root, "home", ".env"), "A=1\n", 0o600)
	s.FailSFTPWrite(func(b []byte) error { return fmt.Errorf("cannot write %q", b) })
	_, err := SetEnv(context.Background(), c, "/home/.env", map[string]string{"NEW": "marker-value"})
	if err == nil || strings.Contains(err.Error(), "marker-value") || strings.Contains(err.Error(), "cannot write") {
		t.Fatalf("err = %v", err)
	}
}
