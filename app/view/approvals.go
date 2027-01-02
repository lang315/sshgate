package view

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lang315/sshgate/app/hubapi"
	"github.com/lang315/sshgate/app/model"
)

// colState is the AI requests column's own state: what moved its list
// last (for the Allow delay), and each request's reason text.
type colState struct {
	lc      *model.ListChanges
	listH   ui.Handle
	scroll  ui.ScrollState
	feed    ui.ScrollState // the Auto-allowed list's own scroll
	lastY   float32
	reasons map[string]*string
	reasonH map[string]*ui.Handle // each reason field's focus, for Cmd+Shift+A
	mounted bool
	seen    map[string]bool // requests the column has shown; one not in it is arriving
	fading  map[string]int  // arriving requests: frames into their fade
}

// approvalsChord is the shortcut from a terminal to the AI requests:
// Cmd+Shift+A on macOS, Ctrl+Shift+A elsewhere (Electron's approvalsKey).
// mygo matches it by key position on a layout that does not type an A.
func approvalsChord(goos string) ui.Modifiers {
	if goos == "darwin" {
		return ui.Super | ui.Shift
	}
	return ui.Ctrl | ui.Shift
}

// focusApprovals opens the AI column and focuses the oldest request's
// reason field; a collapsed column builds it first, and the focus waits.
func (a *App) focusApprovals() {
	a.aiOpen = true
	if len(a.items) > 0 {
		a.reasonHandle(a.items[0].Request.ID).Focus()
	}
}

func (a *App) reasonHandle(id string) *ui.Handle {
	if a.col.reasonH == nil {
		a.col.reasonH = map[string]*ui.Handle{}
	}
	h := a.col.reasonH[id]
	if h == nil {
		h = new(ui.Handle)
		a.col.reasonH[id] = h
	}
	return h
}

// segments draws a command or stdin with its non-ASCII runs marked; a
// marked run goes through DisplayText so a bidi or zero-width character
// shows as its \uXXXX escape, never raw.
func segments(c *ui.Context, segs []model.Segment) {
	p := tok(c)
	spans := make([]ui.Span, 0, len(segs))
	for _, s := range segs {
		sp := ui.Span{Text: s.Text}
		if s.NonASCII {
			sp.Text, sp.Color, sp.Underline = model.DisplayText(s.Text), p.Danger, true
		}
		spans = append(spans, sp)
	}
	ui.RichText(c, spans...).Font("monospace").Selectable()
}

// codeBlock draws what the AI sent (a command, a path, stdin) on the
// terminal's own background.
func codeBlock(c *ui.Context, children func()) {
	termBlock(c, 8).Gap(4).Children(children)
}

// termBlock is a column on the terminal's own background with a Line
// outline, so it reads on a surface that shares TermBg (the light theme's).
func termBlock(c *ui.Context, padV float32) ui.Element {
	p := tok(c)
	return ui.Column(c).Padding(padV, 10).Radius(radiusControl).Border(1, p.Line).Background(p.TermBg).TextColor(p.TermFg)
}

// allowButton is the Allow decision button: outlined in Ok once enabled.
func allowButton(c *ui.Context, enabled bool) bool {
	return decisionButton(c, "Allow", "Allow", enabled, toneOk)
}

