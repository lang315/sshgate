package hub

import (
	"slices"
	"sync"

	"github.com/lang315/sshgate/internal/broker"
)

// maxCommandNotes bounds the notes of commandNote waiting for a slow reader;
// more are dropped (the app can Refresh its audit list). Lock and grant notes
// are never dropped.
const maxCommandNotes = 256

// commandNote reports whether method's notes tell of commands that ran: they
// go only to an unlocked UI. An approval request (pending, decided) shows its
// command under a lock too, since it can still be denied.
func commandNote(method string) bool {
	return method == "audit.appended" || method == "autoAllow.ran"
}

type queuedNote struct {
	id     uint64
	method string
	params any
}

// noteQueue carries the hub's notes to the UI door in the order they were
// added. Adding never waits on the door's pipe, so the hub adds a note while
// it holds h.mu, in the same section as the change the note tells about, and
// the app learns of changes in the order they happened. No commandNote is
// written after a lock: lock drops the ones still waiting and refuses new ones
// until unlock.
type noteQueue struct {
	mu       sync.Mutex
	change   sync.Cond // q, writing or closed changed
	q        []queuedNote
	writing  uint64 // the id being written; 0 when none
	lastID   uint64
	commands int // command notes in q
	locked   bool
	closed   bool
}

func newNoteQueue(locked bool) *noteQueue {
	n := &noteQueue{locked: locked}
	n.change.L = &n.mu
	return n
}

func (n *noteQueue) add(method string, params any) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if commandNote(method) {
		if n.locked || n.commands >= maxCommandNotes {
			return
		}
		n.commands++
	}
	n.addLocked(method, params)
}

func (n *noteQueue) addLocked(method string, params any) {
	if n.closed {
		return
	}
	n.lastID++
	n.q = append(n.q, queuedNote{n.lastID, method, params})
	n.change.Broadcast()
}

// lock adds the "locked" note.
func (n *noteQueue) lock(reason string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.locked, n.commands = true, 0
	n.q = slices.DeleteFunc(n.q, func(m queuedNote) bool { return commandNote(m.method) })
	n.addLocked("locked", map[string]any{"reason": reason})
}

// unlock lets command notes through again and drops a "locked" still waiting:
// it would lock the app's screen over an unlocked hub.
func (n *noteQueue) unlock() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.locked = false
	n.q = slices.DeleteFunc(n.q, func(m queuedNote) bool { return m.method == "locked" })
	n.change.Broadcast() // a flush may wait for what was just dropped
}

// approval adds the note of a broker event. A request decided before its
// "pending" went out takes that note with it, so an AI client cannot fill the
// hub's memory behind an app that stopped reading. Its "decided" still goes
// out, with the id only: the app may have read the request from the pending
// method.
func (n *noteQueue) approval(e broker.Event) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if e.Kind == "pending" {
		n.addLocked("pending", pendingNote{e.Request})
		return
	}
	if i := slices.IndexFunc(n.q, func(m queuedNote) bool {
		p, ok := m.params.(pendingNote)
		return ok && p.Request.ID == e.Request.ID
	}); i >= 0 {
		n.q = slices.Delete(n.q, i, i+1)
		e.Request = broker.Request{ID: e.Request.ID}
	}
	n.addLocked("decided", map[string]any{"request": e.Request, "decision": e.Decision})
}

type pendingNote struct {
	Request broker.Request `json:"request"`
}

// run writes the notes with send until close.
func (n *noteQueue) run(send func(method string, params any)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for {
		for len(n.q) == 0 && !n.closed {
			n.change.Wait()
		}
		if n.closed {
			return
		}
		m := n.q[0]
		n.q = n.q[1:]
		if commandNote(m.method) {
			n.commands--
		}
		n.writing = m.id
		n.mu.Unlock()
		send(m.method, m.params)
		n.mu.Lock()
		n.writing = 0
		n.change.Broadcast()
	}
}

// flush waits until every note added so far is written or dropped. Never call
// it with h.mu held: a stalled app would hold up the hub.
func (n *noteQueue) flush() {
	n.mu.Lock()
	defer n.mu.Unlock()
	last := n.lastID
	for !n.closed && (n.writing != 0 && n.writing <= last || len(n.q) > 0 && n.q[0].id <= last) {
		n.change.Wait()
	}
}

func (n *noteQueue) close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.closed, n.q = true, nil
	n.change.Broadcast()
}

// openNotes makes the queue the hub adds its notes to from now on; release
// closes it, and takes it off the hub unless a later door replaced it.
func (h *Hub) openNotes() (n *noteQueue, release func()) {
	h.mu.Lock()
	n = newNoteQueue(!h.unlocked.Load()) // h.mu: the state cannot change before the store below
	h.notes.Store(n)
	h.mu.Unlock()
	return n, func() {
		h.notes.CompareAndSwap(n, nil)
		n.close()
	}
}

// note queues a note for the app, if a UI door is open. h.mu may be held.
func (h *Hub) note(method string, params any) {
	if n := h.notes.Load(); n != nil {
		n.add(method, params)
	}
}

// setUnlockedLocked opens the UI to everything after the key was set, and
// setLockedLocked closes it after the key left deps.MasterKey and tells the
// app why. h.mu is held.
func (h *Hub) setUnlockedLocked() {
	h.unlocked.Store(true)
	if n := h.notes.Load(); n != nil {
		n.unlock()
	}
}

func (h *Hub) setLockedLocked(reason string) {
	h.unlocked.Store(false)
	if n := h.notes.Load(); n != nil {
		n.lock(reason)
	}
}
