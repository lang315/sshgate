package hub

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lang315/sshgate/internal/files"
)

// Two large files of one download job both get the full 3 extra channels: the
// first file's extras must have returned their budget by the time the second
// file takes the split slot.
func TestJobSplitDownloadTwoFilesBothSplit(t *testing.T) {
	defer files.SetSplitMinForTest(1 << 20)()
	old := progressEvery
	progressEvery = 0
	t.Cleanup(func() { progressEvery = old })
	fx := filesHub(t)
	splitRemote(t, fx, 2<<20)
	b, _ := splitSource(t, 2<<20)
	if err := os.Rename(b, filepath.Join(fx.root, "home", "big2.bin")); err != nil {
		t.Fatal(err)
	}
	runs := 20
	if testing.Short() {
		runs = 3
	}
	short := 0
	for i := 0; i < runs; i++ {
		id := fmt.Sprint("dtwo", i)
		plan(t, fx, map[string]any{"id": id, "server": "fs", "op": "download", "sources": []string{"/home/big.bin", "/home/big2.bin"}, "dest": t.TempDir()})
		base := fx.srv.SFTPOpens()
		runCollect(t, fx, id, "skip")
		if n := fx.srv.SFTPOpens() - base; n != 6 {
			short++
			t.Logf("run %d: %d extra channels for two files, want 6", i, n)
		}
	}
	t.Logf("%d of %d runs below 6", short, runs)
	if short != 0 {
		t.Fatalf("%d of %d runs: the second file got fewer than 3 extras", short, runs)
	}
}
