package hub

import (
	"context"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/files"
)

// An extra channel is opened on the connection the job's own channel is on.
// Once that connection is gone the open fails; it never redials (which would
// also leak a connection nothing closes).
func TestJobSplitExtraOpenNeverRedials(t *testing.T) {
	needSplit(t)
	defer files.SetSplitMinForTest(1 << 20)()
	fx := filesHub(t)
	src, _ := splitSource(t, 3<<20)
	plan(t, fx, map[string]any{"id": "s7", "server": "fs", "op": "upload", "sources": []string{src}, "dest": "/home"})
	base := fx.srv.SFTPOpens()
	gate := make(chan struct{})
	fx.srv.GateSFTP(gate)
	if err := fx.c.Call(context.Background(), "files.run", map[string]any{"id": "s7", "conflict": "skip"}, nil); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, "the extra channels", func() bool { return fx.srv.SFTPOpens()-base == 3 }) {
		return
	}
	var channels func(context.Context) (any, error)
	fx.h.files.mu.Lock()
	for e := range fx.h.files.all {
		if j, ok := e.(*fileJob); ok && j.id == "s7" {
			ch := j.plan.Channels
			channels = func(ctx context.Context) (any, error) { return ch(ctx) }
		}
	}
	fx.h.files.mu.Unlock()
	if channels == nil {
		t.Fatal("job not found")
	}
	fx.h.Registry().Close("fs") // the job's connection is gone
	conns := fx.srv.Conns()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if c, err := channels(ctx); err == nil {
		t.Fatalf("an extra channel opened after the connection closed: %v", c)
	}
	if n := fx.srv.Conns(); n != conns {
		t.Fatalf("the server saw %d new connections; an extra open must never dial", n-conns)
	}
	close(gate)
	waitNote(t, fx.notes, "files.done", "s7") // the job fails with its connection
}
