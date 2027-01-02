// Package view is the app's state and its native views.
package view

import (
	"github.com/egoist/mygo/ui"
	"github.com/lang315/sshgate/app/model"
)

// MouseButton is a button only the pointer presses: a ui.Button takes the
// focus and Enter or Space press it, so a decisive button is a row that
// never takes the focus. It reports a click only while enabled; disabled
// is set before the click is read.
func MouseButton(c *ui.Context, label string, enabled bool) bool {
	return mouseButtonNamed(c, label, label, enabled)
}

// mouseButtonNamed is MouseButton showing text, named name: the delete
// dialog's "Delete" is "Delete for good", apart from the toolbar's Delete.
func mouseButtonNamed(c *ui.Context, text, name string, enabled bool) bool {
	t := c.Theme()
	b := ui.Row(c).Role(ui.RoleButton).Label(name).Padding(6, 12).Radius(6).Border(1, t.Border).Disabled(!enabled)
	b.Children(func() { ui.Text(c, text) })
	return enabled && b.Clicked()
}

// tone is what a decision button shows once enabled; disabled, every tone
// looks like a plain MouseButton.
type tone int

const (
	toneNeutral tone = iota
	toneOk
	toneAccent
	toneDanger
	toneDangerFill
)

// decisionButton is mouseButtonNamed that takes its tone only once enabled:
// a border and text in the tone's colour, or for toneDangerFill a filled
// Deny-style button.
func decisionButton(c *ui.Context, text, name string, enabled bool, t tone) bool {
	if !enabled || t == toneNeutral {
		return mouseButtonNamed(c, text, name, enabled)
	}
	p := tok(c)
	b := ui.Row(c).Role(ui.RoleButton).Label(name).Padding(6, 12).Radius(radiusControl)
	if t == toneDangerFill {
		fill := p.DangerFill
		if b.Pressed() {
			fill = p.DangerFillPressed
		} else if b.Hovered() {
			fill = p.DangerFillHover
		}
		b.Border(1, fill).Background(fill).Children(func() { ui.Text(c, text).TextColor(p.DangerText) })
		return b.Clicked()
	}
	col := map[tone]ui.Color{toneOk: p.Ok, toneAccent: p.Accent, toneDanger: p.Danger}[t]
	b.Border(1, col).Children(func() { ui.Text(c, text).TextColor(col) })
	return b.Clicked()
}

// delay makes the buttons that decide something wait AllowDelay after what
// they decide on showed, showed again, or changed, so a click meant for what
// was under the pointer before does not press them. The zero value is ready.
type delay struct {
	lc    *model.ListChanges
	build int // the last build that showed it
}

// guard reports whether d has passed. Every build that shows what d guards
// calls it, with a key of what the person reads there; a build that does not
// restarts the delay. It asks for a redraw when the delay ends.
func (a *App) guard(c *ui.Context, d *delay, key string) bool {
	now := a.Now()
	if d.lc == nil || d.build < a.builds-1 {
		d.lc = model.NewListChanges(key, now)
	}
	d.build = a.builds
	d.lc.SetKey(key, now)
	ok := model.TrustEnabled(d.lc.At, now)
	if !ok {
		c.After(d.lc.At.Add(model.AllowDelay).Sub(now))
	}
	return ok
}

// deleteState is the open question whether to delete name for good.
type deleteState struct {
	name string
	wait delay
}

// confirmDelete asks it: Cancel has the focus, so Enter and Esc keep name,
// and button is mouse-only and waits, so a double click cannot press it. It
// answers 0 while the dialog is open, then 1 to delete or 2 to keep.
func (a *App) confirmDelete(c *ui.Context, del *deleteState, label, text, button string) int {
	ok := a.guard(c, &del.wait, "")
	answer := 0
	open := true
	m := modal(c.Key(label+"-"+del.name), &open, func() {
		ui.Column(c).Width(420).Gap(12).Children(func() {
			ui.Text(c, text)
			ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
				if ui.PrimaryButton(c, "Cancel").AutoFocus().Clicked() {
					answer = 2
				}
				if decisionButton(c, button, button, ok, toneDangerFill) {
					answer = 1
				}
			})
		})
	}).Label(label)
	if m.Dismissed() {
		answer = 2
	}
	return answer
}
