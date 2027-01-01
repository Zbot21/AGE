package archive

import "math"

// Tick is a step as a comparison of two runs names it: the Index-th, from 0, of its
// kind at its time.
type Tick struct {
	Step, Time  uint64
	StepKind    string
	Index       int
	Events      uint64
	MaxSalience int64
}

// TickPair is a step of each of two runs. One is nil where a run has no such step.
type TickPair struct{ A, B *Tick }

// Align pairs the steps of two runs, both read from step from on, by time, kind and
// index, and calls fn for the pairs in order of time until it fails. Within one time
// both runs keep their order, and pairs that crossed come where the first run has them.
func Align(a, b *Reader, from uint64, fn func(TickPair) error) error {
	x, y := &timeline{r: a, next: from}, &timeline{r: b, next: from}
	for {
		time, more := uint64(math.MaxUint64), false
		for _, t := range []*timeline{x, y} {
			s, err := t.peek()
			if err != nil {
				return err
			}
			if s != nil {
				time, more = min(time, s.FromTime), true
			}
		}
		if !more {
			return nil
		}
		left, err := x.group(time)
		if err != nil {
			return err
		}
		right, err := y.group(time)
		if err != nil {
			return err
		}
		for _, p := range pairs(left, right) {
			if err := fn(p); err != nil {
				return err
			}
		}
	}
}

// timeline reads the steps of a run in order of time.
type timeline struct {
	r    *Reader
	next uint64
	page []TimelineBucket
	done bool
}

func (t *timeline) peek() (*TimelineBucket, error) {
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

// group takes the steps of one time.
func (t *timeline) group(time uint64) (out []Tick, err error) {
	seen := map[string]int{}
	for {
		s, err := t.peek()
		if err != nil || s == nil || s.FromTime != time {
			return out, err
		}
		out = append(out, Tick{s.FromStep, time, s.StepKind, seen[s.StepKind], s.Events, s.MaxSalience})
		seen[s.StepKind]++
		t.page = t.page[1:]
	}
}

// pairs matches steps of one time by kind and index.
func pairs(a, b []Tick) (out []TickPair) {
	type key struct {
		kind  string
		index int
	}
	of := map[key]*Tick{}
	for i := range b {
		of[key{b[i].StepKind, b[i].Index}] = &b[i]
	}
	inA := map[key]bool{}
	for _, t := range a {
		inA[key{t.StepKind, t.Index}] = true
	}
	j := 0
	alone := func(until *Tick) { // the steps of b before until that a does not have
		for ; j < len(b) && &b[j] != until; j++ {
			if !inA[key{b[j].StepKind, b[j].Index}] {
				out = append(out, TickPair{nil, &b[j]})
			}
		}
	}
	for i := range a {
		partner := of[key{a[i].StepKind, a[i].Index}]
		if partner != nil && partner.Step >= b[min(j, len(b)-1)].Step {
			alone(partner)
		}
		out = append(out, TickPair{&a[i], partner})
	}
	alone(nil)
	return out
}
