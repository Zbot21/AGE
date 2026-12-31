package host

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"sync"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

// Resource names, as MCP lists them and actor_resource_reads records them.
const (
	URIState     = "age://view/state"
	URIChronicle = "age://view/chronicle"
	URIChannel   = "age://view/channel/" // followed by the escaped channel_id
	URIRules     = "age://cartridge/rules"
)

const (
	defaultMessages = 50
	maxMessages     = 200
)

// WriteJSON sends v as the body of a response.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status, b = http.StatusInternalServerError, []byte(`{"error":"internal","message":"the response could not be encoded"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(b)
}

type chroniclePage struct {
	Events []store.ActorEvent `json:"events"`
	Next   uint64             `json:"next_since_seq"` // continue from here
	More   bool               `json:"more"`
}

// Chronicle returns, as JSON, the events the actor saw after its own sequence
// number since.
func (h *Host) Chronicle(ctx context.Context, actorID string, since uint64) ([]byte, error) {
	if _, err := h.asking(ctx, actorID); err != nil {
		return nil, err
	}
	since = min(since, 1<<62)
	evs, err := h.e.Chronicle(actorID, since, maxPage+1)
	if err != nil {
		return nil, h.hide(err)
	}
	page := chroniclePage{Events: orEmpty(evs), Next: since, More: len(evs) > maxPage}
	page.Events = page.Events[:min(len(evs), maxPage)]
	if n := len(page.Events); n > 0 {
		page.Next = page.Events[n-1].Seq
	}
	return h.logRead(actorID, URIChronicle, map[string]uint64{"since_seq": since}, h.e.Last().Step, page)
}

// logRead encodes the result of a query and records that the actor saw it.
func (h *Host) logRead(actorID, uri string, query map[string]uint64, step uint64, result any) ([]byte, error) {
	body, err := json.Marshal(result)
	if err != nil {
		return nil, h.hide(err)
	}
	q, err := json.Marshal(query)
	if err == nil {
		err = h.e.RecordRead(actorID, uri, string(q), step, body)
	}
	return body, h.hide(err)
}

// ---- channels of @age/messages.star ----
//
// The engine knows nothing of channels. These functions read the entities and
// events that the library documents, and mirror the reading rules of its lens
// (_can_read, _reads_all, _reads_from and _project_channel in messages.star).

const (
	kindChannel   = "channel"
	hookDeliver   = "messages.deliver" // registered by messages.register_verbs
	evtPosted     = "message_posted"
	evtDelivered  = "message_delivered"
	evtForged     = "message_forged"
	relMember     = "MEMBER_OF"
	relPosted     = "POSTED_IN"
	archiveChunk  = 500
	policyFull    = "full_on_join"
	visiblePublic = "public"
	visibleRole   = "role"
)

// HasChannels reports whether the cartridge has channels to read.
func (h *Host) HasChannels() (found bool) {
	m := h.e.Manifest()
	if slices.Contains(m.EntityKinds, kindChannel) || slices.Contains(m.Hooks, hookDeliver) {
		return true
	}
	for _, a := range h.e.Actors() { // any will do
		h.e.Read(a.ActorID, func(_ abi.ActorRecord, w abi.WorldReadOnly, _ func() (abi.StateSnapshot, error)) error {
			found = len(w.EntitiesByKind(kindChannel)) > 0
			return nil
		})
		break
	}
	return found
}

// message is a message as project_channels shows it: players get sender, the
// roles that see everything get the rest.
type message struct {
	Seq        int64  `json:"seq"`
	Body       string `json:"body"`
	PhaseName  string `json:"phase_name"`
	PostedStep int64  `json:"posted_step"`
	PostedTime int64  `json:"posted_time"`
	Sender     string `json:"sender,omitempty"`
	*truth
}

type truth struct {
	Claimed   string `json:"claimed_sender_id"`
	True      string `json:"true_sender_id"`
	Forged    bool   `json:"forged"`
	Delivered bool   `json:"delivered"`
	DeliverAt int64  `json:"deliver_at_time"`
}

