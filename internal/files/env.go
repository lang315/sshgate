package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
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
	ErrEnvSymlink    EnvError = "the path is a symlink; name the real file"
	ErrEnvNotRegular EnvError = "the path is not a regular file"
	ErrEnvMissing    EnvError = "the file or its folder does not exist"
	ErrEnvPermission EnvError = "the login user has no permission to read and write the file"
	ErrEnvTooLarge   EnvError = "the file is, or would become, larger than 32 KiB"
	ErrEnvBinary     EnvError = "the file holds a NUL byte, so it is not a text file"
	ErrEnvChanged    EnvError = "the file changed while it was being opened; try again"
)

// EnvResult is what SetEnv did: key names, never values.
type EnvResult struct {
	Added []string `json:"added"` // sorted
}

// SetEnv adds values to the existing .env-style file at p, in place, so it
// keeps its owner, mode, inode and other lines. A key that is already there
// is refused. No error it returns holds a value.
func SetEnv(ctx context.Context, c *sftp.Client, p string, values map[string]string) (EnvResult, error) {
	for k, v := range values {
		if err := config.ValidateEnvValue(v); err != nil {
			return EnvResult{}, EnvError(k + ": " + err.Error())
		}
	}
	fi, err := c.Lstat(p)
	switch {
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
	text, added, err := addEnv(string(old), values)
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
	return EnvResult{Added: added}, nil
}

// addEnv returns old with values appended, and the keys in the order written.
func addEnv(old string, values map[string]string) (string, []string, error) {
	if len(old) > maxEnvFile {
		return "", nil, ErrEnvTooLarge
	}
	if strings.ContainsRune(old, 0) {
		return "", nil, ErrEnvBinary
	}
	for line := range strings.SplitSeq(strings.TrimPrefix(old, "\ufeff"), "\n") {
		if _, ok := values[envKey(line)]; ok {
			return "", nil, EnvError(envKey(line) + " is already in the file")
		}
	}
	eol := "\n"
	if i := strings.LastIndexByte(old, '\n'); i > 0 && old[i-1] == '\r' { // as the last line that has one
		eol = "\r\n"
	}
	var b strings.Builder
	b.WriteString(old)
	if old != "" && !strings.HasSuffix(old, "\n") {
		b.WriteString(eol)
	}
	keys := slices.Sorted(maps.Keys(values))
	for _, k := range keys {
		b.WriteString(k + "=" + values[k] + eol)
	}
	if b.Len() > maxEnvFile {
		return "", nil, ErrEnvTooLarge
	}
	return b.String(), keys, nil
}

// envKey is the key a line sets, after leading blanks and "export "; for a
// comment or any other line it is no valid key name.
func envKey(line string) string {
	line = strings.TrimLeft(line, " \t")
	if rest, ok := strings.CutPrefix(line, "export "); ok {
		line = strings.TrimLeft(rest, " \t")
	}
	k, _, ok := strings.Cut(line, "=")
	if !ok {
		return ""
	}
	return k
}

func envErr(err error) error {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return ErrEnvPermission
	case errors.Is(err, fs.ErrNotExist):
		return ErrEnvMissing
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
