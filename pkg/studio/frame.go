package studio

import (
	"cmp"
	"encoding/json"
	"fmt"
	"iter"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/archive"
	"github.com/Zbot21/AGE/pkg/store"
)

// Bounds on one frame, whatever the size of the world.
const (
	entitiesDefault  = 500
	entitiesMost     = 5000
	relationsMost    = 2000
	actionsMost      = 200
	stepEventsMost   = 500
	channelsMost     = 100
	channelMessages  = 50
	viewsKept        = 4
	viewEntitiesKept = 20_000
)

type (
	frameAnswer struct {
		Step     uint64 `json:"step"`
		Time     uint64 `json:"time"`
		StepKind string `json:"step_kind"`
		LastStep uint64 `json:"last_step"`
		Lens     string `json:"lens"`           // "raw" or "actor:<id>"
		Role     string `json:"role,omitempty"` // of the actor, at this step
		View     *view  `json:"view,omitempty"` // of the actor

		Kinds       map[string]int `json:"kinds"` // how many entities there are of each
		Total       int            `json:"entity_total"`
		Entities    []*abi.Entity  `json:"entities"`    // by ID
		Next        *string        `json:"next_cursor"` // null at the end
		Relations   []abi.Relation `json:"relations"`   // of the entities on this page
		MoreRels    bool           `json:"relations_truncated,omitempty"`
		Bounds      *box           `json:"bounds,omitempty"` // of all entities with a place, if asked for
		Actors      []actorNow     `json:"actors"`
		MoreActors  bool           `json:"actors_truncated,omitempty"`
		Diff        *diff          `json:"lens_diff,omitempty"`
		Actions     []action       `json:"actions"`
		MoreActions bool           `json:"actions_truncated,omitempty"`
		Events      []event        `json:"events"` // of this step
		MoreEvents  bool           `json:"events_truncated,omitempty"`
		Channels    []channel      `json:"channels"`
		Gate        *gateAnswer    `json:"gate,omitempty"`
	}
	view struct {
		Source      archive.ViewStatus `json:"source"`  // verified_recorded: kept by --record-views; verified_reconstructed: made again
		Proven      bool               `json:"proven"`  // it has the hash of what the actor looked at
		Damaged     bool               `json:"damaged"` // a kept view was left out, as it does not have its own hash
		Status      abi.GateStatus     `json:"status"`
		Affordances []abi.Affordance   `json:"affordances"`
	}
	actorNow struct {
		abi.ActorRecord
	}
	action struct {
		ActorID      string               `json:"actor_id"`
		Role         string               `json:"role"`
		ModelID      string               `json:"model_id"`
		Kind         string               `json:"kind"` // "action" or "bot_action"
		RequestID    string               `json:"request_id"`
		Step         uint64               `json:"step"` // it was admitted for
		BasisStep    uint64               `json:"basis_step"`
		Verb         string               `json:"verb"`
		Args         map[string]abi.Value `json:"args"`
		Status       string               `json:"status"` // as of this step
		ResolvedStep *uint64              `json:"resolved_step"`
		Result       json.RawMessage      `json:"result,omitempty"`
		Rationale    string               `json:"rationale"`
		Verification archive.ViewStatus   `json:"view_verification"`
		Reads        []read               `json:"reads"`
		Telemetry    *archive.Telemetry   `json:"runner_telemetry"`
	}
	read struct {
		Step  uint64 `json:"step"`
		URI   string `json:"uri"`
		Query string `json:"query"`
	}
	diff struct {
		Hidden      []*abi.Entity `json:"hidden"` // entities of the raw world that the view lacks
		HiddenTotal int           `json:"hidden_total"`
		Next        *string       `json:"next_cursor"`
		Masked      []masked      `json:"masked"` // among the entities on this page
	}
	masked struct {
		ID      string               `json:"id"`
		Omitted map[string]abi.Value `json:"omitted"` // properties that the view lacks, with their true values
		Changed map[string]abi.Value `json:"changed"` // properties with another value in the view, with their true values
	}
	channel struct {
		ID         string    `json:"id"`
		Name       string    `json:"name"`
		Visibility string    `json:"visibility_mode"`
		History    string    `json:"history_policy"`
		Locked     bool      `json:"locked"`
		Members    []string  `json:"members"`
		Hidden     []string  `json:"hidden_members,omitempty"` // raw world only
		Messages   []message `json:"messages"`                 // the latest, oldest first
		More       bool      `json:"messages_truncated,omitempty"`
	}
	message struct {
		Seq    int64  `json:"seq"`
		Step   int64  `json:"step"`
		Time   int64  `json:"time"`
		Phase  string `json:"phase_name"`
		Sender string `json:"sender"` // as readers are told
		Body   string `json:"body"`
		// Raw world only.
		TrueSender string `json:"true_sender,omitempty"`
		Forged     bool   `json:"forged,omitempty"`
		InTransit  bool   `json:"in_transit,omitempty"`
	}
	box struct {
		MinX int64 `json:"min_x"`
		MinY int64 `json:"min_y"`
		MaxX int64 `json:"max_x"`
		MaxY int64 `json:"max_y"`
	}
)

