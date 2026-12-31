package story

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/archive"
)

// DiffOptions tunes a comparison.
type DiffOptions struct {
	MinSalience int64 // steps with a beat this salient in either run are shown
}

// afterFork is how many steps right after the fork are shown whatever happened.
const afterFork = 5

const diffVersion = "AGE_STORY_DIFF_V1_JSONL"

// ErrUnrelated is returned for runs that have no step in common.
var ErrUnrelated = errors.New("story: these runs have no common history")

// Records of AGE_STORY_DIFF_V1_JSONL: one "diff_meta", then "diff_step" lines.
type (
	diffMeta struct {
		RecordType    string      `json:"record_type"` // "diff_meta"
		SchemaVersion string      `json:"schema_version"`
		Base          diffRun     `json:"base"`
		Fork          diffRun     `json:"fork"`
		ForkStep      uint64      `json:"fork_step"` // the last step in common
		ForkNote      *string     `json:"fork_note"`
		Lineage       string      `json:"lineage"` // "parent_run_id" or "state_hash": how that is known
		Causes        []forkCause `json:"fork_causes"`
		SameOutcome   bool        `json:"same_outcome"`
	}
	diffRun struct {
		RunID     string        `json:"run_id"`
		LastStep  uint64        `json:"last_step"`
		TotalTime uint64        `json:"total_time"`
		Outcome   outcomeRecord `json:"outcome"`
	}
	// forkCause is a recorded difference in what drove the two runs after the fork.
	forkCause struct {
		Kind    string    `json:"kind"`               // "model_swap" or "rule_swap"
		ActorID string    `json:"actor_id,omitempty"` // of a model_swap
		Base    []string  `json:"base"`               // model IDs, or cartridge hashes, one after another
		Fork    []string  `json:"fork"`
		Names   [2]string `json:"-"`
	}
	// diffStep is a step of either run and the one of the other at the same time and
	// of the same kind. One is null if the other run has no such step.
	diffStep struct {
		RecordType string    `json:"record_type"` // "diff_step"
		Time       uint64    `json:"time"`
		StepKind   string    `json:"step_kind"`
		Index      int       `json:"index_within_group"` // among the steps after the fork of that time and kind, from 0
		Base       *diffSide `json:"base"`
		Fork       *diffSide `json:"fork"`
	}
	diffSide struct {
		Step    uint64         `json:"step"`
		Actions []actionRecord `json:"actions"`
		Beats   []beatRecord   `json:"beats"`

		moves []archive.ActionRecord
	}
)

// diffSink receives a comparison in order.
type diffSink interface {
	begin(*diffMeta) error
	step(*diffStep) error
}

// DiffJSONL compares a run with a fork of it, as one JSON record per line.
func DiffJSONL(w io.Writer, base, fork *archive.Reader, opts DiffOptions) error {
	out := lines(w)
	err := diff(base, fork, &opts, diffLines{out})
	return errorOf(err, out.w.Flush())
}

type diffLines struct{ out lineWriter }

func (d diffLines) begin(m *diffMeta) error { return d.out.Encode(m) }
func (d diffLines) step(s *diffStep) error  { return d.out.Encode(s) }

// DiffMarkdown compares a run with a fork of it, side by side.
func DiffMarkdown(w io.Writer, base, fork *archive.Reader, opts DiffOptions) error {
	out := bufio.NewWriterSize(w, 1<<16)
	d := &diffSheet{out: out, opts: &opts}
	err := diff(base, fork, &opts, d)
	if err == nil && !d.any {
		fmt.Fprint(out, "Neither run has a step after the fork.\n")
	}
	return errorOf(err, out.Flush())
}

func diff(base, fork *archive.Reader, opts *DiffOptions, out diffSink) error {
	m, err := compare(base, fork)
	if err != nil {
		return err
	}
	if err := out.begin(m); err != nil {
		return err
	}
	a, b := &timeline{r: base, next: m.ForkStep + 1}, &timeline{r: fork, next: m.ForkStep + 1}
	shown := 0
	for {
		at, more, err := earliest(a, b)
		if err != nil || !more {
			return err
		}
		left, err := a.group(at)
		if err != nil {
			return err
		}
		right, err := b.group(at)
		if err != nil {
			return err
		}
		for _, p := range pairs(left, right) {
			salient := p.salience() >= opts.MinSalience
			if shown >= afterFork && !salient {
				continue
			}
			shown++
			s := diffStep{RecordType: "diff_step", Time: at}
			if p.a != nil {
				s.StepKind, s.Index = p.a.kind, p.a.index
				if s.Base, err = side(base, p.a.step, opts); err != nil {
					return err
				}
			}
			if p.b != nil {
				s.StepKind, s.Index = p.b.kind, p.b.index
				if s.Fork, err = side(fork, p.b.step, opts); err != nil {
					return err
				}
			}
			if err := out.step(&s); err != nil {
				return err
			}
		}
	}
}

