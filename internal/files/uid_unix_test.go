//go:build !windows

package files

import (
	"io/fs"
	"syscall"
	"testing"
)

func fileUID(t *testing.T, fi fs.FileInfo) uint32 {
	t.Helper()
	return fi.Sys().(*syscall.Stat_t).Uid
}
