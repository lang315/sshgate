package view

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/lang315/sshgate/app/hubapi"
	"github.com/lang315/sshgate/app/model"
)

// secretForm is what one secrets card holds: a value and a focus handle per
// key, in the request's order. It is the only place the app keeps them.
type secretForm struct {
	seq    int // keys the fields: a new form never gets a dropped one's Undo history
	values []string
	fields []ui.Handle
}

func (a *App) secretForm(id string, n int) *secretForm {
	if a.secrets == nil {
		a.secrets = map[string]*secretForm{}
	}
	f := a.secrets[id]
	if f == nil {
		a.secretSeq++
		f = &secretForm{seq: a.secretSeq, values: make([]string, n), fields: make([]ui.Handle, n)}
		a.secrets[id] = f
	}
	return f
}

// typed is the values by key, without surrounding whitespace, and whether
// every field has one.
func (f *secretForm) typed(keys []string) (map[string]string, bool) {
	out, all := make(map[string]string, len(keys)), true
	for i, k := range keys {
		out[k] = strings.TrimSpace(f.values[i])
		all = all && out[k] != ""
	}
	return out, all
}

// secretFields is one password field per key. Enter moves to the next one
// and neither writes nor denies. The line under a field is there with or
// without its note: a list that changed height would restart the Write delay.
func (a *App) secretFields(c *ui.Context, r hubapi.Request, f *secretForm) {
	server := model.DisplayText(r.Server)
	for i, k := range r.Secrets.Keys {
		ui.Text(c, model.DisplayText(k)).Font("monospace")
		in := ui.TextInput(c.Key(fmt.Sprintf("secret-%d-%s", f.seq, k)), &f.values[i]).Password().Placeholder("Value").
			Label(model.DisplayText(k) + " for " + server).Bind(&f.fields[i])
		note := ""
		if model.EnvQuoted(strings.TrimSpace(f.values[i])) {
			note = "written in single quotes"
		}
		ui.Text(c, note).TextColor(c.Theme().TextMuted)
		if in.Submitted() && i+1 < len(f.fields) {
			f.fields[i+1].Focus()
		}
		if in.Shortcut(0, ui.KeyEscape) {
			a.focusActive()
		}
	}
}
