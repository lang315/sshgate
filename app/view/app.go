package view

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lang315/sshgate/app/hubapi"
	"github.com/lang315/sshgate/app/hubproc"
	"github.com/lang315/sshgate/app/model"
	"github.com/lang315/sshgate/app/termconn"
	"github.com/lang315/sshgate/app/touchid"
)

// Door is the part of the UI door client the views call. Notify sends
// files.cancel and tunnels.stop, the notifications the views send.
type Door interface {
	Call(ctx context.Context, method string, params, result any) error
	Notify(method string, params any) error
}

// App is the window's state and the port of the renderer's App.tsx. Build
// and every method run on the main thread; hub calls run in goroutines and
// come back through Update. Only status is called without a user action.
type App struct {
	Door   Door
	Update func(func())
	Now    func() time.Time
	// Dial opens hub terminal id on server, off the main thread; trust is
	// nil except on the retry after a host-key prompt.
	Dial  func(ctx context.Context, id, server string, trust *hubapi.Trust) (*termconn.Conn, error)
	Shell Shell
	// Touch is Touch ID unlock; nil when the app has none.
	Touch Toucher
	// ThemeFile keeps the theme choice across launches; "" keeps it in memory.
	ThemeFile string

	hubState                                model.HubState
	hubSince                                time.Time // when restarting began, for the countdown
	hubGen                                  int       // bumped when the hub stops: replies from the old one are dropped
	builds                                  int       // Build calls: see delay
	screenGen                               int       // bumped when another screen shows: see whileScreen
	refreshGen, refreshApplied              int       // status calls issued, and the newest whose reply was applied
	status                                  *hubapi.Status
	screen                                  model.Screen
	servers                                 []hubapi.Server
	lockHosts                               []string
	lockAsked                               bool // the lock screen waits for status to say whether auto-allow still runs
	dropped                                 map[string]bool
	lockReason, unlockErr, createErr, alert string

	items        []model.PendingItem
	seen         map[string]bool
	decidedSince map[string]bool
	pendingSince map[string]bool
	seedRead     latest
	serversRead  latest
	secretSeq    int // numbers the secretForms made
	seedErr      string
	aiOpen       bool
	aiFaded      bool // the AI column has built once since it opened
	aiFading     bool // ... and is fading in
	aiFadeStep   int  // frames of that fade
	itemBusy     map[string]bool
	itemErr      map[string]string
	denyAllErr   string
	feed         []hubapi.AutoRan
	counter      model.PendingCounter
	col          colState
	ranLocked    []hubapi.RanLocked // what auto-allow ran while locked, from the unlock reply
	// The paused banner's Resume, on the Hosts tab and in the AI column.
	pausedHome, pausedCol delay
	viewKey               string             // "hosts" or "audit": the view built last, for its fade-in
	viewFading            bool               // the entering view is fading in
	viewFades, viewStep   int                // fades so far (a fresh Animate key each), and frames of this one
	lift                  map[string]float32 // host cards hovered or fading out, with their shadow lift 0..1

	busy                   bool   // unlock, create vault or stop-and-lock in flight
	password, newPw, again string // field values
	query                  string // host search
	tabs                   model.TabSet
	terms                  map[string]*termTab          // by tab id
	files                  map[string]*filesTab         // by tab id
	jobs                   map[string]*fileJob          // the live file jobs, by job id
	jobSeq                 int                          // numbers the jobs: f1, f2, …
	lastFolder             map[string]string            // by server: the folder a new Files tab lists, this run only
	showHidden             bool                         // every Files tab's Show hidden files
	tunnelTabs             map[string]*tunnelsTab       // by tab id
	tunnels                []hubapi.TunnelView          // every server's, from tunnels.list and tunnels.state
	tunnelBufs             map[int][]hubapi.TunnelState // the notes since each tunnels.list in flight was sent
	tunnelSeq              int                          // numbers the tunnels.list calls
	tunnelApplied          int                          // the highest call number whose reply was applied
	prompts                model.HostKeyPrompts
	mismatch               *hubapi.HostKey
	hk                     delay // Trust in the host-key prompt
	sends                  []pendingSend
	sendSeq                int       // numbers Send to tab attempts
	dialogs                          // dropped together when the ready screen goes
	sheetSeq               int       // numbers the sheets opened; keys the open one
	searchH                ui.Handle // the host search: the focus after a sheet closes on Hosts
	theme                  string    // "dark", "light" or "auto"
	audit                  auditState
	keys                   keysState
	inbound                inboundState
	touch                  *model.TouchStatus // nil until read, when the unlock screen shows and before Settings opens
	touchAsked, touchBusy  bool               // asked in this locked episode (a cancel counts); a helper is up
	everReady, focused     bool               // the ready screen was shown once; the window has the focus
}