type channelPage struct {
	ChannelID   string           `json:"channel_id"`
	Name        string           `json:"name"`
	Messages    []message        `json:"messages"`
	Next        int64            `json:"next_after_seq"` // continue from here
	More        bool             `json:"more"`
	Step        uint64           `json:"step"`
	Affordances []abi.Affordance `json:"affordances"`
}

// Channel returns, as JSON, up to limit messages of a channel after seq after,
// oldest first, that the actor may read. Recent ones come from the world and
// compacted ones from the actor's chronicle; which is which does not show. It
// runs no step and logs no input. limit 0 means the default.
func (h *Host) Channel(ctx context.Context, actorID, channelID string, after, limit uint64) ([]byte, error) {
	if _, err := h.asking(ctx, actorID); err != nil {
		return nil, err
	}
	if limit == 0 {
		limit = defaultMessages
	}
	limit = min(limit, maxMessages)
	missing := refuse(http.StatusNotFound, "not_found", "there is no channel %q that you can read", channelID)

	page := channelPage{ChannelID: channelID, Messages: []message{}}
	found := map[int64]message{}
	var all, readable bool // the actor sees the truth; the actor may read here at all
	var role string
	var first, archived int64
	start := int64(min(after, 1<<62)) + 1
	err := h.e.Read(actorID, func(actor abi.ActorRecord, w abi.WorldReadOnly, look func() (abi.StateSnapshot, error)) error {
		view, err := look()
		if err != nil {
			return err
		}
		page.Step, page.Affordances = view.Step, orEmpty(view.Affordances)
		// The cartridge's own lens decides whether the actor knows of the channel.
		if !actor.Active || !slices.ContainsFunc(view.Entities, func(e abi.Entity) bool { return e.Kind == kindChannel && e.ID == channelID }) {
			return missing
		}
		ch, ok := w.GetEntity(channelID)
		if !ok || ch.Kind != kindChannel {
			return missing
		}
		page.Name, archived = ch.Props["name"].String, ch.Props["archived_before_seq"].Int64
		var member map[string]abi.Value
		if actor.EntityID != "" {
			for _, r := range w.OutEdges(actor.EntityID, relMember) {
				if r.ToID == channelID {
					member = r.Meta
				}
			}
		}
		role = actor.Role
		all = role == RoleDM || actor.Role == "observer"
		public := ch.Props["visibility_mode"].String == visiblePublic
		byRole := ch.Props["visibility_mode"].String == visibleRole &&
			slices.ContainsFunc(ch.Props["allowed_roles"].List, func(v abi.Value) bool { return v.String == actor.Role })
		readable = all || public || byRole || member["can_read"].Bool
		whole := all || (ch.Props["history_policy"].String == policyFull && (public || byRole))
		first = 1
		if member["can_read"].Bool && !whole { // a membership that grants no reading sets no limit
			first = member["joined_at_seq"].Int64
		}
		if !readable {
			return missing
		}
		for _, r := range w.InEdges(channelID, relPosted) {
			seq := r.Meta["seq"].Int64
			m, ok := w.GetEntity(r.FromID)
			if !ok || seq < start {
				continue
			}
			reader := slices.ContainsFunc(m.Props["readers"].List, func(v abi.Value) bool { return v.String == actorID })
			if all || (m.Props["delivered"].Bool && (whole || (seq >= first && reader))) {
				found[seq] = messageOf(m.Props, all)
			}
		}
		return nil
	})
	if err != nil {
		return nil, h.hide(err)
	}

	if from := max(start, first); from <= archived {
		if err := h.archived(marksKey{actorID, role, channelID}, all, from, archived, int(limit), found); err != nil {
			return nil, h.hide(err)
		}
	}
	seqs := make([]int64, 0, len(found))
	for seq := range found {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	page.More = uint64(len(seqs)) > limit
	page.Next = start - 1
	for _, seq := range seqs[:min(uint64(len(seqs)), limit)] {
		page.Messages, page.Next = append(page.Messages, found[seq]), seq
	}
	return h.logRead(actorID, URIChannel+url.PathEscape(channelID), map[string]uint64{"after_seq": after, "limit": limit}, page.Step, page)
}

func messageOf(p map[string]abi.Value, all bool) message {
	m := message{Seq: p["seq"].Int64, Body: p["body"].String, PhaseName: p["phase_name"].String,
		PostedStep: p["posted_step"].Int64, PostedTime: p["posted_time"].Int64}
	claimed := p["claimed_sender_id"].String
	if !all {
		m.Sender = claimed
		return m
	}
	m.truth = &truth{Claimed: claimed, True: p["true_sender_id"].String, Delivered: p["delivered"].Bool, DeliverAt: p["deliver_at_time"].Int64}
	m.Forged = m.Claimed != m.True
	return m
}

// marks remember how far into the chronicle an actor must look for the messages of
// a channel, so that paging through a long one does not start over every time. A
// mark is a cursor before which the actor sees no message beyond seq. Events never
// change, and what a role shows of them does not either, so marks stay true.
type marks struct {
	mu sync.Mutex
	m  map[marksKey][]mark
}

type marksKey struct{ actor, role, channel string }

type mark struct {
	cursor uint64
	seq    int64
}

// before returns the furthest cursor that is not beyond any message from seq first.
func (m *marks) before(k marksKey, first int64) (best mark) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, x := range m.m[k] { // both fields grow
		if x.seq < first {
			best = x
		}
	}
	return best
}

