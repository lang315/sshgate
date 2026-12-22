//go:build unix

package view

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/lang315/sshgate/app/internal/hubtest"
)

// A typed reveal on a real hub shows the value.
func TestFlowRevealTyped(t *testing.T) {
	f := flow(t)
	f.tt.SetSize(1000, 900) // the whole editor in view: the Tester clicks where an element is
	f.unlock()
	f.editBox()
	f.until(func() bool { return f.tt.HasText("Show") }, "the Show button")
	f.click("Show Password")
	f.until(func() bool { return f.tt.Focused("Master password") }, "the dialog")
	f.tt.Type(hubtest.Password)
	f.tt.Key(0, ui.KeyEnter)
	f.until(func() bool { r := f.a.editor.reveal; return r == nil || r.value != "" || r.err != "" }, "the answer")
	f.tt.Frame()
	if !f.tt.HasText("testpass") { // the password sshtestd saves for "box"
		t.Fatalf("value not shown: %q", f.tt.Texts())
	}
}