// dialogs are the ones a lock or hub stop closes, and any typed secret with them.
type dialogs struct {
	editor   *editorState
	imp      *importState
	del      *deleteState
	newKey   *newKeyState
	keyDel   *deleteState
	newDev   *newDeviceState
	devDel   *deleteState
	settings *settingsState
	secrets  map[string]*secretForm // by request id: the values typed into secrets cards
}

// callTimeout matches Electron's hubProcess.ts: a hung but running hub
// cannot hold an action (and busy) forever. A var so tests can shorten it.
var callTimeout = 60 * time.Second

func (a *App) hub() *hubapi.Client { return hubapi.New(timeoutDoor{a.Door}) }

// Hub is the hub's client for main, which hands it to Touch ID: the same
// calls with the same timeout as the views make.
func (a *App) Hub() *hubapi.Client { return a.hub() }

type timeoutDoor struct{ Door }

func (d timeoutDoor) Call(ctx context.Context, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := d.Door.Call(ctx, method, params, result)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("hub did not answer in %d s", int(callTimeout.Seconds()))
	}
	return err
}

func (a *App) Screen() model.Screen       { return a.screen }
func (a *App) Items() []model.PendingItem { return a.items }
func (a *App) LockHosts() []string        { return a.lockHosts }
func (a *App) LockReason() string         { return a.lockReason }
func (a *App) UnlockErr() string          { return a.unlockErr }
func (a *App) Servers() []hubapi.Server   { return a.servers }
func (a *App) Feed() []hubapi.AutoRan     { return a.feed }
func (a *App) AIOpen() bool               { return a.aiOpen }

func (a *App) shell() Shell {
	if a.Shell == nil {
		return noShell{}
	}
	return a.Shell
}

type noShell struct{}

func (noShell) SetPending(int)                {}
func (noShell) Notify(string, string, string) {}
func (noShell) SetTheme(string)               {}
func (noShell) PickPaths(string, bool) ([]string, error) {
	return nil, errors.New("no file picker")
}
func (noShell) PickFolder(string) (string, error) { return "", errors.New("no file picker") }

func (a *App) init() {
	if a.dropped == nil {
		a.dropped, a.seen = map[string]bool{}, map[string]bool{}
		a.decidedSince, a.pendingSince = map[string]bool{}, map[string]bool{}
		a.itemBusy, a.itemErr = map[string]bool{}, map[string]string{}
		a.hubState = model.HubState{Kind: "starting"}
		a.screen = model.ScreenHub
		a.terms = map[string]*termTab{}
		a.files, a.lastFolder, a.jobs = map[string]*filesTab{}, map[string]string{}, map[string]*fileJob{}
		a.tunnelTabs, a.tunnelBufs = map[string]*tunnelsTab{}, map[int][]hubapi.TunnelState{}
		a.theme = LoadTheme(a.ThemeFile) // main applied it before the window opened
	}
}