// place returns where an entity is, if it has numbers for that: x and y, or col and row.
func place(e *abi.Entity) (x, y int64, ok bool) {
	for _, names := range [][2]string{{"x", "y"}, {"col", "row"}} {
		x, y := e.Props[names[0]], e.Props[names[1]]
		if x.Kind == abi.ValInt64 && y.Kind == abi.ValInt64 {
			return x.Int64, y.Int64, true
		}
	}
	return 0, 0, false
}

// filter selects entities.
type filter struct {
	id, kind, text string
	in             *box
}

func (f *filter) fits(e *abi.Entity) bool {
	if f.id != "" && e.ID != f.id || f.kind != "" && e.Kind != f.kind {
		return false
	}
	if f.in != nil {
		if x, y, ok := place(e); !ok || x < f.in.MinX || x > f.in.MaxX || y < f.in.MinY || y > f.in.MaxY {
			return false
		}
	}
	return f.text == "" || strings.Contains(strings.ToLower(e.ID), f.text) ||
		slices.ContainsFunc(e.Tags, func(t string) bool { return strings.Contains(strings.ToLower(t), f.text) })
}

func (q *query) filter() (f filter) {
	f.id, f.kind, f.text = q.Get("entity_id"), q.Get("kind"), strings.ToLower(q.Get("q"))
	if s := q.Get("bbox"); s != "" {
		var n [4]int64
		parts := strings.Split(s, ",")
		if len(parts) != 4 {
			q.wrong("bbox must be min_x,min_y,max_x,max_y")
			return f
		}
		for i, p := range parts {
			v, err := strconv.ParseInt(p, 10, 64)
			if err != nil {
				q.wrong("bbox must be min_x,min_y,max_x,max_y in whole numbers")
			}
			n[i] = v
		}
		f.in = &box{n[0], n[1], n[2], n[3]}
	}
	return f
}

// take returns the first limit entities that fit, and where to go on after them.
func take(all iter.Seq[*abi.Entity], f *filter, limit int) (out []*abi.Entity, next *string) {
	out = []*abi.Entity{}
	for e := range all {
		if !f.fits(e) {
			continue
		}
		if len(out) == limit {
			return out, &out[limit-1].ID
		}
		out = append(out, e)
	}
	return out, nil
}

func boundsOf(all iter.Seq[*abi.Entity]) *box {
	var b *box
	for e := range all {
		if x, y, ok := place(e); ok {
			if b == nil {
				b = &box{math.MaxInt64, math.MaxInt64, math.MinInt64, math.MinInt64}
			}
			b.MinX, b.MinY, b.MaxX, b.MaxY = min(b.MinX, x), min(b.MinY, y), max(b.MaxX, x), max(b.MaxY, y)
		}
	}
	return b
}

