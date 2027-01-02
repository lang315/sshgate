package broker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lang315/sshgate/internal/config"
)

type Outcome string

const (
	Allowed              Outcome = "allowed"
	Denied               Outcome = "denied"
	Expired              Outcome = "expired"
	ApprovedButCancelled Outcome = "approved_but_cancelled"
	SentToTab            Outcome = "sent_to_tab"
	Withdrawn            Outcome = "withdrawn"
)

// Transfer is an AI upload or download awaiting approval. For an upload,
// Remote is the one destination folder; for a download, Local is.
type Transfer struct {
	Op        string   `json:"op"` // "upload" or "download"
	Root      string   `json:"root"`
	Local     []string `json:"local"`
	Remote    []string `json:"remote"`
	Overwrite bool     `json:"overwrite,omitempty"`
}

// Secrets is an AI's request for values a human types: which keys, for which
// .env-style file. The values come back in Decision.Values.
type Secrets struct {
	Path string   `json:"path"`
	Keys []string `json:"keys"`
}

// Ports is an AI's request to open a Stack's ports on this machine: Dir is
// the Stack's folder on the server.
type Ports struct {
	Dir   string               `json:"dir"`
	Ports []config.PortForward `json:"ports"`
}

type Request struct {
	ID          string    `json:"id"`
	Client      string    `json:"client"`
	Server      string    `json:"server"`
	Target      string    `json:"target"` // user@host:port the approval is for
	Command     string    `json:"command"`
	Description string    `json:"description"`
	Stdin       string    `json:"stdin,omitempty"`
	Sudo        bool      `json:"sudo"`
	Transfer    *Transfer `json:"transfer,omitempty"`
	Secrets     *Secrets  `json:"secrets,omitempty"`
	Ports       *Ports    `json:"ports,omitempty"`
	TimeoutSec  int       `json:"timeoutSec"`
	ReceivedAt  time.Time `json:"receivedAt"`
	// Expiry, when set, replaces the broker's for this request.
	Expiry time.Duration `json:"-"`
}

type Decision struct {
	Outcome Outcome `json:"outcome"`
	Reason  string  `json:"reason"`
	// Values are what the human typed for a Secrets request, by key. They go
	// only to the waiting Submit: no event carries them.
	Values map[string]string `json:"-"`
}

type Event struct {
	Kind     string   `json:"kind"` // "pending" | "decided"
	Request  Request  `json:"request"`
	Decision Decision `json:"decision"`
}

type Options struct {
	MaxPending int
	Expiry     time.Duration
	Now        func() time.Time
	OnEvent    func(Event)
}

var (
	ErrTooManyPending    = errors.New("too many pending requests, try again later")
	ErrNotFound          = errors.New("no such pending request")
	ErrSendToTabStdin    = errors.New("send to tab is not available for a command with stdin")
	ErrSendToTabTransfer = errors.New("send to tab is not available for a file transfer")
	ErrSendToTabSecrets  = errors.New("send to tab is not available for a secrets request")
	ErrSendToTabPorts    = errors.New("send to tab is not available for a request to open ports")
	ErrSecretValues      = errors.New("give a value for each requested key and no other")
	ErrValuesNotAsked    = errors.New("only a secrets request takes values")
)

type pending struct {
	req  Request
	done chan Decision
	// announced is closed by Submit right after it fires the "pending"
	// OnEvent for this request. Every path that emits the matching "decided"
	// event waits on it first, so a consumer never observes "decided" before
	// "pending" for the same request.
	announced chan struct{}
}

type Broker struct {
	o  Options
	mu sync.Mutex
	q  []*pending // insertion order
}

