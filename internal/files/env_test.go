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

	"github.com/lang315/sshgate/internal/sshx/sshtest"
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
		"key set twice":            {old: "NEW=1\nA=1\nexport NEW = 2\n", want: "NEW is set twice"},
		"open single quote":        {old: "NEW='abc\nrest'\n", want: "NEW opens a quote"},
		"open double quote":        {old: "  NEW = \"abc\n", want: "NEW opens a quote"},
		"escaped closing":          {old: "NEW=\"abc\\\"\n", want: "NEW opens a quote"},
		"key inside a quote":       {old: "NOTE=\"usage:\nNEW=example\n\"\n", want: "NEW is inside a multiline quoted value"},
		"key inside and outside":   {old: "NEW=1\nNOTE='a\nexport NEW = 2\n'\n", want: "NEW is inside a multiline quoted value"},
		"key on the closing line":  {old: "NOTE=\"a\r\nNEW=2\"\r\n", want: "NEW is inside a multiline quoted value"},
		"quote never closes":       {old: "A=1\nNOTE=\"abc\nB=2\n", want: "NOTE opens a quote that never closes"},
		"never closes, key above":  {old: "NEW=1\nNOTE='abc\n", want: "NOTE opens a quote that never closes"},
		"escaped quote stays open": {old: "NOTE=\"a\nb\\\"\n", want: "NOTE opens a quote that never closes"},
		"odd name never closes":    {old: "not a name: hunter2 = \"abc\n", want: "line 1 opens a quote that never closes"},
		"too large replaced":       {old: "NEW=1\nA=" + strings.Repeat("x", 32<<10-10) + "\n", value: strings.Repeat("v", 20), want: "32 KiB"},
		"NUL byte":                 {old: "A=1\x00\n", want: "NUL"},
		"too large":                {old: strings.Repeat("x", 32<<10+1), want: "32 KiB"},
		"too large with key":       {old: strings.Repeat("x", 32<<10-3), want: "32 KiB"},
		"value with a quote":       {old: "A=1\n", value: "a'b", want: "NEW"},
		"value with a newline":     {old: "A=1\n", value: "a\nB=2", want: "NEW"},
		"value with a control":     {old: "A=1\n", value: "a\x1bb", want: "NEW"},
		"long value":               {old: "A=1\n", value: strings.Repeat("a", 8<<10+1), want: "NEW"},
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
	if err := set("/home/no/.env"); err != ErrEnvNoFolder {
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

func TestSetEnvReplaces(t *testing.T) {
	c, _, root := remote(t)
	p := filepath.Join(root, "home", ".env")
	for name, tc := range map[string]struct {
		old, want       string
		added, replaced []string
	}{
		"in place":                      {"A=1\nKEY=old\nB=2\n", "A=1\nKEY=new\nB=2\n", nil, []string{"KEY"}},
		"spaces and export kept":        {"  export  KEY=old\n", "  export  KEY=new\n", nil, []string{"KEY"}},
		"export and a tab":              {"export\tKEY=old\n", "export\tKEY=new\n", nil, []string{"KEY"}},
		"blanks around =":               {"KEY = old\nA=1\n", "KEY=new\nA=1\n", nil, []string{"KEY"}},
		"tabs around =":                 {"\texport KEY\t=\told # note\n", "\texport KEY=new\n", nil, []string{"KEY"}},
		"commented line stays":          {"# KEY=old\nKEY=old\n", "# KEY=old\nKEY=new\n", nil, []string{"KEY"}},
		"BOM and CRLF":                  {"\ufeffKEY=old\r\nA=1\r\n", "\ufeffKEY=new\r\nA=1\r\n", nil, []string{"KEY"}},
		"no final newline":              {"A=1\nKEY=a much longer old value", "A=1\nKEY=new", nil, []string{"KEY"}},
		"closed quotes":                 {"KEY='old value' # c\nB=\"open\"\n", "KEY=new\nB=\"open\"\n", nil, []string{"KEY"}},
		"multiline value kept":          {"PEM=\"-----BEGIN\nab\\\"c=\n-----END\"\nKEY=old\n", "PEM=\"-----BEGIN\nab\\\"c=\n-----END\"\nKEY=new\n", nil, []string{"KEY"}},
		"added after a multiline value": {"PEM='a\r\nb='\r\n", "PEM='a\r\nb='\r\nKEY=new\r\n", []string{"KEY"}, nil},
		"quote in a comment":            {"# X=\"\nKEY=old\n", "# X=\"\nKEY=new\n", nil, []string{"KEY"}},
		"escaped quote inside":          {"KEY=\"a\\\"b\"\n", "KEY=new\n", nil, []string{"KEY"}},
	} {
		t.Run(name, func(t *testing.T) {
			write(t, p, tc.old, 0o640)
			before, _ := os.Stat(p)
			res, err := SetEnv(context.Background(), c, "/home/.env", map[string]string{"KEY": "new"})
			if err != nil || res.Created || !slices.Equal(res.Added, tc.added) || !slices.Equal(res.Replaced, tc.replaced) {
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

func TestSetEnvReplacesAndAddsAndQuotes(t *testing.T) {
	c, _, root := remote(t)
	p := filepath.Join(root, "home", ".env")
	write(t, p, "OLD=1\n", 0o600)
	res, err := SetEnv(context.Background(), c, "/home/.env", map[string]string{"OLD": "p$ss word", "NEW": "a\\b#\"c", "PLAIN": "a_-./:@%+=,9"})
	if err != nil || !slices.Equal(res.Added, []string{"NEW", "PLAIN"}) || !slices.Equal(res.Replaced, []string{"OLD"}) {
		t.Fatalf("res %+v err %v", res, err)
	}
	if got, want := read(t, p), "OLD='p$ss word'\nNEW='a\\b#\"c'\nPLAIN=a_-./:@%+=,9\n"; got != want {
		t.Fatalf("file %q, want %q", got, want)
	}
}

func TestSetEnvCreatesAMissingFile(t *testing.T) {
	c, s, root := remote(t)
	home := filepath.Join(root, "home")
	var onTheWay []string
	s.FailSFTPWrite(func([]byte) error {
		ents, _ := os.ReadDir(home)
		for _, e := range ents {
			st, _ := os.Stat(filepath.Join(home, e.Name()))
			fi, _ := os.Stat(filepath.Join(home, e.Name(), "data"))
			onTheWay = append(onTheWay, fmt.Sprintf("%v %v", st.Mode().Perm(), fi.Mode().Perm()))
		}
		return nil
	})
	res, err := SetEnv(context.Background(), c, "/home/.env", map[string]string{"B": "x y", "A": "1"})
	if err != nil || !res.Created || !slices.Equal(res.Added, []string{"A", "B"}) || len(res.Replaced) != 0 {
		t.Fatalf("res %+v err %v", res, err)
	}
	if got := read(t, filepath.Join(home, ".env")); got != "A=1\nB='x y'\n" {
		t.Fatalf("file %q", got)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(filepath.Join(home, ".env")); fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", fi.Mode())
		}
		if !slices.Equal(onTheWay, []string{"-rwx------ -rw-------"}) {
			t.Fatalf("while writing: %v", onTheWay)
		}
	}
	if ents, _ := os.ReadDir(home); len(ents) != 1 {
		t.Fatalf("left over: %v", ents)
	}
}

func TestSetEnvCreateLeavesNothingBehind(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs folder permissions")
	}
	for name, tc := range map[string]struct {
		sabotage func(*sshtest.Server, string)
		want     error
	}{
		"no staging folder": {sabotage: func(s *sshtest.Server, _ string) { s.DenySFTP("Mkdir") }, want: ErrEnvStaging},
		"read-only folder": {sabotage: func(_ *sshtest.Server, home string) {
			os.Chmod(home, 0o500)
			t.Cleanup(func() { os.Chmod(home, 0o700) })
		}, want: ErrEnvCreatePermission},
		"chmod refused": {sabotage: func(s *sshtest.Server, _ string) { s.DenySFTP("Setstat") }},
		"write fails": {sabotage: func(s *sshtest.Server, _ string) {
			s.FailSFTPWrite(func(b []byte) error { return fmt.Errorf("cannot write %q", b) })
		}},
		"the file appeared meanwhile": {sabotage: func(s *sshtest.Server, home string) {
			s.FailSFTPWrite(func([]byte) error {
				return os.WriteFile(filepath.Join(home, ".env"), []byte("THEIRS=1\n"), 0o600)
			})
		}, want: ErrEnvChanged},
	} {
		t.Run(name, func(t *testing.T) {
			c, s, root := remote(t)
			home := filepath.Join(root, "home")
			tc.sabotage(s, home)
			_, err := SetEnv(context.Background(), c, "/home/.env", map[string]string{"KEY": "marker-value"})
			if err == nil || (tc.want != nil && err != tc.want) || strings.Contains(err.Error(), "marker") {
				t.Fatalf("err = %v", err)
			}
			ents, _ := os.ReadDir(home)
			if tc.want == ErrEnvChanged {
				if len(ents) != 1 || read(t, filepath.Join(home, ".env")) != "THEIRS=1\n" {
					t.Fatalf("theirs: %v", ents)
				}
			} else if len(ents) != 0 {
				t.Fatalf("left behind: %v", ents)
			}
		})
	}
}