func (s *Server) frame(req *http.Request) (any, error) {
	q := newQuery(req)
	r := s.run(q)
	f, limit, cursor := q.filter(), q.int("entity_limit", entitiesDefault, 1, entitiesMost), q.Get("entity_cursor")
	actorID, against := q.lens(), q.oneOf("diff_against", "", "raw")
	rebuild, bounds, gate := q.oneOf("verify", "recorded", "reconstruct") == "reconstruct", q.flag("bounds"), q.flag("gate")
	step, err := r.at(q, "step")
	if err != nil {
		return nil, err
	}
	last, err := r.LastStep()
	if err != nil {
		return nil, err
	}
	out := &frameAnswer{LastStep: last.Step, Lens: "raw", Actions: []action{}, Channels: []channel{}, Actors: []actorNow{}, Relations: []abi.Relation{}}
	var l lens
	var v *shown
	if actorID == "" {
		err = r.raw(out, step, &f, cursor, limit, bounds)
	} else {
		if l, err = r.lensOf(actorID, step); err == nil {
			v, err = r.seen(out, l, step, last.Step, &f, cursor, limit, bounds)
		}
		if err == nil && against != "" {
			out.Diff, err = r.diff(out, v, &f, q.Get("diff_cursor"), limit)
		}
	}
	if err != nil {
		return nil, err
	}
	if out.Actions, out.MoreActions, err = r.actions(l, step, rebuild); err != nil {
		return nil, err
	}
	if out.Events, out.MoreEvents, err = r.page(l, archive.EventQuery{EventFilter: archive.EventFilter{FromStep: step, ToStep: step}, Limit: stepEventsMost}); err != nil {
		return nil, err
	}
	if gate {
		if out.Gate, err = r.gate(step, l.actor); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// raw fills in the world as it was, straight from the rebuilt state.
func (r *run) raw(out *frameAnswer, step uint64, f *filter, cursor string, limit int, bounds bool) error {
	st, err := r.State(step)
	if err != nil {
		return err
	}
	out.Step, out.Time, out.StepKind = st.Row.Step, st.Row.Time, st.Row.StepKind
	out.Kinds, out.Total = st.Graph.KindCounts(), st.Graph.EntityCount()
	w := store.NewOverlay(st.Graph)
	if f.id != "" {
		out.Entities = []*abi.Entity{}
		if e, ok := w.GetEntity(f.id); ok {
			out.Entities = append(out.Entities, e)
		}
	} else {
		out.Entities, out.Next = take(st.Graph.EntitiesAfter(f.kind, cursor), f, limit)
	}
	for _, e := range out.Entities {
		out.relate(w.OutEdges(e.ID, ""))
		if f.id != "" {
			for _, rel := range w.InEdges(e.ID, "") {
				if rel.FromID != e.ID { // else it is among the others already
					out.relate([]abi.Relation{rel})
				}
			}
		}
	}
	if bounds {
		out.Bounds = boundsOf(st.Graph.EntitiesAfter("", ""))
	}
	actors := w.Actors()
	names := map[string]string{} // by entity
	for i, a := range actors {
		if a.EntityID != "" {
			names[a.EntityID] = a.ActorID
		}
		if i < maxActors {
			out.Actors = append(out.Actors, actorNow{a})
		}
	}
	out.MoreActors = len(actors) > maxActors
	for ch := range st.Graph.EntitiesAfter("channel", "") {
		if len(out.Channels) == channelsMost {
			break
		}
		out.Channels = append(out.Channels, rawChannel(w, ch, names))
	}
	return nil
}

func (out *frameAnswer) relate(rels []abi.Relation) {
	if room := relationsMost - len(out.Relations); len(rels) > room {
		rels, out.MoreRels = rels[:room], true
	}
	out.Relations = append(out.Relations, rels...)
}

// rawChannel reads a channel of @age/messages.star with the messages that are still
// in the world. Older ones are in the chronicle.
func rawChannel(w *store.Overlay, ch *abi.Entity, names map[string]string) channel {
	p := ch.Props
	out := channel{ID: ch.ID, Name: p["name"].String, Visibility: p["visibility_mode"].String, History: p["history_policy"].String, Locked: p["locked"].Bool,
		Members: []string{}, Messages: []message{}}
	name := func(id string) string { return cmp.Or(names[id], id) }
	for _, rel := range w.InEdges(ch.ID, "MEMBER_OF") {
		switch {
		case len(out.Members)+len(out.Hidden) == maxActors:
		case rel.Meta["hidden_member"].Bool:
			out.Hidden = append(out.Hidden, name(rel.FromID))
		case rel.Meta["can_read"].Bool:
			out.Members = append(out.Members, name(rel.FromID))
		}
	}
	posted := w.InEdges(ch.ID, "POSTED_IN")
	slices.SortFunc(posted, func(a, b abi.Relation) int { return cmp.Compare(a.Meta["seq"].Int64, b.Meta["seq"].Int64) })
	if out.More = len(posted) > channelMessages; out.More {
		posted = posted[len(posted)-channelMessages:]
	}
	for _, rel := range posted {
		if e, ok := w.GetEntity(rel.FromID); ok {
			m := newMessage(e.Props)
			m.TrueSender = e.Props["true_sender_id"].String
			m.Forged = m.TrueSender != "" && m.TrueSender != m.Sender // messages made without the library may not say
			delivered, told := e.Props["delivered"]
			m.InTransit = told && !delivered.Bool
			out.Messages = append(out.Messages, m)
		}
	}
	return out
}

func newMessage(p map[string]abi.Value) message {
	return message{Seq: p["seq"].Int64, Step: p["posted_step"].Int64, Time: p["posted_time"].Int64, Phase: p["phase_name"].String,
		Sender: cmp.Or(p["sender"].String, p["claimed_sender_id"].String), Body: p["body"].String}
}

// ---- what an actor saw ----

// shown is the view of an actor in a form to look things up in.
type shown struct {
	*archive.ActorView
	step     uint64
	actor    string
	entities []*abi.Entity // by ID
	kinds    map[string]int
	stamp    string // of the save, if it was the last step then: the actor may yet be shown another
}

// views keeps the last few, for whoever goes through one page by page.
type views struct {
	mu   sync.Mutex
	list []*shown // the most recently used first
}

// stamp changes whenever somebody writes to the save.
func (r *run) stamp() string {
	var b strings.Builder
	for _, path := range []string{r.path, r.path + "-wal"} {
		if at, err := os.Stat(path); err == nil {
			fmt.Fprint(&b, at.Size(), " ", at.ModTime().UnixNano(), ";")
		}
	}
	return b.String()
}

func (r *run) view(l lens, step, last uint64) (*shown, error) {
	r.views.mu.Lock()
	defer r.views.mu.Unlock()
	stamp := r.stamp() // before the view is read, so that a write in between shows
	for i, v := range r.views.list {
		if v.step == step && v.actor == l.actor {
			r.views.list = slices.Delete(r.views.list, i, i+1)
			if v.stamp != "" && v.stamp != stamp {
				break
			}
			r.views.list = slices.Insert(r.views.list, 0, v)
			return v, nil
		}
	}
	served, err := r.ServedView(step, l.actor)
	if err != nil {
		return nil, err
	}
	v := &shown{ActorView: served, step: step, actor: l.actor, kinds: map[string]int{}}
	for i := range served.Entities {
		v.entities = append(v.entities, &served.Entities[i])
		v.kinds[served.Entities[i].Kind]++
	}
	slices.SortStableFunc(v.entities, func(a, b *abi.Entity) int { return cmp.Compare(a.ID, b.ID) })
	if step == last {
		v.stamp = stamp
	}
	r.views.list = slices.Insert(r.views.list, 0, v)
	n := 0
	for i, v := range r.views.list {
		if n += len(v.entities); i > 0 && (n > viewEntitiesKept || i >= viewsKept) {
			clear(r.views.list[i:])
			r.views.list = r.views.list[:i]
			break
		}
	}
	return v, nil
}

func (v *shown) after(id string) iter.Seq[*abi.Entity] {
	i, _ := slices.BinarySearchFunc(v.entities, id, func(e *abi.Entity, id string) int { return cmp.Compare(e.ID, id) })
	for i < len(v.entities) && v.entities[i].ID == id && id != "" {
		i++
	}
	return slices.Values(v.entities[i:])
}

func (v *shown) find(id string) *abi.Entity {
	i, ok := slices.BinarySearchFunc(v.entities, id, func(e *abi.Entity, id string) int { return cmp.Compare(e.ID, id) })
	if !ok {
		return nil
	}
	return v.entities[i]
}

// seen fills in what an actor was shown, and nothing else.
func (r *run) seen(out *frameAnswer, l lens, step, last uint64, f *filter, cursor string, limit int, bounds bool) (*shown, error) {
	v, err := r.view(l, step, last)
	if err != nil {
		return nil, err
	}
	out.Step, out.Time, out.StepKind = v.Step, v.Time, v.StepKind
	out.Lens, out.Role = "actor:"+l.actor, v.Role
	out.View = &view{v.ActorView.Status, v.Proven, v.Damaged, v.ServedView.Status, nonNil(v.Affordances)}
	out.Kinds, out.Total = v.kinds, len(v.entities)
	if f.id != "" {
		out.Entities = []*abi.Entity{}
		if e := v.find(f.id); e != nil {
			out.Entities = append(out.Entities, e)
		}
	} else {
		out.Entities, out.Next = take(v.after(cursor), f, limit)
	}
	onPage := map[string]bool{}
	for _, e := range out.Entities {
		onPage[e.ID] = true
	}
	for _, rel := range v.Relations {
		if onPage[rel.FromID] || f.id != "" && onPage[rel.ToID] {
			if out.relate([]abi.Relation{rel}); out.MoreRels {
				break
			}
		}
	}
	if bounds {
		out.Bounds = boundsOf(v.after(""))
	}
	for i, a := range v.Actors {
		if out.MoreActors = i == maxActors; out.MoreActors {
			break
		}
		out.Actors = append(out.Actors, actorNow{a})
	}
	for _, e := range v.entities {
		if e.Kind == "channel" && len(out.Channels) < channelsMost {
			out.Channels = append(out.Channels, seenChannel(e))
		}
	}
	return v, nil
}

// seenChannel reads a channel as project_channels of @age/messages.star shows it.
func seenChannel(e *abi.Entity) channel {
	p := e.Props
	out := channel{ID: e.ID, Name: p["name"].String, Visibility: p["visibility_mode"].String, History: p["history_policy"].String, Locked: p["locked"].Bool,
		Members: []string{}, Messages: []message{}, More: p["truncated"].Bool}
	for _, id := range p["members"].List[:min(len(p["members"].List), maxActors)] {
		out.Members = append(out.Members, id.String)
	}
	list := p["messages"].List
	if len(list) > channelMessages {
		list, out.More = list[len(list)-channelMessages:], true
	}
	for _, m := range list {
		out.Messages = append(out.Messages, newMessage(m.Map))
	}
	return out
}

// diff compares what an actor was shown with the world.
func (r *run) diff(out *frameAnswer, v *shown, f *filter, cursor string, limit int) (*diff, error) {
	st, err := r.State(v.step)
	if err != nil {
		return nil, err
	}
	d := &diff{Hidden: []*abi.Entity{}, Masked: []masked{}}
	w := store.NewOverlay(st.Graph)
	all := st.Graph.EntitiesAfter(f.kind, "")
	if f.id != "" {
		all = slices.Values([]*abi.Entity{})
		if e, ok := w.GetEntity(f.id); ok {
			all = slices.Values([]*abi.Entity{e})
		}
	}
	for e := range all {
		if !f.fits(e) || v.find(e.ID) != nil {
			continue
		}
		d.HiddenTotal++
		switch {
		case e.ID <= cursor:
		case len(d.Hidden) < limit:
			d.Hidden = append(d.Hidden, e)
		case d.Next == nil:
			d.Next = &d.Hidden[limit-1].ID
		}
	}
	for _, e := range out.Entities {
		truth, ok := w.GetEntity(e.ID)
		if !ok { // made by the lens
			continue
		}
		m := masked{ID: e.ID, Omitted: map[string]abi.Value{}, Changed: map[string]abi.Value{}}
		for k, is := range truth.Props {
			if told, ok := e.Props[k]; !ok {
				m.Omitted[k] = is
			} else if !told.Equal(is) {
				m.Changed[k] = is
			}
		}
		if len(m.Omitted)+len(m.Changed) > 0 {
			d.Masked = append(d.Masked, m)
		}
	}
	return d, nil
}

// actions returns what was done in a step: by everybody in the raw world, and in the
// lens of an actor by that actor alone.
func (r *run) actions(l lens, step uint64, rebuild bool) ([]action, bool, error) {
	found, more, err := r.ActionsAt(step, l.actor, actionsMost)
	if err != nil {
		return nil, false, err
	}
	out := make([]action, len(found))
	for i := range found {
		a := &found[i]
		out[i] = action{ActorID: a.ActorID, Role: a.Role, ModelID: a.ModelID, Kind: a.Kind, RequestID: a.RequestID, Step: a.Step, BasisStep: a.BasisStep,
			Verb: a.Verb, Args: a.Args, Status: a.Status, Result: a.Result, Rationale: a.Rationale, Reads: []read{}}
		if a.Args == nil {
			out[i].Args = map[string]abi.Value{}
		}
		if !a.Pending() {
			out[i].ResolvedStep = &a.ResolvedStep
		}
		for _, v := range a.Reads[max(0, len(a.Reads)-readsMost):] { // the latest
			out[i].Reads = append(out[i].Reads, read{v.Step, v.URI, v.Query})
		}
		if out[i].Verification, err = r.VerifyView(&a.InputRow, false); err != nil {
			return nil, false, err
		}
		if rebuild && out[i].Verification == archive.ViewUnverifiable {
			if out[i].Verification, err = r.VerifyView(&a.InputRow, true); err != nil {
				return nil, false, err
			}
		}
		if out[i].Telemetry, err = r.TelemetryOf(archive.ActionRef{ActorID: a.ActorID, RequestID: a.RequestID}); err != nil {
			return nil, false, err
		}
	}
	return out, more, nil
}