// ---- lineage and causes ----

func compare(base, fork *archive.Reader) (*diffMeta, error) {
	a, err := base.Meta()
	if err != nil {
		return nil, err
	}
	b, err := fork.Meta()
	if err != nil {
		return nil, err
	}
	m := &diffMeta{RecordType: "diff_meta", SchemaVersion: diffVersion, Causes: []forkCause{}}
	if a.RunID != "" && b.ParentRunID == a.RunID && b.ForkStep != nil {
		m.Lineage, m.ForkStep, m.ForkNote = "parent_run_id", *b.ForkStep, optional(b.ForkNote)
		x, err := base.Steps(m.ForkStep, m.ForkStep)
		if err != nil {
			return nil, err
		}
		y, err := fork.Steps(m.ForkStep, m.ForkStep)
		if err != nil {
			return nil, err
		}
		if len(x) != 1 || len(y) != 1 || x[0] != y[0] {
			return nil, fmt.Errorf("story: the second run says it is a fork of the first after step %d, but they differ there", m.ForkStep)
		}
	} else if m.ForkStep, err = lastCommon(base, fork); err != nil {
		return nil, err
	} else {
		m.Lineage = "state_hash"
	}
	for _, x := range []struct {
		r    *archive.Reader
		meta *archive.RunMeta
		out  *diffRun
	}{{base, &a, &m.Base}, {fork, &b, &m.Fork}} {
		o, err := x.r.Outcome()
		if err != nil {
			return nil, err
		}
		*x.out = diffRun{x.meta.RunID, x.meta.Last.Step, x.meta.Last.Time, newOutcome(o)}
	}
	m.SameOutcome = m.Base.Outcome == m.Fork.Outcome

	if x, y := rulesAfter(&a, m.ForkStep), rulesAfter(&b, m.ForkStep); !slices.Equal(x.hashes, y.hashes) {
		m.Causes = append(m.Causes, forkCause{Kind: "rule_swap", Base: x.hashes, Fork: y.hashes, Names: [2]string{x.names, y.names}})
	}
	for _, x := range a.Actors {
		i := slices.IndexFunc(b.Actors, func(y archive.Actor) bool { return y.ActorID == x.ActorID })
		if i < 0 {
			continue
		}
		before, after := modelsAfter(&x, m.ForkStep), modelsAfter(&b.Actors[i], m.ForkStep)
		if len(before) > 0 && len(after) > 0 && !slices.Equal(before, after) {
			m.Causes = append(m.Causes, forkCause{Kind: "model_swap", ActorID: x.ActorID, Base: before, Fork: after})
		}
	}
	return m, nil
}

// lastCommon returns the last step before the first at which two runs differ.
func lastCommon(a, b *archive.Reader) (uint64, error) {
	const page = 1000
	for from := uint64(0); ; from += page {
		x, err := a.Steps(from, from+page-1)
		if err != nil {
			return 0, err
		}
		y, err := b.Steps(from, from+page-1)
		if err != nil {
			return 0, err
		}
		n := 0
		for n < min(len(x), len(y)) && x[n] == y[n] {
			n++
		}
		if n < page {
			if from+uint64(n) == 0 {
				return 0, ErrUnrelated
			}
			return from + uint64(n) - 1, nil
		}
	}
}

type rules struct {
	hashes []string
	names  string
}

// rulesAfter lists the cartridges that were in effect for the steps after one.
func rulesAfter(m *archive.RunMeta, step uint64) (out rules) {
	var names []string
	for i, v := range m.Versions {
		if i+1 < len(m.Versions) && m.Versions[i+1].FromStep <= step {
			continue // replaced before anything happened
		}
		if n := len(out.hashes); n > 0 && out.hashes[n-1] == v.CartridgeHash { // only the engine is another
			continue
		}
		out.hashes = append(out.hashes, v.CartridgeHash)
		names = append(names, strings.TrimSpace(v.Name+" "+v.Version))
	}
	out.names = strings.Join(names, ", then ")
	return out
}

