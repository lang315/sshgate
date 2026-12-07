package files

import (
	"io/fs"
	"testing"
)

func fileUID(t *testing.T, fi fs.FileInfo) uint32 { return 0 }
