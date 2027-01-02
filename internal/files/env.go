package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/pkg/sftp"

	"github.com/lang315/sshgate/internal/config"
)

// maxEnvFile caps the file before and after the change, so the write is one
// SFTP packet: a dropped connection cannot leave half the text.
const maxEnvFile = 32 << 10

// EnvError is a refusal by SetEnv. Its text holds no value and nothing the
// server said, so the AI may see it.
type EnvError string

func (e EnvError) Error() string { return string(e) }

const (
	ErrEnvSymlink          EnvError = "the path is a symlink; name the real file"
	ErrEnvNotRegular       EnvError = "the path is not a regular file"
	ErrEnvNoFolder         EnvError = "the file's folder does not exist"
	ErrEnvPermission       EnvError = "the login user has no permission to read and write the file"
	ErrEnvCreatePermission EnvError = "the login user has no permission to create the file in its folder"
	ErrEnvStaging          EnvError = "a private staging folder cannot be made beside the file, so it was not created"
	ErrEnvTooLarge         EnvError = "the file is, or would become, larger than 32 KiB"
	ErrEnvBinary           EnvError = "the file holds a NUL byte, so it is not a text file"
	ErrEnvChanged          EnvError = "the file changed while it was being opened or created; try again"
)

// EnvResult is what SetEnv did: key names, never values.
type EnvResult struct {
	Added    []string `json:"added"`    // sorted
	Replaced []string `json:"replaced"` // sorted
	Created  bool     `json:"created"`
}

// SetEnv sets values in the .env-style file at p. An existing file is written
// in place, so it keeps its owner, mode, inode and other lines; a missing one
// is created with mode 0600. No error it returns holds a value.
func SetEnv(ctx context.Context, c *sftp.Client, p string, values map[string]string) (EnvResult, error) {
	for k, v := range values {
		if err := config.ValidateEnvValue(v); err != nil {
			return EnvResult{}, EnvError(k + ": " + err.Error())
		}
	}
	fi, err := c.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return createEnv(ctx, c, p, values)
	case err != nil:
		return EnvResult{}, envErr(err)
	case fi.Mode()&fs.ModeSymlink != 0:
		return EnvResult{}, ErrEnvSymlink
	case !fi.Mode().IsRegular():
		return EnvResult{}, ErrEnvNotRegular
	}
	f, err := c.OpenFile(p, os.O_RDWR)
	if err != nil {
		return EnvResult{}, envErr(err)
	}
	defer f.Close()
	// SFTP cannot open without following a link, so check that the handle is
	// the file Lstat saw.
	if ofi, err := f.Stat(); err != nil {
		return EnvResult{}, envErr(err)
	} else if !sameRemoteFile(fi, ofi) {
		return EnvResult{}, ErrEnvChanged
	}
	old, err := io.ReadAll(io.LimitReader(f, maxEnvFile+1))
	if err != nil {
		return EnvResult{}, envErr(err)
	}
	text, res, err := editEnv(string(old), values)
	if err != nil {
		return EnvResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return EnvResult{}, err
	}
	// From here on ctx is not looked at: a write is never left without its truncate.
	if _, err := f.WriteAt([]byte(text), 0); err != nil {
		return EnvResult{}, writeErr(err)
	}
	if err := f.Truncate(int64(len(text))); err != nil {
		return EnvResult{}, writeErr(err)
	}
	if err := f.Close(); err != nil {
		return EnvResult{}, writeErr(err)
	}
	return res, nil
}

// createEnv writes a new file inside a 0700 staging folder and moves it to p
// without replacing, so the values are at no time in a file others can open.
func createEnv(ctx context.Context, c *sftp.Client, p string, values map[string]string) (EnvResult, error) {
	text, res, err := editEnv("", values)
	if err != nil {
		return EnvResult{}, err
	}
	res.Created = true
	stage := path.Join(path.Dir(p), partName(path.Base(p)))
	if err := c.Mkdir(stage); err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return EnvResult{}, ErrEnvNoFolder
		case errors.Is(err, fs.ErrPermission):
			return EnvResult{}, ErrEnvCreatePermission
		}
		return EnvResult{}, ErrEnvStaging
	}
	part := path.Join(stage, "data")
	defer c.RemoveDirectory(stage)
	defer c.Remove(part) // runs first; finds nothing once the file has moved
	if err := makePrivate(c, stage); err != nil {
		return EnvResult{}, ErrEnvStaging
	}
	f, err := c.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return EnvResult{}, ErrEnvStaging
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return EnvResult{}, ErrEnvStaging
	}
	if err := ctx.Err(); err != nil {
		return EnvResult{}, err
	}
	if _, err := f.Write([]byte(text)); err != nil {
		return EnvResult{}, writeErr(err)
	}
	if err := f.Close(); err != nil {
		return EnvResult{}, writeErr(err)
	}
	switch err := commitRemote(c, part, p, false); {
	case errors.Is(err, errAppeared), errors.Is(err, errSymlinkDest):
		return EnvResult{}, ErrEnvChanged
	case err != nil:
		return EnvResult{}, writeErr(err)
	}
	return res, nil
}

