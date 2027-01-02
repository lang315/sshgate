package view

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/lang315/sshgate/app/hubapi"
	"github.com/lang315/sshgate/app/hubproc"
)

func reqS(id, server string, keys ...string) hubapi.Request {
	r := reqN(id, server, "write secrets to /srv/shop/.env")
	r.Secrets = &hubapi.Secrets{Path: "/srv/shop/.env", Keys: keys}
	r.Description = "payment keys"
	return r
}

// secretsCard is the column with one secrets request, past the Write delay.
func secretsCard(t *testing.T, keys ...string) (*App, *tester, *clock, *fakeDoor) {
	a, tt, c, d := colApp(t)
	tt.SetSize(800, 900)
	note(t, a, tt, "pending", map[string]any{"request": reqS("s1", "box", keys...)})
	adv(tt, c, time.Second)
	return a, tt, c, d
}

// typeInto clicks the field named name and types v.
func typeInto(t *testing.T, tt *tester, name, v string) {
	t.Helper()
	if err := tt.Click(name); err != nil {
		t.Fatal(err, tt.Texts())
	}
	tt.Type(v)
	tt.Frame()
}

func write(tt *tester) {
	_ = tt.Click("Write")
	tt.flush()
}

func TestSecretsCardShowsTheRequestAndOffersNoSendToTab(t *testing.T) {
	_, tt, _, _ := secretsCard(t, "PAY_PUBLIC_KEY", "PAY_PRIVATE_KEY")
	for _, s := range []string{"box", "test@127.0.0.1:22", "SECRETS", "/srv/shop/.env", "AI's description · unverified", "payment keys", "PAY_PUBLIC_KEY", "PAY_PRIVATE_KEY", "Deny", "Write"} {
		if !tt.HasText(s) {
			t.Errorf("no %q: %q", s, tt.Texts())
		}
	}
	for _, s := range []string{"Allow", "Send to tab"} {
		if _, ok := tt.Find(s); ok {
			t.Errorf("a secrets card shows %q", s)
		}
	}
}

func TestWriteNeedsEveryFieldAndTheDelayAndSendsTrimmedValues(t *testing.T) {
	a, tt, c, d := colApp(t)
	tt.SetSize(800, 900)
	note(t, a, tt, "pending", map[string]any{"request": reqS("s1", "box", "A_KEY", "B_KEY")})
	typeInto(t, tt, "A_KEY for box", "  value-a \t")
	typeInto(t, tt, "B_KEY for box", "   ")
	adv(tt, c, time.Second)
	write(tt)
	if decided(d) != "" {
		t.Fatal("Write worked with a blank field", decided(d))
	}
	typeInto(t, tt, "B_KEY for box", "value-b")
	note(t, a, tt, "pending", map[string]any{"request": reqS("s2", "other", "A_KEY")}) // the list changed
	write(tt)
	if decided(d) != "" {
		t.Fatal("Write worked right after the list changed", decided(d))
	}
	note(t, a, tt, "decided", map[string]any{"request": reqS("s2", "other", "A_KEY"), "decision": map[string]string{"outcome": "denied"}})
	adv(tt, c, time.Second)
	write(tt)
	if got := decided(d); got != `{"id":"s1","outcome":"allowed","values":{"A_KEY":"value-a","B_KEY":"value-b"}}` {
		t.Fatal(got)
	}
}