func modelsAfter(a *archive.Actor, step uint64) (out []string) {
	for _, m := range a.Models {
		if m.ToStep > step {
			out = append(out, m.ModelID)
		}
	}
	return out
}

// ---- alignment ----

type tick struct {
	step     uint64
	kind     string
	index    int
	salience int64
}

// timeline reads the steps of a run in order of time.
type timeline struct {
	r    *archive.Reader
	next uint64
	page []archive.TimelineBucket
	done bool
}

func (t *timeline) peek() (*archive.TimelineBucket, error) {
	if len(t.page) == 0 && !t.done {
		const n = 1000 // and as many buckets, so each is one step
		page, err := t.r.TimelineBuckets(t.next, t.next+n-1, n)
		if err != nil {
			return nil, err
		}
		t.page, t.next, t.done = page, t.next+uint64(len(page)), len(page) < n
	}
	if len(t.page) == 0 {
		return nil, nil
	}
	return &t.page[0], nil
}

func earliest(a, b *timeline) (time uint64, more bool, err error) {
	time = math.MaxUint64
	for _, t := range []*timeline{a, b} {
		s, err := t.peek()
		if err != nil {
			return 0, false, err
		}
		if s != nil {
			time, more = min(time, s.FromTime), true
		}
	}
	return time, more, nil
}

// group takes the steps of one time.
func (t *timeline) group(time uint64) (out []tick, err error) {
	seen := map[string]int{}
	for {
		s, err := t.peek()
		if err != nil || s == nil || s.FromTime != time {
			return out, err
		}
		out = append(out, tick{s.FromStep, s.StepKind, seen[s.StepKind], s.MaxSalience})
		seen[s.StepKind]++
		t.page = t.page[1:]
	}
}

type pair struct{ a, b *tick }

func (p pair) salience() int64 {
	most := int64(-1)
	for _, t := range []*tick{p.a, p.b} {
		if t != nil {
			most = max(most, t.salience)
		}
	}
	return most
}

// pairs matches steps of one time by kind and index. Both runs keep their order,
// and pairs that crossed come where the first run has them.
func pairs(a, b []tick) (out []pair) {
	type key struct {
		kind  string
		index int
	}
	of := map[key]*tick{}
	for i := range b {
		of[key{b[i].kind, b[i].index}] = &b[i]
	}
	inA := map[key]bool{}
	for _, t := range a {
		inA[key{t.kind, t.index}] = true
	}
	j := 0
	alone := func(until *tick) { // the steps of b before until that a does not have
		for ; j < len(b) && &b[j] != until; j++ {
			if !inA[key{b[j].kind, b[j].index}] {
				out = append(out, pair{nil, &b[j]})
			}
		}
	}
	for i := range a {
		partner := of[key{a[i].kind, a[i].index}]
		if partner != nil && partner.step >= b[min(j, len(b)-1)].step {
			alone(partner)
		}
		out = append(out, pair{&a[i], partner})
	}
	alone(nil)
	return out
}