func (a *App) buildColumn(c *ui.Context) {
	t := c.Theme()
	now := a.Now()
	ids := make([]string, len(a.items))
	for i, it := range a.items {
		ids[i] = it.Request.ID
	}
	key := strings.Join(ids, "\n")
	col := &a.col
	if !col.mounted || col.lc == nil {
		col.lc, col.mounted, col.lastY = model.NewListChanges(key, now), true, col.scroll.Y
		col.seen, col.fading = map[string]bool{}, map[string]int{}
		for _, id := range ids {
			col.seen[id] = true
		}
	}
	live := map[string]bool{}
	for _, id := range ids {
		live[id] = true
		if !col.seen[id] {
			col.seen[id] = true
			if !c.Preferences().ReduceMotion {
				col.fading[id] = 0
			}
		}
	}
	for id := range col.seen {
		if !live[id] {
			delete(col.seen, id)
			delete(col.fading, id)
		}
	}
	if col.reasons == nil {
		col.reasons = map[string]*string{}
	}
	col.lc.SetKey(key, now)
	col.lc.SetHeight(col.listH.Bounds(c).H, now)
	if col.scroll.Y != col.lastY {
		col.lc.Touch(now)
		col.lastY = col.scroll.Y
	}
	var wait time.Duration
	for _, it := range a.items {
		wait = max(wait, model.DelayRemaining(it.ShownAt, col.lc.At, now))
	}
	if wait > 0 {
		c.After(wait)
	}

	ui.Column(c).Fill().Gap(8).Padding(12).Background(tok(c).Surface).Children(func() {
		ui.Row(c).Gap(8).Children(func() {
			title := "AI requests"
			if n := len(a.items); n > 0 {
				title += fmt.Sprintf("  %d", n)
			}
			ui.Text(c, title).Bold().Grow(1)
			if ui.Button(c, "Deny all").Disabled(len(a.items) < 2).Clicked() {
				a.denyAll()
			}
			if ui.Button(c, "").Label("Close AI requests").Children(func() { ui.Icon(c, xIcon).TextColor(tok(c).Text) }).Clicked() {
				a.aiOpen = false
				a.focusActive()
			}
		})
		ui.Text(c, "Commands wait for you unless their host is on auto-allow. Enter in the reason field denies; Allow takes a mouse click.").TextColor(t.TextMuted)
		ui.Scroll(c).Grow(1).TrackScroll(&col.scroll).Children(func() {
			ui.Column(c).Gap(10).Bind(&col.listH).Children(func() {
				if a.denyAllErr != "" {
					ui.Text(c, model.DisplayText(a.denyAllErr)).TextColor(t.Danger)
				}
				if len(a.items) == 0 {
					if a.seedErr != "" {
						ui.Text(c, "Could not load pending requests: "+model.DisplayText(a.seedErr)).TextColor(t.Danger)
					} else {
						ui.Text(c, "Nothing waiting.").TextColor(t.TextMuted)
					}
				}
				for _, it := range a.items {
					a.buildItem(c, it, now)
				}
			})
		})
		a.buildFeed(c)
	})
}