// HubState follows the supervisor; a hub that is not running takes every
// client-side list with it (a restarted hub starts locked with no grants).
func (a *App) HubState(st hubproc.State) {
	a.init()
	a.hubState = model.HubStateFrom(st.Kind, st.Attempt, st.In, st.Message)
	if st.Kind == "restarting" {
		a.hubSince = a.Now()
	}
	if st.Kind != "running" {
		a.hubGen++
		a.endTabs()
		a.prompts, a.mismatch, a.sends = model.HostKeyPrompts{}, nil, nil // a dropped send's timer then finds nothing
		a.itemBusy = map[string]bool{}
		a.status, a.unlockErr, a.lockReason, a.seedErr = nil, "", "", ""
		a.touchAsked = false // a hub restart starts a new locked episode
		if a.Touch != nil {
			a.Touch.Cancel(touchid.ErrInterrupted) // a Touch ID dialog still up belongs to the hub that stopped
		}
		a.lockHosts, a.items, a.feed = []string{}, nil, nil
		a.tunnels = nil // they ended with the hub
		a.decidedSince, a.pendingSince, a.seen = map[string]bool{}, map[string]bool{}, map[string]bool{}
		a.prune()
		a.counter.Reset()
		a.shell().SetPending(0)
		a.setScreen()
		return
	}
	a.refresh()
}

// refresh is the one call allowed without a user action.
func (a *App) refresh() {
	a.dropped = map[string]bool{}
	a.refreshGen++
	rgen := a.refreshGen
	ask(a, a.whileHub(), func(h *hubapi.Client) (hubapi.Status, error) { return h.Status(context.Background()) }, func(s hubapi.Status, err error) {
		if rgen < a.refreshApplied {
			return // the hub serves calls concurrently: an older reply may land last
		}
		a.refreshApplied, a.lockAsked = rgen, false
		if err != nil {
			a.status, a.lockHosts = nil, []string{}
		} else {
			a.status = &s
			a.lockHosts = model.LockHostsFrom(s.AutoHosts, a.dropped)
		}
		a.setScreen()
	})
}

// setScreen shows the screen the hub's state asks for. What ends with the
// ready screen (a lock, a hub that does not answer) ends here: lists, dialogs
// and the secrets typed in them, sends and confirms that wait. HubState drops
// more, for a hub that stopped.
// Terminals, tunnels and Files tabs stay.
func (a *App) setScreen() {
	next := model.ScreenFor(a.hubState, a.status)
	prev := a.screen
	a.screen = next
	if next == prev {
		return
	}
	a.screenGen++ // before the reads below: answers from the last screen are late now
	if prev == model.ScreenReady || next == model.ScreenReady {
		a.auditReset()
		a.keysReset()
		a.inboundReset()
	}
	if next == model.ScreenLocked {
		a.loadTouch()
	}
	switch next {
	case model.ScreenReady:
		if a.tabs.Active == model.KeychainTab || a.tabs.Active == model.InboundTab {
			a.tabs.ShowHome() // the list is read only by a click, so an unlock never lands on an unread view
		}
		a.everReady, a.touchAsked = true, false // an unlock ends the episode
		a.reloadServers()
		a.reloadTunnels()
		a.seed()
		a.focusActive() // after unlock: nothing restores focus by itself
	case model.ScreenCreateVault:
		a.reloadServers()
		a.reloadTunnels()
	default:
		a.servers, a.ranLocked = nil, nil
		a.failSends("vault locked") // nothing is pasted behind this screen; a hub stop dropped them already
		a.dropDialogs()
		a.dropConfirms()
	}
}

// reloadServers reads the host list; only the newest read counts, since the
// hub may answer an older one last.
func (a *App) reloadServers() {
	ask(a, a.serversRead.next(a.whileScreen()), func(h *hubapi.Client) ([]hubapi.Server, error) { return h.Servers(context.Background()) }, func(s []hubapi.Server, err error) {
		if err != nil {
			s = nil
		}
		a.servers = s
	})
}