func TestTheCardSaysWhatWillHappen(t *testing.T) {
	_, tt, _, _ := secretsCard(t, "A_KEY", "B_KEY")
	const replaces, quoted = "replaces a key that is already there", "written in single quotes"
	if !tt.HasText(replaces) || tt.HasText(quoted) {
		t.Fatal(tt.Texts())
	}
	typeInto(t, tt, "A_KEY for box", "  plain/value  ") // trimmed, so plain
	if tt.HasText(quoted) {
		t.Fatal("a plain value is marked", tt.Texts())
	}
	typeInto(t, tt, "B_KEY for box", "has space")
	n := 0
	for _, s := range tt.Texts() {
		if s == quoted {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d fields marked: %q", n, tt.Texts())
	}
}

// A note that comes or goes while typing must not move the list: that would
// disable Write again for the whole delay.
func TestAQuotingNoteDoesNotRestartTheWriteDelay(t *testing.T) {
	_, tt, _, d := secretsCard(t, "A_KEY")
	typeInto(t, tt, "A_KEY for box", "has space")
	tt.Frame() // the list's new height, if any, is seen a frame later
	write(tt)
	if got := decided(d); !strings.Contains(got, `"A_KEY":"has space"`) {
		t.Fatalf("Write was not clickable: %q %q", got, tt.Texts())
	}
}

func TestEnterInAValueFieldMovesOnAndDecidesNothing(t *testing.T) {
	_, tt, _, d := secretsCard(t, "A_KEY", "B_KEY")
	typeInto(t, tt, "A_KEY for box", "one")
	tt.Key(0, ui.KeyEnter)
	tt.flush()
	if !tt.Focused("B_KEY for box") {
		t.Fatal("Enter did not move to the next field")
	}
	tt.Type("two")
	tt.Key(0, ui.KeyEnter)
	tt.flush()
	if decided(d) != "" {
		t.Fatal("Enter decided:", decided(d))
	}
	write(tt)
	if got := decided(d); !strings.Contains(got, `"values":{"A_KEY":"one","B_KEY":"two"}`) {
		t.Fatal(got)
	}
}

func TestASecretsCardNeverTakesTheFocus(t *testing.T) {
	a, tt, c, _ := colApp(t)
	if err := tt.Click("Search hosts"); err != nil {
		t.Fatal(err)
	}
	note(t, a, tt, "pending", map[string]any{"request": reqS("s1", "box", "A_KEY")})
	adv(tt, c, time.Second)
	if !tt.Focused("Search hosts") {
		t.Fatal("the arriving request took the focus")
	}
}

func TestCardsKeepTheirOwnValuesAndDenySendsNone(t *testing.T) {
	a, tt, c, d := secretsCard(t, "API_KEY")
	tt.SetSize(800, 1200)
	note(t, a, tt, "pending", map[string]any{"request": reqS("s2", "staging", "API_KEY")})
	typeInto(t, tt, "API_KEY for box", "for-box")
	typeInto(t, tt, "API_KEY for staging", "for-staging")
	adv(tt, c, time.Second)
	// Two Write buttons: the first is box's.
	write(tt)
	if got := decided(d); got != `{"id":"s1","outcome":"allowed","values":{"API_KEY":"for-box"}}` {
		t.Fatal(got)
	}
	note(t, a, tt, "decided", map[string]any{"request": reqS("s1", "box", "API_KEY"), "decision": map[string]string{"outcome": "allowed"}})
	adv(tt, c, time.Second)
	write(tt)
	if got := decided(d); got != `{"id":"s2","outcome":"allowed","values":{"API_KEY":"for-staging"}}` {
		t.Fatal(got)
	}
	_ = tt.Click("Deny")
	tt.flush()
	if got := decided(d); got != `{"id":"s2","outcome":"denied","reason":""}` {
		t.Fatal(got)
	}
}

// held is every value the app still keeps for a secrets card.
func held(a *App) []string {
	var out []string
	for _, f := range a.secrets {
		out = append(out, f.values...)
	}
	return slices.DeleteFunc(out, func(s string) bool { return s == "" })
}

func TestARefusedWriteKeepsTheValuesAndShowsWhy(t *testing.T) {
	a, tt, _, d := secretsCard(t, "A_KEY")
	d.set(func() { d.errs = map[string]error{"decide": errors.New("the value of A_KEY needs quoting")} })
	typeInto(t, tt, "A_KEY for box", "has space")
	write(tt)
	if !tt.HasText("the value of A_KEY needs quoting") {
		t.Fatal(tt.Texts())
	}
	if got := held(a); !slices.Equal(got, []string{"has space"}) {
		t.Fatalf("kept %q", got)
	}
}

func TestTypedValuesAreDropped(t *testing.T) {
	decidedAs := func(outcome string) func(*testing.T, *App, *tester) {
		return func(t *testing.T, a *App, tt *tester) {
			note(t, a, tt, "decided", map[string]any{"request": reqS("s1", "box", "A_KEY"), "decision": map[string]string{"outcome": outcome}})
		}
	}
	for name, end := range map[string]func(*testing.T, *App, *tester){
		"decided": decidedAs("allowed"),
		"expired": decidedAs("expired"),
		// A withdrawn request is decided "denied" by the hub.
		"withdrawn": decidedAs("denied"),
		"lock": func(t *testing.T, a *App, tt *tester) {
			note(t, a, tt, "locked", map[string]any{"reason": "idle"})
		},
		"hub stop": func(t *testing.T, a *App, tt *tester) {
			a.Update(func() { a.HubState(hubproc.State{Kind: "restarting", Attempt: 1, In: time.Second}) })
			tt.flush()
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, tt, _, _ := secretsCard(t, "A_KEY")
			typeInto(t, tt, "A_KEY for box", "marker-value")
			if len(held(a)) != 1 {
				t.Fatal("nothing typed")
			}
			end(t, a, tt)
			if got := held(a); len(got) != 0 {
				t.Fatalf("still held %q", got)
			}
			if tt.HasText("marker-value") {
				t.Fatal(tt.Texts())
			}
		})
	}
}

// The request still waits after an unlock and its card shows again: the field
// must not give the old value back on Undo.
func TestALockLeavesNothingForUndoToRestore(t *testing.T) {
	a, tt, _, d := secretsCard(t, "A_KEY")
	pendingList(d, a.Items()[0].Request)
	typeInto(t, tt, "A_KEY for box", "marker-value")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("x") // pasted over: the value is now one Undo step back
	tt.Frame()
	// Both in one Update: the lock screen is never drawn, as in a hidden
	// window, so only the new form's own key keeps the history away.
	a.Update(func() {
		a.Note("locked", []byte(`{"reason":"manual"}`))
		a.status.Locked = false
		a.setScreen()
	})
	tt.flush()
	if err := tt.Click("A_KEY for box"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Cmd, ui.KeyZ)
	tt.Frame()
	if got := held(a); len(got) != 0 {
		t.Fatalf("Undo restored %q", got)
	}
}