func (m *marks) add(k marksKey, x mark) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m == nil {
		m.m = map[marksKey][]mark{}
	}
	if have := m.m[k]; len(have) == 0 || have[len(have)-1].cursor < x.cursor {
		m.m[k] = append(have, x)
	}
}

// archived adds the messages from first to last that are no longer in the world,
// as far as the actor's chronicle has them; it may stop after limit+1. A message
// was compacted only after it was delivered, so its arrival is on record: as
// message_posted if it arrived at once, else as message_delivered.
func (h *Host) archived(key marksKey, all bool, first, last int64, limit int, found map[int64]message) error {
	types := []string{evtPosted, evtDelivered}
	if all {
		types = append(types, evtForged)
	}
	due, author := map[int64]int64{}, map[int64]string{}
	old := map[int64]message{}
	// Without a gap in the seqs nothing that arrives later can come in between.
	enough := func() bool {
		for seq := first; seq <= first+int64(limit); seq++ {
			_, a := old[seq]
			_, b := found[seq]
			if !a && !b {
				return false
			}
		}
		return true
	}
	for at := h.marks.before(key, first); ; {
		// One chunk more than enough: a forgery is on record right after its message.
		done := enough()
		rows, next, err := h.e.VisibleEvents(key.actor, key.role, types, at.cursor, archiveChunk)
		if err != nil {
			return err
		}
		for _, r := range rows {
			p := r.Event.Payload
			seq := p["seq"].Int64
			if p["channel_id"].String != key.channel {
				continue
			}
			at.seq = max(at.seq, seq)
			if seq < first || seq > last {
				continue
			}
			if _, hot := found[seq]; hot {
				continue
			}
			if r.Event.Type == evtForged {
				author[seq] = p["true_sender_id"].String
				continue
			}
			if t, travels := p["deliver_at_time"]; travels { // sent, not yet arrived
				due[seq] = t.Int64
				continue
			}
			old[seq] = messageOf(p, all)
		}
		if done || len(rows) < archiveChunk {
			break
		}
		at.cursor = next
		h.marks.add(key, at)
	}
	for seq, m := range old {
		if all {
			m.Delivered, m.DeliverAt, m.True = true, m.PostedTime, m.Claimed
			if at, ok := due[seq]; ok {
				m.DeliverAt = at
			}
			if id, ok := author[seq]; ok {
				m.True, m.Forged = id, true
			}
			m.Forged = m.True != m.Claimed
		}
		found[seq] = m
	}
	return nil
}
