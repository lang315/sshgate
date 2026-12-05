package hub

import (
	"testing"

	"github.com/lang315/sshgate/internal/files"
)

// setSplit makes uploads of a file of size bytes or more use n channels for
// the rest of the test (n 1 sends it whole, as before the split existed; 0
// leaves the shipped constants).
func setSplit(t *testing.T, size, n int) {
	t.Helper()
	if n == 0 {
		return
	}
	if n == 1 {
		t.Cleanup(files.SetSplitForTest(1<<62, 4))
		return
	}
	t.Cleanup(files.SetSplitForTest(int64(size), n))
}