func New(o Options) *Broker {
	if o.MaxPending <= 0 {
		o.MaxPending = 5
	}
	if o.Expiry <= 0 {
		o.Expiry = 5 * time.Minute
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.OnEvent == nil {
		o.OnEvent = func(Event) {}
	}
	return &Broker{o: o}
}

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (b *Broker) Submit(ctx context.Context, req Request) (Decision, error) {
	req.ID = newID() // always fresh; never trust a caller-supplied ID
	if req.ReceivedAt.IsZero() {
		req.ReceivedAt = b.o.Now()
	}
	p := &pending{req: req, done: make(chan Decision, 1), announced: make(chan struct{})}

	b.mu.Lock()
	if len(b.q) >= b.o.MaxPending {
		b.mu.Unlock()
		return Decision{}, ErrTooManyPending
	}
	b.q = append(b.q, p)
	b.mu.Unlock()
	b.o.OnEvent(Event{Kind: "pending", Request: req})
	close(p.announced)

	expiry := b.o.Expiry
	if req.Expiry > 0 {
		expiry = req.Expiry
	}
	timer := time.NewTimer(expiry)
	defer timer.Stop()
	select {
	case d := <-p.done:
		return d, nil
	case <-timer.C:
		if b.remove(p.req.ID) != nil {
			<-p.announced
			d := Decision{Outcome: Expired, Reason: "approval timed out"}
			b.o.OnEvent(Event{Kind: "decided", Request: req, Decision: d})
			return d, nil
		}
		return <-p.done, nil // decided in the same instant
	case <-ctx.Done():
		if b.remove(p.req.ID) != nil {
			<-p.announced
			d := Decision{Outcome: Withdrawn, Reason: "cancelled by client"}
			b.o.OnEvent(Event{Kind: "decided", Request: req, Decision: d})
			return Decision{}, ctx.Err()
		}
		return <-p.done, nil
	}
}

// remove takes a request out of the queue; nil if it was not there.
func (b *Broker) remove(id string) *pending {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, p := range b.q {
		if p.req.ID == id {
			b.q = append(b.q[:i], b.q[i+1:]...)
			return p
		}
	}
	return nil
}

func (b *Broker) Pending() []Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Request, 0, len(b.q))
	for _, p := range b.q {
		out = append(out, p.req)
	}
	return out
}

// checkDecision reports why d cannot answer r. Its errors never quote a value.
func checkDecision(r Request, d Decision) error {
	if r.Secrets == nil {
		switch {
		case d.Values != nil:
			return ErrValuesNotAsked
		case d.Outcome == SentToTab && r.Stdin != "":
			return ErrSendToTabStdin
		case d.Outcome == SentToTab && r.Transfer != nil:
			return ErrSendToTabTransfer
		case d.Outcome == SentToTab && r.Ports != nil:
			return ErrSendToTabPorts
		}
		return nil
	}
	switch d.Outcome {
	case Denied:
		return nil
	case Allowed:
	default:
		return ErrSendToTabSecrets
	}
	if len(d.Values) != len(r.Secrets.Keys) {
		return ErrSecretValues
	}
	for _, k := range r.Secrets.Keys {
		v, ok := d.Values[k]
		if !ok {
			return ErrSecretValues
		}
		if err := config.ValidateEnvValue(v); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	return nil
}

// Decide answers a pending request. A decision that does not fit the request
// is refused and leaves it pending.
func (b *Broker) Decide(id string, d Decision) error {
	b.mu.Lock()
	i := slices.IndexFunc(b.q, func(p *pending) bool { return p.req.ID == id })
	if i < 0 {
		b.mu.Unlock()
		return ErrNotFound
	}
	p := b.q[i]
	if err := checkDecision(p.req, d); err != nil {
		b.mu.Unlock()
		return err
	}
	b.q = slices.Delete(b.q, i, i+1)
	b.mu.Unlock()
	if d.Outcome != Allowed {
		d.Values = nil
	}
	p.done <- d
	d.Values = nil
	<-p.announced // never report "decided" before the matching "pending"
	b.o.OnEvent(Event{Kind: "decided", Request: p.req, Decision: d})
	return nil
}

func (b *Broker) DenyAll(reason string) {
	b.mu.Lock()
	all := b.q
	b.q = nil
	b.mu.Unlock()
	d := Decision{Outcome: Denied, Reason: reason}
	// Deliver decisions to every waiting Submit call first, so one request
	// whose "pending" OnEvent hasn't fired yet can't stall the others.
	for _, p := range all {
		p.done <- d
	}
	for _, p := range all {
		<-p.announced
		b.o.OnEvent(Event{Kind: "decided", Request: p.req, Decision: d})
	}
}
