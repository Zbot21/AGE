package engine

import (
	"errors"
	"slices"
	"strings"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/conflict"
	"github.com/Zbot21/AGE/pkg/store"
)

// resolverBatch names the changes and events that ResolveConflicts adds.
const resolverBatch = "resolve_conflicts"

// candidate is one action of a simultaneous step. It has either failed, or it is
// a batch that may still be merged.
type candidate struct {
	in  *input
	id  string // batch ID, unique in the step
	b   batch
	evs []abi.Event
	// meta is what the verb had to say to ResolveConflicts.
	meta map[string]abi.Value
	fail *failure
}

// failure is why a candidate takes no part in the step.
type failure struct {
	status, code, msg string
	detail            string // for the operator
	silent            bool   // no diagnostic event
}

func (c *candidate) scriptError(err error) {
	c.fail = &failure{status: store.StatusDropped, code: "script_error", msg: "the action could not be processed", detail: err.Error()}
}

// simultaneous is Phases 3 to 6 of a simultaneous step. All actions are computed
// from the world as it is after Phase 2; what comes out is merged, and the
// end-of-step hooks run on the result. If the world is then unsound, the action
// with the lowest priority is left out and everything after the computing is done
// again. Only a world that is unsound without any action halts the run.
func (r *run) simultaneous(ordered []*input) error {
	cands := r.compute(ordered)
	start := r.mark()
	for {
		merged, err := r.merge(cands)
		if err != nil {
			return err
		}
		ok, reason := merged.failed == nil, ""
		if ok {
			if ok, reason, err = r.validate(r.ov.DirtySince(start.sp)); err != nil {
				return r.e.halt("ValidateInvariants failed", err)
			}
		}
		if ok {
			r.report(cands, merged)
			if err := r.endHooks(); err != nil {
				return err
			}
			r.e.phase(5)
			if ok, reason, err = r.validate(r.ov.Dirty()); err != nil {
				return r.e.halt("ValidateInvariants failed", err)
			}
			if ok {
				return r.commit()
			}
		}
		r.reset(start)
		out := merged.lowest(cands)
		if out == nil {
			return r.e.halt("an end-of-step invariant is broken", errors.New(reason))
		}
		if merged.failed == nil {
			out.fail = &failure{status: store.StatusDropped, code: "invariant_violation", msg: "the action would break a rule of the world", detail: reason}
		}
		r.e.phase(3)
	}
}

// mark is a point of the run that reset returns to.
type mark struct {
	sp                     store.Savepoint
	events, audit, settled int
	sameStep               int
}

func (r *run) mark() mark {
	return mark{r.ov.Savepoint(), len(r.events), len(r.audit), len(r.settled), r.sameStep}
}

func (r *run) reset(m mark) {
	r.ov.Rollback(m.sp)
	r.events, r.audit, r.settled, r.sameStep = r.events[:m.events], r.audit[:m.audit], r.settled[:m.settled], m.sameStep
}

// compute runs every action on the same world. Each batch is tried on its own,
// so that a mistake in one is not blamed on another, and taken back. Only the ID
// counters keep moving, because no two batches may be given the same ID.
func (r *run) compute(ordered []*input) []*candidate {
	named := map[string]int{}
	for _, in := range ordered {
		named[in.row.RequestID]++
	}
	cands := make([]*candidate, len(ordered))
	for i, in := range ordered {
		c := &candidate{in: in, id: in.row.RequestID, b: batch{id: in.row.RequestID, actor: in.row.ActorID}}
		if named[c.id] > 1 {
			c.id = RequestRef(in.row.ActorID, in.row.RequestID)
		}
		cands[i] = c
		before := r.ov.Savepoint()
		w, out, can, err := r.callVerb(in)
		if err == nil && can && out.Error == "" {
			c.b.muts, c.meta = out.Mutations, out.Meta
			after := r.ov.Savepoint()
			if err = r.stage(&c.b); err == nil {
				r.ov.Rollback(after)
				c.evs, err = r.stampEvents(out.Events, w, nil)
			}
		}
		switch {
		case err != nil:
			c.scriptError(err)
		case !can:
			c.fail = &failure{status: store.StatusFizzled, code: "action_fizzled", msg: "the action is no longer possible"}
		case out.Error != "":
			c.fail = &failure{status: store.StatusRejected, code: "rule_rejected", msg: strings.ToValidUTF8(out.Error, "�"), silent: true}
		default:
			continue
		}
		r.ov.Rollback(before)
	}
	return cands
}

// merger is the outcome of one attempt to merge the candidates.
type merger struct {
	accepted []*candidate // in order of priority
	dropped  map[*candidate]string
	failed   *candidate // did not fit on top of the others; nothing is staged then

	resolver *batch // what ResolveConflicts added
	evs      []abi.Event
}

