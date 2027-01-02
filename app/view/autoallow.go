package view

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lang315/sshgate/app/hubapi"
	"github.com/lang315/sshgate/app/model"
)

// confirmState is the Auto-allow dialog over the editor (Electron's
// AutoAllowDialog.tsx): what SaveConfirm asked, the refusal shown instead
// of the warnings, the root check's answer, and Enable's last error. lc
// restarts Enable's delay when what it shows moves.
type confirmState struct {
	ask       model.Confirm
	refused   string
	check     *hubapi.AutoCheck
	checkFail bool
	err       string
	lc        *model.ListChanges
	scroll    ui.ScrollState // the consent text, when the window is too small for it
	seen      float32        // how far down it has been scrolled
}

// read reports that no consent text is left below what was scrolled to.
func (cf *confirmState) read() bool {
	cf.seen = max(cf.seen, cf.scroll.Y)
	return cf.seen >= cf.scroll.MaxY-1
}

// openConfirm shows the dialog and, unless the host is refused, runs the
// hub's root check once; its reply touches only this dialog, while its hub
// runs and the ready screen shows.
func (a *App) openConfirm(s *hubapi.Server) {
	ed := a.editor
	cf := &confirmState{ask: model.SaveConfirm(s, ed.draft), refused: model.DraftRefusal(s, ed.draft)}
	ed.confirm = cf
	if cf.refused != "" {
		return
	}
	name := ed.name
	ask(a, a.whileScreen(), func(h *hubapi.Client) (hubapi.AutoCheck, error) { return h.AutoAllowCheck(context.Background(), name) }, func(r hubapi.AutoCheck, err error) {
		if ed.confirm != cf {
			return
		}
		if err != nil {
			cf.checkFail = true
		} else {
			cf.check = &r
		}
	})
}

// buildConfirm is the dialog: Cancel has the focus, so Enter and Esc
// cancel; Enable is mouse-only and waits AllowDelay after the dialog opens
// or anything it shows changes, and until all of the text has been in view.
func (a *App) buildConfirm(c *ui.Context) {
	t := c.Theme()
	ed, now := a.editor, a.Now()
	cf, d := ed.confirm, ed.draft
	remote := model.RemoteTunnels(a.tunnels, ed.name)
	key := model.DialogChangeKey(d.AutoAllow, cf.ask.RootNew, cf.ask.SudoNew, d.AutoAllowSudo, cf.check, cf.checkFail, cf.err, remote) + fmt.Sprint(cf.read())
	guard(c, &cf.lc, key, now)
	enabled := func(now time.Time) bool {
		return !ed.busy && cf.read() && model.EnableAllowed(cf.refused, cf.lc.At, now)
	}
	name := model.DisplayText(ed.name)
	title := "Auto-allow AI commands on " + name
	answer := 0 // 1 enable, 2 cancel
	open := true
	m := modal(c.Key(fmt.Sprintf("auto-%p", cf)), &open, func() { // keyed: Cancel takes the focus on each open
		ui.Column(c).Width(640).MaxHeightPercent(100).Gap(10).Children(func() {
			ui.Text(c, title).Bold().FontSize(16)
			if cf.refused != "" {
				ui.Text(c, "Auto-allow is not available here: "+model.DisplayText(cf.refused)).TextColor(t.Danger)
			} else {
				// Scrolls in a small window, so the buttons always show.
				ui.Scroll(c).Gap(10).MinHeight(0).Shrink(1).TrackScroll(&cf.scroll).Label("What auto-allow does").Children(func() {
					a.buildConfirmBody(c, cf, d, name, remote, now)
				})
				if !cf.read() {
					ui.Text(c, "Scroll down to read the rest; Enable waits for it.").Bold()
				}
				// Below the scroll: the answer comes late and must not land out of view.
				switch {
				case cf.checkFail:
					ui.Text(c, "Could not check this host's sudo access.").TextColor(t.TextMuted)
				case cf.check == nil:
					ui.Text(c, "Checking whether this account has root access…").TextColor(t.TextMuted)
				case cf.check.UID == 0 || cf.check.PasswordlessSudo:
					s := "This is root access: the AI can do anything on this host."
					if !d.AutoAllowSudo {
						s += " sudo-exec asking does not limit it."
					}
					ui.Text(c, s).TextColor(t.Danger)
				}
			}
			if cf.err != "" {
				ui.Text(c, model.DisplayText(cf.err)).TextColor(t.Danger)
			}
			ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
				if decisionButton(c, "Enable", "Enable", enabled(now), toneDanger) && enabled(a.Now()) {
					answer = 1
				}
				if ui.PrimaryButton(c, "Cancel").AutoFocus().Clicked() {
					answer = 2
				}
			})
		})
	}).Label(title)
	if m.Dismissed() {
		answer = 2
	}
	switch answer {
	case 1:
		a.saveHost()
	case 2:
		ed.confirm = nil // back to the editor, the draft kept
	}
}