func (a *App) buildItem(c *ui.Context, it model.PendingItem, now time.Time) {
	t := c.Theme()
	p := tok(c)
	r := it.Request
	id := r.ID
	if a.col.reasons[id] == nil {
		a.col.reasons[id] = new(string)
	}
	reason := a.col.reasons[id]
	busy := a.itemBusy[id]
	card := ui.Column(c.Key(id)).Gap(6).Padding(12).Radius(radiusCard).Background(p.Raised).Border(1, p.Line)
	if r.Sudo {
		card.Border(1, p.Danger).BorderStartWidth(4) // the red left edge
	}
	if step, arriving := a.col.fading[id]; arriving {
		target := float32(0) // the first frame is transparent; the fade runs from the second
		if step > 0 {
			target = 1
		}
		a.col.fading[id] = step + 1
		v := card.Animate("arrive", target, 120*time.Millisecond)
		card.Opacity(v)
		if step > 0 && v >= 1 {
			delete(a.col.fading, id)
		} else {
			c.Invalidate()
		}
	}
	card.Children(func() {
		ui.Row(c).Gap(6).Children(func() {
			ui.Text(c, model.DisplayText(r.Server)).Bold()
			if r.Sudo {
				ui.Text(c, "SUDO").Bold().Padding(2, 8).Radius(radiusControl).Background(p.DangerTint).TextColor(p.Danger)
			}
			ui.Spacer(c)
			if !r.ReceivedAt.IsZero() {
				ui.Text(c, r.ReceivedAt.Local().Format("15:04:05")).Font("monospace").TextColor(t.TextMuted)
			}
		})
		ui.Text(c, model.DisplayText(r.Target)).Font("monospace").TextColor(t.TextMuted)
		var form *secretForm
		if s := r.Secrets; s != nil {
			ui.Text(c, "SECRETS").Bold()
			codeBlock(c, func() { segments(c, model.HighlightNonASCII(s.Path, "")) })
			if w := model.NonASCIISummary(s.Path, ""); w != "" {
				ui.Text(c, w).TextColor(t.Warning)
			}
			ui.Text(c, "replaces a key that is already there").TextColor(t.Warning)
			form = a.secretForm(id, len(s.Keys))
		} else if ports := r.Ports; ports != nil {
			ui.Text(c, "PORTS").Bold()
			codeBlock(c, func() { segments(c, model.HighlightNonASCII(ports.Dir, "")) })
			if w := model.NonASCIISummary(ports.Dir, ""); w != "" {
				ui.Text(c, w).TextColor(t.Warning)
			}
			codeBlock(c, func() {
				for _, f := range ports.Ports {
					ui.Text(c, fmt.Sprintf("127.0.0.1:%d → %d on the server", f.Local, f.Remote)).Font("monospace")
				}
			})
			ui.Text(c, "While open, any program on this computer, AI agents included, can use these ports without asking.").TextColor(t.Warning)
		} else if tr := r.Transfer; tr != nil {
			src, dst, from := tr.Local, tr.Remote, "from "+tr.Root
			if tr.Op == "download" {
				src, dst, from = tr.Remote, tr.Local, "from the server"
			}
			ui.Text(c, strings.ToUpper(model.DisplayText(tr.Op))).Bold()
			ui.Text(c, model.DisplayText(from)).Font("monospace").TextColor(t.TextMuted)
			codeBlock(c, func() {
				for _, s := range src {
					segments(c, model.HighlightNonASCII(s, ""))
				}
			})
			to := "to "
			if len(dst) > 0 {
				to += dst[0]
				if tr.Op == "download" {
					to = "to " + filepath.Join(tr.Root, dst[0])
				}
			}
			ui.Text(c, model.DisplayText(to)).Font("monospace")
			if tr.Overwrite {
				ui.Text(c, "overwrites existing files").TextColor(t.Warning)
			}
		} else {
			codeBlock(c, func() { segments(c, model.HighlightNonASCII(r.Command, "")) })
			if s := model.NonASCIISummary(r.Command, ""); s != "" {
				ui.Text(c, s).TextColor(t.Warning)
			}
		}
		if r.Stdin != "" {
			ui.Text(c, "stdin · "+model.StdinMeta(r.Stdin)).TextColor(t.TextMuted)
			codeBlock(c, func() { segments(c, model.StdinView(r.Stdin)) })
			if s := model.NonASCIISummary(r.Stdin, "\n\t"); s != "" {
				ui.Text(c, s).TextColor(t.Warning)
			}
		}
		if r.Description != "" {
			ui.Text(c, "AI's description · unverified").TextColor(t.TextMuted)
			ui.Text(c, model.DisplayText(r.Description)).MaxLines(4)
		}
		client := fmt.Sprintf("client %s (unverified)", model.DisplayText(r.Client))
		if form != nil {
			a.secretFields(c, r, form)
		} else if r.Ports == nil { // open ports have none; a secrets request's is the write's, not the wait's
			client = fmt.Sprintf("timeout %ds · %s", r.TimeoutSec, client)
		}
		ui.Text(c, client).TextColor(t.TextMuted)
		in := ui.TextInput(c.Key("why-"+id), reason).Placeholder("Reason (optional)").Label("Reason (optional)").Bind(a.reasonHandle(id))
		if in.Submitted() {
			a.decide(id, hubapi.Denied, *reason)
		}
		if in.Shortcut(0, ui.KeyEscape) {
			a.focusActive() // back to the active tab's terminal; none: stay here
		}
		ui.Row(c).Gap(8).Children(func() {
			deny := ui.Button(c, "Deny").Disabled(busy).TextColor(p.DangerText)
			// Own background, so mygo's hover and press tint no longer apply.
			fill := p.DangerFill
			if deny.Pressed() {
				fill = p.DangerFillPressed
			} else if deny.Hovered() {
				fill = p.DangerFillHover
			}
			if deny.Background(fill).Clicked() {
				a.decide(id, hubapi.Denied, *reason)
			}
			if form != nil {
				values, filled := form.typed(r.Secrets.Keys)
				enabled := filled && model.ClickAllowed(it, now, a.col.lc.At, busy)
				if decisionButton(c, "Write", "Write", enabled, toneOk) && model.ClickAllowed(it, a.Now(), a.col.lc.At, a.itemBusy[id]) {
					a.answer(id, func(h *hubapi.Client) error { return h.Fill(context.Background(), id, values) })
				}
				return
			}
			sendOK := r.Stdin == "" && r.Transfer == nil && r.Ports == nil && model.ClickAllowed(it, now, a.col.lc.At, busy)
			send := func() {
				if MouseButton(c, "Send to tab", sendOK) && model.ClickAllowed(it, a.Now(), a.col.lc.At, a.itemBusy[id]) {
					a.sendToTab(r)
				}
			}
			if r.Ports != nil {
				// No command to send.
			} else if r.Stdin != "" || r.Transfer != nil {
				ui.Row(c).Tooltip("Not available: the request has stdin or is a file transfer").Children(send)
			} else {
				send()
			}
			enabled := model.ClickAllowed(it, now, a.col.lc.At, busy)
			if allowButton(c, enabled) && model.ClickAllowed(it, a.Now(), a.col.lc.At, a.itemBusy[id]) {
				a.decide(id, hubapi.Allowed, "")
			}
		})
		if e := a.itemErr[id]; e != "" {
			ui.Text(c, model.DisplayText(e)).TextColor(t.Danger)
		}
	})
}

