//go:build !unix

package files

import (
	"errors"
	"io"
	"net"
	"syscall"

	"github.com/pkg/sftp"
)

// io.EOF: pkg/sftp's "failed to send packet: EOF", a write to a closed channel.
func isFatal(err error) bool {
	return err != nil && (errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, sftp.ErrSSHFxNoConnection) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ENOSPC))
}