// side reads what one run has to show for a step.
func side(r *archive.Reader, step uint64, opts *DiffOptions) (*diffSide, error) {
	out := &diffSide{Step: step, Actions: []actionRecord{}, Beats: []beatRecord{}}
	show := &Options{Rationales: true}
	err := r.IterActions(step, step, func(a archive.ActionRecord) error {
		rec, err := newAction(r, &a, show)
		out.Actions, out.moves = append(out.Actions, rec), append(out.moves, a)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, r.IterEvents(archive.EventFilter{FromStep: step, ToStep: step, MinSalience: opts.MinSalience}, func(ev archive.EventRecord) error {
		rec, err := newBeat(r, &ev)
		out.Beats = append(out.Beats, rec)
		return err
	})
}

// ---- Markdown ----

type diffSheet struct {
	out  *bufio.Writer
	opts *DiffOptions
	any  bool
}

func (d *diffSheet) begin(m *diffMeta) error {
	p := func(format string, a ...any) { fmt.Fprintf(d.out, format, a...) }
	p("# Run %s and its fork %s\n\n", text(m.Base.RunID), text(m.Fork.RunID))
	p("- Last step in common: %d", m.ForkStep)
	if m.Lineage == "state_hash" {
		p(", found by comparing state hashes")
	}
	p("\n")
	if m.ForkNote != nil {
		p("- Note: %s\n", text(*m.ForkNote))
	}
	p("\n| | Base | Fork |\n| --- | --- | --- |\n")
	p("| Outcome | %s | %s |\n", outcomeText(m.Base.Outcome), outcomeText(m.Fork.Outcome))
	p("| Length | %d steps, time %d | %d steps, time %d |\n\n", m.Base.LastStep+1, m.Base.TotalTime, m.Fork.LastStep+1, m.Fork.TotalTime)
	if m.SameOutcome {
		p("Both runs come to the same end.\n\n")
	}
	p("## What was changed\n\n")
	list := func(ids []string) string {
		var out []string
		for _, id := range ids {
			if id == "" {
				id = "none named"
			}
			out = append(out, text(id))
		}
		return strings.Join(out, ", then ")
	}
	for _, c := range m.Causes {
		if c.Kind == "rule_swap" {
			p("- Rules: %s (%s) became %s (%s)\n", text(c.Names[0]), list(c.Base), text(c.Names[1]), list(c.Fork))
		} else {
			p("- Model of %s: %s became %s\n", text(c.ActorID), list(c.Base), list(c.Fork))
		}
	}
	if len(m.Causes) == 0 {
		p("Nothing that the save files record: rules and models are the same, so the actors chose differently.\n")
	}
	p("\n## Step by step\n\nThe first %d steps after the fork, and those with a beat of salience %d or more.\n\n", afterFork, d.opts.MinSalience)
	return nil
}

func outcomeText(o outcomeRecord) string {
	return ending(archive.RunOutcome{Source: o.Source, Status: abi.GateStatus(o.Status), Outcome: o.Outcome, Reason: o.Reason})
}

func (d *diffSheet) step(s *diffStep) error {
	d.any = true
	at := func(x *diffSide) string {
		if x == nil {
			return "no such step"
		}
		return fmt.Sprintf("step %d", x.Step)
	}
	fmt.Fprintf(d.out, "### Time %d, %s %d\n\n| | Base, %s | Fork, %s |\n| --- | --- | --- |\n", s.Time, text(s.StepKind), s.Index+1, at(s.Base), at(s.Fork))
	// What an actor did in one run is next to what it did in the other.
	var actors []string
	moves := func(x *diffSide, actor string) string {
		if x == nil {
			return ""
		}
		var out []string
		for i := range x.moves {
			if a := &x.moves[i]; a.ActorID == actor {
				cell := cellCode(call(a.Verb, a.Args)) + ", " + fate(a)
				if a.ModelID != "" {
					cell += ", by " + text(a.ModelID)
				}
				if a.Rationale != "" {
					cell += "<br>“" + text(cut(strings.TrimSpace(a.Rationale))) + "”"
				}
				out = append(out, cell)
			}
		}
		return strings.Join(out, "<br>")
	}
	for _, x := range []*diffSide{s.Base, s.Fork} {
		if x == nil {
			continue
		}
		for i := range x.moves {
			if id := x.moves[i].ActorID; !slices.Contains(actors, id) {
				actors = append(actors, id)
			}
		}
	}
	for i, id := range actors {
		if i == movesShown {
			fmt.Fprintf(d.out, "| … | %d more actors | |\n", len(actors)-i)
			break
		}
		fmt.Fprintf(d.out, "| %s | %s | %s |\n", text(id), orDash(moves(s.Base, id)), orDash(moves(s.Fork, id)))
	}
	beats := func(x *diffSide) string {
		if x == nil {
			return "—"
		}
		var out []string
		for i := range x.Beats {
			b := &x.Beats[i]
			out = append(out, fmt.Sprintf("**%s** (%d) %s", text(b.Type), b.Salience, cellCode(cut("{"+inner(b.Payload)+"}"))))
		}
		return orDash(strings.Join(out, "<br>"))
	}
	fmt.Fprintf(d.out, "| Beats | %s | %s |\n\n", beats(s.Base), beats(s.Fork))
	return nil
}