func (a *App) seed() {
	a.decidedSince, a.pendingSince = map[string]bool{}, map[string]bool{}
	ask(a, a.seedRead.next(a.whileHub()), func(h *hubapi.Client) ([]hubapi.Request, error) { return h.Pending(context.Background()) }, func(p []hubapi.Request, err error) {
		if err != nil {
			a.seedErr = err.Error()
			return
		}
		a.items = model.MergeSeed(a.items, p, a.decidedSince, a.pendingSince, a.Now())
		a.prune()
		a.seedErr = ""
		for _, r := range p {
			a.seen[r.ID] = true
		}
		if len(p) > 0 {
			a.aiOpen = true
		}
	})
}

// Note handles a hub notification; nothing here calls the hub but status,
// and fileNote's bounded follow-ups of a job the person started.
// tunnels.state and audit.appended only update their lists.
func (a *App) Note(method string, params json.RawMessage) {
	a.init()
	ev, ok := hubapi.Decode(method, params)
	if !ok {
		return
	}
	switch e := ev.(type) {
	case hubapi.LockedEvent:
		a.lockReason = model.LockKind(e.Reason, a.lockReason)
		if a.status != nil { // lock now: the status reply may take callTimeout
			s := *a.status
			s.Locked = true
			a.status, a.lockAsked = &s, true
			a.setScreen()
		}
		a.refresh()
		a.refreshApplied = a.refreshGen // a reply asked for before the note still says unlocked
	case hubapi.AutoOffEvent:
		a.dropped[e.Server] = true
		a.lockHosts = model.DropLockHost(a.lockHosts, e.Server)
		if e.Reason != "locked" {
			a.servers = model.ApplyOff(a.servers, e.Server)
		}
	case hubapi.AutoRanEvent:
		a.feed = model.PushFeed(a.feed, e.AutoRan)
	case hubapi.PendingEvent:
		id := e.Request.ID
		a.pendingSince[id] = true
		a.items = model.AddPending(a.items, e.Request, a.Now())
		if !a.seen[id] {
			a.seen[id] = true
			a.aiOpen = true
		}
		a.counter.Add(id)
		a.shell().SetPending(a.counter.Count())
		title, body := model.NotificationText(e.Request)
		a.shell().Notify(id, title, body)
		a.refresh() // a refused vault reload shows before the decision
	case hubapi.FilesPlanned, hubapi.FilesProgress, hubapi.FilesDone:
		a.fileNote(e)
	case hubapi.TunnelState:
		a.tunnelState(e)
	case hubapi.AuditEntry:
		a.auditAppended(e)
	case hubapi.DecidedEvent:
		id := e.Request.ID
		a.decidedSince[id] = true
		a.items = model.RemoveDecided(a.items, id)
		a.prune()
		a.counter.Remove(id)
		a.shell().SetPending(a.counter.Count())
	}
}

func (a *App) unlock(pw string) {
	if a.busy {
		return
	}
	a.busy, a.password = true, ""
	sameHub := a.whileHub()
	ask(a, nil, func(h *hubapi.Client) (hubapi.UnlockReply, error) { return h.Unlock(context.Background(), pw) }, func(r hubapi.UnlockReply, err error) {
		a.busy = false
		if err != nil {
			a.unlockErr = err.Error()
		} else {
			a.unlockErr, a.lockReason = "", ""
		}
		if err == nil && sameHub() {
			a.ranLocked = model.KeepRan(a.ranLocked, r.RanWhileLocked)
		}
		if err == nil && a.Touch != nil {
			a.Touch.Cancel(nil) // a typed password won: close a Touch ID dialog still up
		}
		a.refresh()
	})
}

// lock relies on the locked notification to refresh: a second refresh
// could re-add a host an autoAllow.off just dropped.
func (a *App) lock() {
	a.tell(nil, func(h *hubapi.Client) error { return h.Lock(context.Background(), false) }, func(err error) {
		if err == nil {
			a.unlockErr = ""
		}
	})
}

