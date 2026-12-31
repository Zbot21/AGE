package host

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
)

// farewell is how long the open requests of a retired actor may still take to
// deliver what they have.
const farewell = time.Second

// driverToken is what the input log says of an actor who attached with a token.
const driverToken = "token"

// remote is what the host knows about one actor, from when it gets access until
// it loses it. An actor that is retired and spawned again is another remote.
type remote struct {
	h     *Host
	actor string
	model string
	sum   [sha256.Size]byte // of the token
	stdio bool              // has no token

	minted bool // the token came from OnToken

	ctx    context.Context // done when the actor has lost its access, and its last wake has been seen
	cancel context.CancelFunc
	lost   chan struct{} // closed when the actor loses its access

	mu     sync.Mutex
	woken  uint64        // step of the last wake
	change chan struct{} // closed at the next wake

	logging  sync.Mutex // held while the engine logs a connection
	attached bool       // connect is in the input log, or somebody else sees to it
	left     bool       // nothing may be logged any more
}

func noAccess() *Error {
	return refuse(http.StatusForbidden, "unknown_actor", "actor does not act over the network, or no longer")
}

// newRemote is for an actor whose driver logs the connection.
func (h *Host) newRemote(r Remote) *remote {
	out := &remote{h: h, actor: r.ActorID, model: r.ModelID, sum: sha256.Sum256([]byte(r.Token)), stdio: r.Token == "",
		attached: true, lost: make(chan struct{}), change: make(chan struct{})}
	out.ctx, out.cancel = context.WithCancel(h.ctx)
	return out
}

func (h *Host) admit(r *remote) {
	h.remotes[r.actor] = r
	if !r.stdio {
		h.tokens[r.sum] = r
	}
}

// roster lets in whom a step has spawned and shuts out whom it has retired. It is
// called by the engine, as WatchActors describes, so that the change is complete
// before anybody can see the step. Run does the rest. An actor that is retired and
// spawned again within one step has only changed, as that is how the rules give it
// another role: it stays.
func (h *Host) roster(actors []abi.ActorRecord) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil {
		return
	}
	for _, a := range actors {
		r := h.remotes[a.ActorID]
		if r != nil && !a.Active {
			delete(h.remotes, a.ActorID)
			if h.tokens[r.sum] == r {
				delete(h.tokens, r.sum)
			}
			close(r.lost)
			h.retired = append(h.retired, r)
			r = nil
		}
		_, here := h.opts.Bots[a.ActorID]
		switch {
		case r != nil || here || !a.Active:
		case h.stdio[a.ActorID].ActorID != "": // its client never left
			r = h.newRemote(h.stdio[a.ActorID])
			h.admit(r)
			go func() { r.follow(r.subscribe()) }()
		case h.opts.OnToken != nil:
			token := rand.Text()
			r = h.newRemote(Remote{ActorID: a.ActorID, Token: token})
			r.minted, r.attached = true, false
			h.admit(r)
			h.spawned = append(h.spawned, Credential{a.ActorID, a.Role, token})
			go func() { r.follow(r.subscribe()) }()
		}
	}
	h.Kick()
}

// tellRoster tells the operator of new tokens, and the input log of actors that
// lost theirs.
func (h *Host) tellRoster() error {
	h.mu.Lock()
	spawned, retired := h.spawned, h.retired
	h.spawned, h.retired = nil, nil
	h.mu.Unlock()
	for _, r := range retired {
		if err := h.detach(r); err != nil {
			return err
		}
	}
	for _, c := range spawned {
		h.opts.OnToken(c)
	}
	return nil
}

// attach logs that an actor is present when its client first comes, so that the
// gate can wait for it.
func (h *Host) attach(r *remote) error {
	r.logging.Lock()
	defer r.logging.Unlock()
	if r.attached || r.left {
		return nil
	}
	select {
	case <-h.ended: // nothing more to log; but one may look
		return nil
	default:
	}
	if h.ctx.Err() != nil {
		return stopped()
	}
	if _, err := h.e.Connect(r.actor, driverToken, r.model); err != nil {
		return err
	}
	r.attached = true
	h.Kick()
	return nil
}

func (h *Host) detach(r *remote) error {
	r.logging.Lock()
	defer r.logging.Unlock()
	r.left = true
	if r.stdio || !slices.Contains(h.e.Connected(), r.actor) {
		return nil
	}
	_, err := h.e.Control(abi.ControlInput{Kind: "disconnect", ActorID: r.actor, Payload: map[string]abi.Value{"driver": abi.Str(driverToken)}})
	return err
}

// Attached lists, sorted, the actors with a token from OnToken whose client has
// come. Whoever ends the run logs that they leave.
func (h *Host) Attached() []string {
	return slices.DeleteFunc(h.e.Connected(), func(id string) bool {
		r, err := h.remote(id)
		return err != nil || !r.minted
	})
}

// Gone is closed when the actor loses its access or the host closes. It is a
// different channel each time the actor gets access.
func (h *Host) Gone(actorID string) (<-chan struct{}, error) {
	r, err := h.remote(actorID)
	if err != nil {
		return nil, err
	}
	return r.ctx.Done(), nil
}

// asking is remote for a request: one that came in with a token acts only for the
// actor as it was then, however long it took to arrive in full.
func (h *Host) asking(ctx context.Context, actorID string) (*remote, error) {
	r, err := h.remote(actorID)
	if who, ok := ctx.Value(actorKey{}).(*remote); err == nil && ok && who != r {
		err = noAccess()
	}
	return r, err
}

// Revoked reports whether the actor whose token came with a request has lost its
// access since.
func (h *Host) Revoked(ctx context.Context) bool {
	who, ok := ctx.Value(actorKey{}).(*remote)
	if !ok {
		return false
	}
	r, _ := h.remote(who.actor)
	return who != r
}

func (r *remote) gone() bool { return r.ctx.Err() != nil && r.h.ctx.Err() == nil }

// subscribe starts to listen. What happened until now is news to somebody who
// just came.
func (r *remote) subscribe() (<-chan engine.Wake, func()) {
	wakes, cancel := r.h.e.Subscribe(r.actor, true)
	r.wake(r.h.e.Last().Step)
	return wakes, cancel
}

func (r *remote) wake(step uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.woken = step
	close(r.change)
	r.change = make(chan struct{})
}

// news reports whether a step after since concerned the actor, and what is closed
// at the next such step.
func (r *remote) news(since uint64) (bool, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.woken > since, r.change
}

func (r *remote) follow(wakes <-chan engine.Wake, cancel func()) {
	defer cancel()
	defer r.cancel()
	for {
		select {
		case w := <-wakes:
			r.wake(w.Step)
		case <-r.lost:
			select {
			case w := <-wakes: // of the step that retired the actor
				r.wake(w.Step)
			default:
			}
			return
		case <-r.h.ctx.Done():
			return
		}
	}
}
