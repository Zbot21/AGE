package studio

import (
	"cmp"
	"net/http"
	"slices"

	"github.com/Zbot21/AGE/pkg/archive"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/story"
)

const (
	windowDefault = 10
	windowMost    = 500
	beatsShown    = 10
)

// alignment is how the steps of the two runs go together, in order of time.
type alignment struct {
	last   [2]store.StepRow // of either run when it was made
	about  *story.Comparison
	kinds  []string
	places []place2
	of     [2][]int32 // the place of each step of either run
}

// place2 is a pair of steps. A side without one has the step -1.
type place2 struct {
	time        uint64
	step        [2]int64
	kind, index int32
	events      [2]uint32
	salience    [2]int32
}

func (s *Server) align() (*alignment, error) {
	s.comparing.Lock()
	defer s.comparing.Unlock()
	var last [2]store.StepRow
	for i, r := range s.runs {
		var err error
		if last[i], err = r.LastStep(); err != nil {
			return nil, err
		}
	}
	if s.compared != nil && s.compared.last == last {
		return s.compared, nil
	}
	about, err := story.Compare(s.runs[0].Reader, s.runs[1].Reader)
	if err != nil {
		return nil, err
	}
	al := &alignment{last: last, about: about}
	kinds := map[string]int32{}
	err = archive.Align(s.runs[0].Reader, s.runs[1].Reader, 0, func(p archive.TickPair) error {
		at := place2{step: [2]int64{-1, -1}}
		for i, t := range []*archive.Tick{p.A, p.B} {
			if t == nil {
				continue
			}
			kind, ok := kinds[t.StepKind]
			if !ok {
				kind = int32(len(al.kinds))
				kinds[t.StepKind], al.kinds = kind, append(al.kinds, t.StepKind)
			}
			at.time, at.kind, at.index = t.Time, kind, int32(t.Index)
			at.step[i], at.events[i], at.salience[i] = int64(t.Step), uint32(t.Events), int32(t.MaxSalience)
			for uint64(len(al.of[i])) <= t.Step { // pairs that crossed come out of order
				al.of[i] = append(al.of[i], -1)
			}
			al.of[i][t.Step] = int32(len(al.places))
		}
		al.places = append(al.places, at)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.compared = al
	return al, nil
}

type (
	pairAnswer struct {
		Position int       `json:"position"` // among all pairs
		Time     uint64    `json:"time"`
		StepKind string    `json:"step_kind"`
		Index    int       `json:"index_within_group"`
		Common   bool      `json:"common"` // up to the fork, so the same step of both
		Base     *sideHead `json:"base"`   // null if that run has no such step
		Fork     *sideHead `json:"fork"`
	}
	sideHead struct {
		Step uint64 `json:"step"`
		// Of the raw world, so they are left out for the lens of an actor.
		Events      *uint32 `json:"events,omitempty"`
		MaxSalience *int32  `json:"max_salience,omitempty"`
	}
	currentPair struct {
		pairAnswer
		BaseFrame *summary `json:"base_frame"`
		ForkFrame *summary `json:"fork_frame"`
	}
	// summary is what a run has to show for a step.
	summary struct {
		Step        uint64   `json:"step"`
		Time        uint64   `json:"time"`
		StepKind    string   `json:"step_kind"`
		Role        string   `json:"role,omitempty"`   // of the actor whose lens it is
		Absent      bool     `json:"absent,omitempty"` // that actor is not in the world yet
		Actions     []action `json:"actions"`
		MoreActions bool     `json:"actions_truncated,omitempty"`
		Beats       []event  `json:"beats"` // the most salient events
		MaxSalience int64    `json:"max_salience"`
	}
)

func (al *alignment) pair(i int, raw bool) pairAnswer {
	p := &al.places[i]
	out := pairAnswer{Position: i, Time: p.time, StepKind: al.kinds[p.kind], Index: int(p.index),
		Common: p.step[0] >= 0 && uint64(p.step[0]) <= al.about.ForkStep && p.step[0] == p.step[1]}
	for side, to := range []**sideHead{&out.Base, &out.Fork} {
		if p.step[side] >= 0 {
			*to = &sideHead{Step: uint64(p.step[side])}
			if raw {
				(*to).Events, (*to).MaxSalience = &p.events[side], &p.salience[side]
			}
		}
	}
	return out
}

func (s *Server) compare(req *http.Request) (any, error) {
	if s.runs[1] == nil {
		return nil, notFound("Studio was started without --compare")
	}
	q := newQuery(req)
	actorID, window := q.lens(), q.int("window", windowDefault, 0, windowMost)
	side, name := 0, "step_a"
	if q.Get("step_a") == "" && q.Get("step_b") != "" {
		side, name = 1, "step_b"
	}
	if q.err != nil {
		return nil, q.err
	}
	al, err := s.align()
	if err != nil {
		return nil, err
	}
	at := -1
	if q.Get("position") != "" { // of a pair, whichever run has it
		if at = q.int("position", 0, 0, never); at >= len(al.places) {
			at = -1
		}
	} else if step := q.step(name, 0); step < uint64(len(al.of[side])) {
		at = int(al.of[side][step])
	}
	if q.err != nil {
		return nil, q.err
	}
	if at < 0 {
		return nil, &failure{http.StatusNotFound, "no_such_step", "the run has not come to this step"}
	}
	raw := actorID == ""
	now := currentPair{pairAnswer: al.pair(at, raw)}
	for i, to := range []**summary{&now.BaseFrame, &now.ForkFrame} {
		if step := al.places[at].step[i]; step >= 0 {
			if *to, err = s.runs[i].summary(actorID, uint64(step), al.kinds[al.places[at].kind]); err != nil {
				return nil, err
			}
			(*to).Time = now.Time
		}
	}
	pairs := []pairAnswer{}
	for i := max(0, at-window); i <= min(at+window, len(al.places)-1); i++ {
		pairs = append(pairs, al.pair(i, raw))
	}
	about := any(al.about)
	if !raw { // nor how it ends, or who the others are
		mine := slices.Clone(al.about.Causes)
		mine = slices.DeleteFunc(mine, func(c story.ForkCause) bool { return c.ActorID != "" && c.ActorID != actorID })
		about = map[string]any{"fork_step": al.about.ForkStep, "fork_note": al.about.ForkNote, "lineage": al.about.Lineage, "fork_causes": nonNil(mine)}
	}
	return map[string]any{"about": about, "total": len(al.places), "current": now, "pairs": pairs}, nil
}

func (r *run) summary(actorID string, step uint64, kind string) (*summary, error) {
	out := &summary{Step: step, StepKind: kind, Actions: []action{}, Beats: []event{}}
	l, err := r.lensOf(actorID, step)
	if isAbsent(err) {
		out.Absent = true
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	out.Role = l.role
	if out.Actions, out.MoreActions, err = r.actions(l, step, false); err != nil {
		return nil, err
	}
	evs, _, err := r.page(l, archive.EventQuery{EventFilter: archive.EventFilter{FromStep: step, ToStep: step}, Limit: stepEventsMost})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(evs, func(a, b event) int { return cmp.Compare(b.Salience, a.Salience) })
	if len(evs) > 0 {
		out.MaxSalience = evs[0].Salience
	}
	out.Beats = evs[:min(len(evs), beatsShown)]
	return out, nil
}
