//go:build unix

package view

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lang315/sshgate/app/internal/hubtest"
)

// A typed reveal on a real hub shows the value.
func TestFlowRevealTyped(t *testing.T) {
	f := flow(t)
	f.tt.SetPreferences(ui.Preferences{})
	f.a.Now = time.Now
	f.unlock()
	f.click("Edit box")
	f.until(func() bool { return f.tt.HasText("Show") }, "the Show button")
	f.click("Show Password")
	f.until(func() bool { return f.tt.Focused("Master password") }, "the dialog")
	f.tt.Type(hubtest.Password)
	f.tt.Key(0, ui.KeyEnter)
	f.until(func() bool { r := f.a.editor.reveal; return r == nil || r.value != "" || r.err != "" }, "the answer")
	for range 5 {
		f.tt.Advance(100 * time.Millisecond)
		f.tt.flush()
	}
	if !f.tt.HasText("testpass") { // the password sshtestd saves for "box"
		t.Fatalf("value not shown: %q", f.tt.Texts())
	}
}