func (a *App) stopAndLock() {
	a.tell(nil, func(h *hubapi.Client) error { return h.Lock(context.Background(), true) }, func(err error) {
		if err != nil {
			a.unlockErr = "Could not stop auto-allow: " + err.Error()
		} else {
			a.unlockErr = ""
		}
		a.refresh()
	})
}

func (a *App) createVault(pw string) {
	if a.busy {
		return
	}
	a.busy, a.createErr = true, ""
	a.tell(nil, func(h *hubapi.Client) error { return h.CreateVault(context.Background(), pw) }, func(err error) {
		a.busy = false
		if err != nil {
			a.createErr = err.Error()
		} else {
			a.newPw, a.again = "", ""
		}
		a.refresh()
	})
}

func (a *App) decide(id, outcome, reason string) {
	a.answer(id, func(h *hubapi.Client) error { return h.Decide(context.Background(), id, outcome, reason) })
}

// answer sends one request's decision, one at a time; the card shows a
// refusal and keeps what was typed.
func (a *App) answer(id string, send func(*hubapi.Client) error) {
	if a.itemBusy[id] {
		return
	}
	a.itemBusy[id], a.itemErr[id] = true, ""
	a.tell(nil, send, func(err error) {
		delete(a.itemBusy, id)
		if err != nil {
			a.itemErr[id] = err.Error()
		}
		a.prune()
	})
}

// prune drops per-request state of requests no longer shown. seen is
// kept: a late duplicate pending for a decided id must not reopen the column.
func (a *App) prune() {
	shown := map[string]bool{}
	for _, it := range a.items {
		shown[it.Request.ID] = true
	}
	for id := range a.itemErr {
		if !shown[id] {
			delete(a.itemErr, id)
		}
	}
	for id := range a.col.reasons {
		if !shown[id] {
			delete(a.col.reasons, id)
		}
	}
	for id := range a.secrets {
		if !shown[id] {
			delete(a.secrets, id)
		}
	}
	for id := range a.col.reasonH {
		if !shown[id] {
			delete(a.col.reasonH, id)
		}
	}
	if len(a.items) == 0 {
		a.denyAllErr = ""
	}
}

func (a *App) denyAll() {
	a.tell(nil, func(h *hubapi.Client) error { return h.DenyAll(context.Background(), "denied all by user") }, func(err error) {
		a.denyAllErr = ""
		if err != nil {
			a.denyAllErr = err.Error()
		}
	})
}

func (a *App) stopAll() { a.setAuto(model.AutoHostNames(a.servers, a.Now()), "off", "stop") }

// setAuto sets mode on each of names (Electron's setAllAuto): every host is
// tried after a failure, the host list is read again either way, and a
// failure shows in the alert row as "Could not <verb> auto-allow on …".
// The reply is dropped if its hub stopped or the ready screen went.
func (a *App) setAuto(names []string, mode, verb string) {
	ask(a, a.whileScreen(), func(h *hubapi.Client) (failed []string, last error) {
		for _, n := range names {
			if err := h.SetAutoAllow(context.Background(), n, mode); err != nil {
				failed, last = append(failed, n), err
			}
		}
		return failed, last
	}, func(failed []string, last error) {
		a.alert = ""
		if len(failed) > 0 {
			a.alert = fmt.Sprintf("Could not %s auto-allow on %s: %s", verb, strings.Join(failed, ", "), last)
		}
		a.reloadServers()
		a.refresh()
	})
}

// Build routes to the screen ScreenFor picks; Tasks 6-8 draw them.
func (a *App) Build(c *ui.Context) {
	a.init()
	a.builds++
	if a.screen != model.ScreenReady {
		a.col.mounted = false // re-entering ready is a fresh mount: the Allow delay restarts
	}
	switch a.screen {
	case model.ScreenHub:
		a.buildHub(c)
	case model.ScreenCreateVault:
		a.buildCreateVault(c)
	case model.ScreenLocked:
		a.buildUnlock(c)
	default:
		a.buildReady(c)
	}
}