// editEnv returns old with values set: a key's line is replaced where it
// stands, and the other keys go at the end.
func editEnv(old string, values map[string]string) (string, EnvResult, error) {
	var res EnvResult
	if len(old) > maxEnvFile {
		return "", res, ErrEnvTooLarge
	}
	if strings.ContainsRune(old, 0) {
		return "", res, ErrEnvBinary
	}
	eol := "\n"
	if i := strings.LastIndexByte(old, '\n'); i > 0 && old[i-1] == '\r' { // as the last line that has one
		eol = "\r\n"
	}
	body := strings.TrimPrefix(old, "\ufeff")
	bom := old[:len(old)-len(body)]
	lines := strings.Split(body, "\n")
	seen := map[string]bool{}
	var quote byte // of a value some line above opened and none has closed
	var opener string
	for i, line := range lines {
		text := strings.TrimSuffix(line, "\r")
		prefix, k, rest := envLine(text)
		if quote != 0 {
			// A reader with multiline values takes this line as part of one,
			// another reader as a line of its own: a key here is not guessed.
			if _, ok := values[k]; ok {
				return "", res, EnvError(k + " is inside a multiline quoted value")
			}
			if closesQuote(text, quote) {
				quote = 0
			}
			continue
		}
		v, ok := values[k]
		if !ok {
			if q := openQuote(rest); q != 0 && !strings.HasPrefix(strings.TrimLeft(text, " \t"), "#") {
				quote, opener = q, fmt.Sprintf("line %d", i+1)
				if envName.MatchString(k) { // any other text may itself be a secret
					opener = k
				}
			}
			continue
		}
		if seen[k] {
			return "", res, EnvError(k + " is set twice in the file")
		}
		seen[k] = true
		if openQuote(rest) != 0 {
			return "", res, EnvError(k + " opens a quote that does not close on its line")
		}
		lines[i] = prefix + envAssign(k, v) + line[len(text):]
	}
	if quote != 0 { // an appended key would land inside it
		return "", EnvResult{}, EnvError(opener + " opens a quote that never closes")
	}
	var b strings.Builder
	b.WriteString(bom + strings.Join(lines, "\n"))
	for _, k := range slices.Sorted(maps.Keys(values)) {
		if seen[k] {
			res.Replaced = append(res.Replaced, k)
			continue
		}
		if len(res.Added) == 0 && old != "" && !strings.HasSuffix(old, "\n") {
			b.WriteString(eol)
		}
		res.Added = append(res.Added, k)
		b.WriteString(envAssign(k, values[k]) + eol)
	}
	if b.Len() > maxEnvFile {
		return "", EnvResult{}, ErrEnvTooLarge
	}
	return b.String(), res, nil
}

func envAssign(k, v string) string {
	if config.EnvQuoted(v) {
		v = "'" + v + "'"
	}
	return k + "=" + v
}

// envLine splits a line that sets a key into the leading blanks and "export ",
// the key, and what follows the "=". For a comment or any other line the key
// is no valid key name.
func envLine(line string) (prefix, key, rest string) {
	s := strings.TrimLeft(line, " \t")
	if after, ok := strings.CutPrefix(s, "export"); ok && after != "" && (after[0] == ' ' || after[0] == '\t') {
		s = strings.TrimLeft(after, " \t")
	}
	k, rest, ok := strings.Cut(s, "=")
	if !ok {
		return "", "", ""
	}
	return line[:len(line)-len(s)], strings.TrimRight(k, " \t"), rest
}

// envName is a key name fit to show in a refusal.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)

// openQuote returns the quote a value starts and its line does not close, else
// 0. Replacing its first line would leave the rest of it behind.
func openQuote(v string) byte {
	v = strings.TrimLeft(v, " \t")
	if v == "" || (v[0] != '\'' && v[0] != '"') || closesQuote(v[1:], v[0]) {
		return 0
	}
	return v[0]
}

// closesQuote reports whether s ends a value quoted with q. A backslash
// escapes a double quote only, as in a shell.
func closesQuote(s string, q byte) bool {
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && q == '"':
			i++
		case s[i] == q:
			return true
		}
	}
	return false
}

func envErr(err error) error {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return ErrEnvPermission
	case errors.Is(err, fs.ErrNotExist):
		return ErrEnvChanged // it was there a moment ago
	}
	return err
}

// writeErr is envErr for a call after the values went out: the server chooses
// a status error's text and could quote them, so only its code is kept.
func writeErr(err error) error {
	var se *sftp.StatusError
	if errors.As(err, &se) {
		return fmt.Errorf("the write failed with SFTP status %d", se.Code)
	}
	return envErr(err)
}