// lowest returns the candidate to leave out next, or nil if there is none left:
// the one that did not fit, else the accepted one with the lowest priority.
func (m *merger) lowest(cands []*candidate) *candidate {
	if m.failed != nil {
		return m.failed
	}
	if n := len(m.accepted); n > 0 {
		return m.accepted[n-1]
	}
	for _, c := range slices.Backward(cands) { // the resolver dropped them all and made its own changes
		if c.fail == nil {
			return c
		}
	}
	return nil
}

// merge settles the conflicts between the candidates that have not failed, and
// stages those that are accepted, in order of priority. An error means that the
// run has halted.
func (r *run) merge(cands []*candidate) (*merger, error) {
	m := &merger{dropped: map[*candidate]string{}}
	var live []*candidate
	var batches []abi.CandidateBatch
	for i, c := range cands {
		if c.fail == nil {
			live = append(live, c)
			batches = append(batches, abi.CandidateBatch{BatchID: c.id, Source: "verb", ActorID: c.in.row.ActorID, Verb: c.in.row.Verb,
				Priority: i, Mutations: c.b.muts, Events: c.evs, Meta: c.meta})
		}
	}
	set := conflict.Detect(batches)
	accepted := set.RejectAll() // everybody, if there is no conflict
	policy := r.e.manifest.ConflictPolicy
	if set.Any() {
		switch policy {
		case conflict.RejectAll:
		case "", conflict.FirstWins:
			accepted = set.FirstWins()
		default:
			var err error
			if accepted, err = r.resolve(m, set, batches); err != nil {
				return nil, err
			}
		}
	}
	for i, c := range live {
		if !accepted[i] {
			m.dropped[c] = ""
			continue
		}
		if err := r.ov.Apply(c.b.muts); err != nil {
			// It was fine alone, so what the others did is in its way.
			c.fail = &failure{status: store.StatusDropped, code: "action_conflict", msg: conflictMsg, detail: err.Error()}
			m.failed = c
			return m, nil
		}
		m.accepted = append(m.accepted, c)
	}
	if len(m.dropped) > 0 {
		keys := map[string][]string{}
		for _, cf := range set.Conflicts() {
			for _, id := range cf.BatchIDs {
				keys[id] = append(keys[id], cf.Kind+" "+cf.ConflictKey)
			}
		}
		for c := range m.dropped {
			m.dropped[c] = strings.Join(keys[c.id], ", ")
		}
	}
	if m.resolver != nil {
		if err := r.stage(m.resolver); err != nil {
			return nil, r.e.halt("ResolveConflicts returned an invalid mutation", err)
		}
	}
	return m, nil
}

const conflictMsg = "the action was dropped because of what others did at the same time"

// resolve asks the cartridge. Its answer is about whole batches; what it wants
// to change in the outcome it adds as a batch of its own.
func (r *run) resolve(m *merger, set *conflict.Set, batches []abi.CandidateBatch) ([]bool, error) {
	w := &execWorld{world: *r.world()}
	out, err := guard(func() (abi.ConflictOutput, error) {
		return r.e.cart.Runtime.ResolveConflicts(abi.ConflictInput{Step: r.step, Time: r.time, StepKind: r.kind,
			Seed: r.seed("resolve", ""), Batches: batches, Conflicts: set.Conflicts(), World: w})
	})
	if err != nil {
		return nil, r.e.halt("ResolveConflicts failed", err)
	}
	accepted, err := set.Check(&out)
	if err != nil {
		return nil, r.e.halt("ResolveConflicts returned an invalid answer", err)
	}
	if m.evs, err = r.stampEvents(out.Events, w, nil); err != nil {
		return nil, r.e.halt("ResolveConflicts emitted an invalid event", err)
	}
	if len(out.Mutations) > 0 || len(m.evs) > 0 {
		m.resolver = &batch{id: resolverBatch, muts: out.Mutations}
	}
	return accepted, nil
}

// report writes what became of every action to the step's logs, in order of
// priority, and then what the resolver added.
func (r *run) report(cands []*candidate, m *merger) {
	for _, c := range cands {
		f := c.fail
		if detail, dropped := m.dropped[c]; dropped {
			f = &failure{status: store.StatusDropped, code: "action_conflict", msg: conflictMsg, detail: detail}
		}
		if f == nil {
			r.record(c.b, c.evs)
			r.settle(c.in, store.StatusCommitted, "", "")
			continue
		}
		if !f.silent {
			r.diagnose(c.in, f.code, f.detail)
		}
		r.settle(c.in, f.status, f.code, f.msg)
	}
	if m.resolver != nil {
		r.record(*m.resolver, m.evs)
	}
}
