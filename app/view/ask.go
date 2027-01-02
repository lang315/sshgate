package view

import (
	"github.com/lang315/sshgate/app/hubapi"
	"github.com/lang315/sshgate/app/model"
)

// ask runs work off the UI thread and then done with its answer on it,
// unless still says that the answer came too late. still is taken when the
// question is asked: whileHub, whileScreen, a latest, or nil for an answer
// that always counts. done may check more, such as its dialog still being
// open. dial is the one exception: a late terminal must be closed, not dropped.
func ask[T any](a *App, still func() bool, work func(h *hubapi.Client) (T, error), done func(T, error)) {
	go func() {
		v, err := work(a.hub())
		a.Update(func() {
			if still == nil || still() {
				done(v, err)
			}
		})
	}()
}

// tell is ask for work that answers only with an error.
func (a *App) tell(still func() bool, work func(h *hubapi.Client) error, done func(error)) {
	ask(a, still, func(h *hubapi.Client) (struct{}, error) { return struct{}{}, work(h) }, func(_ struct{}, err error) { done(err) })
}

// whileHub holds until the hub stops: the next one knows nothing of the
// question.
func (a *App) whileHub() func() bool {
	gen := a.hubGen
	return func() bool { return gen == a.hubGen }
}

// whileScreen holds until the screen changes too. Leaving the ready screen
// (a lock) drops its dialogs and lists, and coming back reads them again, so
// an answer to a question from before is late even after an unlock.
func (a *App) whileScreen() func() bool {
	hub, gen := a.whileHub(), a.screenGen
	return func() bool { return hub() && gen == a.screenGen }
}

// isReady is whether the ready screen shows: its actions may call the hub.
func (a *App) isReady() bool { return a.screen == model.ScreenReady }

// latest hands out a question's turn: still holds until the next one, or a
// drop.
type latest int

func (l *latest) next(still func() bool) func() bool {
	*l++
	n := *l
	return func() bool { return n == *l && still() }
}

func (l *latest) drop() { *l++ }