// buildConfirmBody is the dialog's consent text: what stops asking (the root
// warnings with it), the risks, what still asks, and when it ends. It must
// name everything a grant covers (autoStart's callers in the hub).
func (a *App) buildConfirmBody(c *ui.Context, cf *confirmState, d model.HostDraft, name string, remote []string, now time.Time) {
	t := c.Theme()
	part := func(heading string, body func()) {
		ui.Column(c).Gap(4).Shrink(0).Children(func() {
			ui.Text(c, heading).Bold()
			body()
		})
	}
	part("Runs without asking", func() {
		ui.Text(c, "Any command this account can run on "+name+", and copying files between it and the folder the AI works in on this computer.")
		if cf.ask.RootNew {
			ui.Text(c, "Allowing root: on a root login or a su host the AI runs as root, and a command it plants can capture sudo or su passwords you type or store").TextColor(t.Danger)
		} else if d.AutoAllowRoot {
			ui.Text(c, "Root hosts are allowed here: a command the AI plants can capture sudo or su passwords you type or store.").TextColor(t.Danger)
		}
		if cf.ask.SudoNew {
			ui.Text(c, "sudo-exec will run without asking: the AI has full root on this host").TextColor(t.Danger)
		} else if d.AutoAllowSudo {
			ui.Text(c, "sudo-exec also runs without asking on this host, the same as plain exec.")
		}
	})
	part("Risks", func() {
		ui.Text(c, "It can delete or change anything this account can, by mistake or because text it read planted a command (prompt injection).")
		ui.Text(c, "It can replace files in the folder it works in, including code you later run, and copy any file there, such as .env, to this host.")
		ui.Text(c, "What commands print goes to the AI; only recognised secrets are masked.")
		ui.Text(c, "What it leaves behind (cron jobs, SSH keys, shell startup files) stays after auto-allow ends.")
		ui.Text(c, "Any program running as your user on this computer can use this access too.")
	})
	part("Still asks you", func() {
		asks := "request-secrets, opening ports, and a 3rd command or copy while 2 run. While the app is locked, these fail instead."
		if !d.AutoAllowSudo {
			asks = "sudo-exec, " + asks
		}
		ui.Text(c, asks)
	})
	if len(remote) > 0 {
		ui.Column(c).Gap(4).Padding(8, 12).Radius(8).Background(tok(c).DangerTint).Children(func() {
			ui.Text(c, "Remote tunnels running on this host reach your machine:")
			for _, r := range remote {
				ui.Text(c, model.DisplayText(r)).Font("monospace")
			}
		})
	}
	m, _ := model.AutoModeOf(d.AutoAllow)
	if m.Mode == "forever" {
		limit := ""
		if a.status != nil {
			limit = a.status.SoftLockLimit
		}
		ui.Text(c, "Until turned off").Bold()
		ui.Text(c, model.LimitText(limit)).TextColor(t.TextMuted)
	} else {
		ends := now.Add(m.Dur).Local().Format("15:04")
		c.After(now.Truncate(time.Minute).Add(time.Minute).Sub(now)) // the end time moves with the clock
		ui.Text(c, fmt.Sprintf("For %s (ends at %s)", m.Label, ends)).Bold()
		ui.Text(c, "Ends at "+ends+" or when you stop it. Locking the app, by hand or from inactivity, does not stop it: the AI keeps running on this host until then. To stop it, use Stop auto-allow and lock on the unlock screen, Stop on the host card, or Stop all auto-allow.").TextColor(t.TextMuted)
	}
}

// buildPaused is the paused banner (Electron's AutoAllowPaused), on the
// Hosts tab and in the AI column: after an unlock, forever grants wait for
// Resume. Resume is mouse-only and waits AllowDelay after this banner shows
// or its hosts change; *lc is this placement's delay. Stop is a plain button.
func (a *App) buildPaused(c *ui.Context, lc **model.ListChanges) {
	hosts := model.PausedHosts(a.servers)
	if len(hosts) == 0 {
		*lc = nil
		return
	}
	now := a.Now()
	key := strings.Join(hosts, "\n")
	ok := guard(c, lc, key, now)
	names := make([]string, len(hosts))
	for i, h := range hosts {
		names[i] = model.DisplayText(h)
	}
	sudo := ""
	for _, s := range a.servers {
		if s.AutoAllowSudo && slices.Contains(hosts, s.Name) {
			sudo += ", " + model.DisplayText(s.Name)
		}
	}
	if sudo != "" {
		sudo = " sudo-exec too on " + sudo[2:] + "."
	}
	ui.Row(c).Gap(8).Padding(8, 12).Radius(8).Background(tok(c).WaitTint).Role(ui.RoleStatus).Children(func() {
		ui.Text(c, "Auto-allow is paused on "+strings.Join(names, ", ")+". Once resumed, the AI runs commands and copies files there without asking, also while the app is locked."+sudo).Grow(1)
		if decisionButton(c, "Resume", "Resume", ok, toneAccent) && model.TrustEnabled((*lc).At, a.Now()) {
			a.setAuto(hosts, "forever", "resume")
		}
		if ui.Button(c, "Stop").Clicked() {
			a.setAuto(hosts, "off", "stop")
		}
	})
}