func (a *App) buildFeed(c *ui.Context) {
	t := c.Theme()
	autoN := len(model.AutoHostNames(a.servers, a.Now()))
	// Electron's .autofeed { flex: none; max-height: 45% }, so runs never push
	// requests out of reach. MinHeight(0): mygo's automatic minimum (the
	// content's height) is not clamped by the max height.
	ui.Column(c).Gap(6).MinHeight(0).Shrink(0).MaxHeightPercent(45).Children(func() {
		ui.Row(c).Gap(8).Children(func() {
			ui.Text(c, "Auto-allowed").Bold().Grow(1)
			if ui.Button(c, "Stop all auto-allow").Disabled(autoN == 0).Clicked() {
				a.stopAll()
			}
		})
		a.buildPaused(c, &a.pausedCol)
		if len(a.feed) == 0 {
			ui.Text(c, "Nothing ran on auto-allow.").TextColor(t.TextMuted)
			return
		}
		ui.Scroll(c).Grow(1).Gap(6).TrackScroll(&a.col.feed).Children(func() {
			for i, r := range a.feed {
				ui.Column(c.Key(fmt.Sprintf("%s-%d", r.Time, i))).Gap(4).Padding(8).Radius(6).Border(1, t.Border).Children(func() {
					ui.Row(c).Gap(6).Children(func() {
						ui.Text(c, model.DisplayText(r.Server)).Bold()
						if r.Sudo {
							ui.Text(c, "sudo").TextColor(t.Danger)
						}
						if r.StdinBytes > 0 {
							ui.Text(c, fmt.Sprintf("stdin %d B", r.StdinBytes)).TextColor(t.TextMuted)
						}
						status, col := "error", t.Danger
						if r.Error == "" && r.ExitCode != nil {
							status, col = fmt.Sprintf("exit %d", *r.ExitCode), t.Success
							if *r.ExitCode != 0 {
								col = t.Warning
							}
						}
						if r.Op != "" && r.Error == "" {
							status, col = "done", t.Success
						}
						ui.Text(c, status).TextColor(col)
						ui.Spacer(c)
						if ts, err := time.Parse(time.RFC3339, r.Time); err == nil {
							ui.Text(c, ts.Local().Format("15:04:05")).Font("monospace").TextColor(t.TextMuted)
						}
					})
					segments(c, model.HighlightNonASCII(model.CommandLabel(r), ""))
					if r.Error != "" {
						ui.Text(c, model.DisplayText(r.Error)).TextColor(t.Danger)
					}
					if r.Description != "" {
						ui.Text(c, model.DisplayText(r.Description)).MaxLines(2).TextColor(t.TextMuted)
					}
				})
			}
		})
	})
}
