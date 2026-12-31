package story

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/archive"
	"github.com/Zbot21/AGE/pkg/store"
)

// How much a beat sheet shows of what may be endless.
const (
	movesShown   = 50 // of one step
	causesShown  = 12 // of one beat
	effectsShown = 5  // likewise
	payloadShown = 300
)

// Markdown writes a beat sheet: who played, and every step with a beat that is
// salient enough, with what everybody did in it and what each beat came from and
// led to.
func Markdown(w io.Writer, r *archive.Reader, opts Options) (Report, error) {
	s := &sheet{out: bufio.NewWriterSize(w, 1<<16), r: r, opts: &opts}
	rep, err := export(r, &opts, s)
	return rep, errorOf(err, s.out.Flush())
}

type sheet struct {
	out  *bufio.Writer
	r    *archive.Reader
	opts *Options

	section string // the group of steps under the last heading
	moves   []string
	hidden  int // moves left out
	shown   uint64
	told    bool // the heading and moves of this step are written
}

func (s *sheet) printf(format string, a ...any) { fmt.Fprintf(s.out, format, a...) } // the writer keeps its error

func (s *sheet) begin(m *archive.RunMeta, o archive.RunOutcome) error {
	last := m.Versions[len(m.Versions)-1]
	title := last.Name
	if title == "" {
		title = "run"
	}
	s.printf("# %s, run %s\n\n", text(title), text(m.RunID))
	if m.ParentRunID != "" {
		s.printf("- Fork of %s", text(m.ParentRunID))
		if m.ForkStep != nil {
			s.printf(" after step %d", *m.ForkStep)
		}
		if m.ForkNote != "" {
			s.printf(": %s", text(m.ForkNote))
		}
		s.printf("\n")
	}
	s.printf("- World seed: %d\n", m.WorldSeed)
	for _, v := range m.Versions {
		s.printf("- Cartridge from step %d: %s, `%s`, engine %s, starlark %s\n", v.FromStep, text(strings.TrimSpace(v.Name+" "+v.Version)), v.CartridgeHash, text(v.EngineVersion), text(v.StarlarkVersion))
	}
	s.printf("- Length: %d steps, time %d\n", m.Last.Step-m.First.Step+1, m.Last.Time)
	if s.opts.FromStep > m.Last.Step {
		s.printf("- Shown: no steps, as step %d is after the last one, %d\n", s.opts.FromStep, m.Last.Step)
	} else {
		s.printf("- Shown: steps %d to %d, beats of salience %d and up\n", s.opts.FromStep, s.opts.through(m.Last.Step), s.opts.MinSalience)
	}
	s.printf("- Outcome: %s\n\n", ending(o))
	s.roster(m.Actors)
	return nil
}

// ending says in words how a run ended.
func ending(o archive.RunOutcome) string {
	switch {
	case o.Source == "game_end":
		out := text(o.Outcome)
		if o.Reason != "" {
			out += ": " + text(o.Reason)
		}
		return out
	case o.Status == abi.GateEnded:
		return "ended: " + text(o.Reason)
	case o.Status == "":
		return "unknown, as this program has another engine or Starlark version than the run"
	}
	return "not over yet"
}

func (s *sheet) roster(actors []archive.Actor) {
	costs := slices.ContainsFunc(actors, func(a archive.Actor) bool { return a.Telemetry != nil })
	s.printf("## Actors\n\n| Actor | Role | Model |")
	if costs {
		s.printf(" Calls | Tokens in | Tokens out | Latency | Cost |")
	}
	s.printf("\n| --- | --- | --- |")
	if costs {
		s.printf(" ---: | ---: | ---: | ---: | ---: |")
	}
	s.printf("\n")
	for _, a := range actors {
		role := text(a.InitialRole)
		if a.FromStep > 0 {
			role += fmt.Sprintf(" from step %d", a.FromStep)
		}
		before := a.InitialRole
		for _, c := range a.Changes {
			if c.Role != before {
				role += fmt.Sprintf(", %s from step %d", text(c.Role), c.Step)
			}
			if !c.Active {
				role += fmt.Sprintf(", retired at step %d", c.Step)
			}
			before = c.Role
		}
		var models []string
		for _, m := range a.Models {
			name := "none named"
			if m.ModelID != "" {
				name = text(m.ModelID)
			}
			models = append(models, fmt.Sprintf("%s (steps %d to %d)", name, m.FromStep, m.ToStep))
		}
		s.printf("| %s | %s | %s |", text(a.ActorID), role, orDash(strings.Join(models, ", ")))
		if t := a.Telemetry; t != nil {
			cost := "—"
			if t.CostMicroUSD != nil {
				cost = fmt.Sprintf("$%d.%06d", *t.CostMicroUSD/1e6, *t.CostMicroUSD%1e6)
			}
			s.printf(" %d (%d retries) | %d (%d cached, %d written) | %d | %d ms | %s |", t.Calls, t.Retries, t.PromptTokens, t.CachedTokens, t.CacheWriteTokens, t.CompletionTokens, t.LatencyMS, cost)
		} else if costs {
			s.printf(" — | — | — | — | — |")
		}
		s.printf("\n")
	}
	s.printf("\n")
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func (s *sheet) step(n uint64) error {
	s.moves, s.hidden, s.shown, s.told = s.moves[:0], 0, n, false
	return nil
}

func (s *sheet) action(a *archive.ActionRecord, rec actionRecord) error {
	if len(s.moves) == movesShown {
		s.hidden++
		return nil
	}
	s.moves = append(s.moves, s.move(a, rec))
	return nil
}

// move describes one action as an item of a list.
func (s *sheet) move(a *archive.ActionRecord, rec actionRecord) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- **%s**", text(a.ActorID))
	if a.ModelID != "" {
		fmt.Fprintf(&b, " (%s)", text(a.ModelID))
	}
	fmt.Fprintf(&b, " %s, %s", code(call(a.Verb, a.Args)), fate(a))
	if rec.ViewVerification != "" {
		fmt.Fprintf(&b, ", view %s", code(string(rec.ViewVerification)))
	}
	b.WriteString("\n")
	if n := len(rec.Reads); n > 0 {
		fmt.Fprintf(&b, "  - had looked up")
		for _, read := range rec.Reads[max(0, n-3):] {
			fmt.Fprintf(&b, " %s", code(read.URI))
			if read.Query != "" && read.Query != "{}" {
				fmt.Fprintf(&b, " %s", code(cut(read.Query)))
			}
		}
		if n > 3 {
			fmt.Fprintf(&b, " and %d more before", n-3)
		}
		b.WriteString("\n")
	}
	if rec.Rationale != nil {
		fmt.Fprintf(&b, "  > %s\n", quote(*rec.Rationale, "  > "))
	}
	return b.String()
}

func call(verb string, args map[string]abi.Value) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(args)) {
		if b, err := args[k].MarshalJSON(); err == nil {
			parts = append(parts, k+" = "+string(b))
		}
	}
	return verb + "(" + strings.Join(parts, ", ") + ")"
}

// fate tells how an action ended.
func fate(a *archive.ActionRecord) string {
	out := a.Status
	if a.Status != store.StatusPending && a.Status != store.StatusCommitted {
		var res struct{ Code string }
		if json.Unmarshal(a.Result, &res) == nil && res.Code != "" {
			out += " (" + text(res.Code) + ")"
		}
	}
	if a.Status != store.StatusPending && a.ResolvedStep != a.Step {
		out += fmt.Sprintf(" at step %d", a.ResolvedStep)
	}
	return out
}

// tell writes the heading and the moves of the step, once it has something to show.
func (s *sheet) tell(time uint64, kind string) {
	if s.told {
		return
	}
	s.told = true
	if section := fmt.Sprintf("Time %d, %s", time, text(kind)); section != s.section {
		s.section = section
		s.printf("## %s\n\n", section)
	}
	s.printf("### Step %d\n\n", s.shown)
	for _, m := range s.moves {
		s.printf("%s", m)
	}
	if s.hidden > 0 {
		s.printf("- and %d more\n", s.hidden)
	}
	if len(s.moves) > 0 {
		s.printf("\n")
	}
}

func (s *sheet) beat(ev *archive.EventRecord, rec beatRecord) error {
	s.tell(ev.Time, ev.StepKind)
	e := &ev.Event
	s.printf("**%s** %s, salience %d, visible to %s\n\n", text(e.Type), code(e.EventID), e.Salience, code(strings.Join(e.Visibility, ", ")))
	s.printf("- %s\n", code(cut("{"+inner(e.Payload)+"}")))
	if len(rec.TriggeredBy) > 0 {
		s.printf("- triggered by %s\n", refs(rec.TriggeredBy))
	}
	if len(e.CausedBy) > 0 && s.opts.CausalDepth > 0 {
		g, err := s.r.CausalSubgraph(e.EventID, s.opts.CausalDepth, 0)
		if err != nil {
			return err
		}
		s.causes(&g)
	}
	effects, more, err := s.r.Effects(e.EventID, effectsShown)
	if err != nil {
		return err
	}
	if len(effects) > 0 {
		s.printf("- led to\n")
		for i := range effects {
			s.printf("  - %s\n", brief(&effects[i], false))
		}
		if more {
			s.printf("  - and more\n")
		}
	}
	s.printf("\n")
	return nil
}

// causes writes the nearest causes of an event, each below the one that it led to.
// One that led to several is written once, by the shortest way.
func (s *sheet) causes(g *archive.CausalGraph) {
	depth := map[string]int{}
	for i := range g.Nodes {
		depth[g.Nodes[i].Event.EventID] = g.Nodes[i].Depth
	}
	ledTo := map[string]string{}
	for _, e := range g.Edges {
		if _, ok := ledTo[e.Cause]; !ok && depth[e.Effect] == depth[e.Cause]+1 {
			ledTo[e.Cause] = e.Effect
		}
	}
	causes := g.Nodes[:len(g.Nodes)-1] // the last one, at depth 0, is the event
	below := map[string][]*archive.CausalNode{}
	for i := range min(len(causes), causesShown) {
		n := &causes[len(causes)-1-i] // the nearest first, so what it led to is there
		effect := ledTo[n.Event.EventID]
		below[effect] = append(below[effect], n)
	}
	s.printf("- caused by\n")
	var write func(effect, indent string)
	write = func(effect, indent string) {
		for _, n := range below[effect] {
			s.printf("%s- %s\n", indent, brief(&n.EventRecord, n.Missing))
			write(n.Event.EventID, indent+"  ")
		}
	}
	write(g.Root, "  ")
	if more := len(causes) - causesShown; more > 0 || g.Truncated {
		s.printf("  - and %d more\n", max(more, 1))
	}
}

func brief(ev *archive.EventRecord, missing bool) string {
	if missing {
		return code(ev.Event.EventID) + ", which is not in the chronicle"
	}
	return fmt.Sprintf("%s %s at step %d, time %d: %s", text(ev.Event.Type), code(ev.Event.EventID), ev.Step, ev.Time, code(cut("{"+inner(ev.Event.Payload)+"}")))
}

func refs(rs []archive.ActionRef) string {
	var out []string
	for i, r := range rs {
		if i == causesShown {
			out = append(out, fmt.Sprintf("%d more", len(rs)-i))
			break
		}
		out = append(out, text(r.ActorID)+" with "+code(r.RequestID))
	}
	return strings.Join(out, ", ")
}

func (s *sheet) message(m messageRecord) error {
	if !s.told {
		ev, err := s.r.Event(m.EventID)
		if err != nil {
			return err
		}
		s.tell(m.Time, ev.StepKind)
	}
	how := "says"
	if m.Event == delivered {
		how = "said, and it arrives now"
	}
	who := text(m.ClaimedSender)
	if m.Forged {
		who = text(*m.TrueSender) + " as " + who
	}
	s.printf("%s in %s, message %d, %s:\n\n> %s\n\n", who, code(m.ChannelID), m.Seq, how, quote(m.Body, "> "))
	return nil
}

func (s *sheet) end(rep *Report) error {
	s.printf("---\n\n%s\n", rep)
	return nil
}

func (rep *Report) String() string {
	out := fmt.Sprintf("%d actions, %d beats", rep.Actions, rep.Beats)
	if rep.Messages > 0 {
		out += fmt.Sprintf(", %d channel messages", rep.Messages)
	}
	if rep.Views != nil {
		var parts []string
		for _, st := range []archive.ViewStatus{archive.ViewReconstructed, archive.ViewRecorded, archive.ViewNotReproduced, archive.ViewUnverifiable, archive.ViewMismatch} {
			if n := rep.Views[st]; n > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", n, st))
			}
		}
		out += "; views: " + orDash(strings.Join(parts, ", "))
	}
	return out
}

// ---- text that actors and cartridges chose ----

// text makes a string safe to put into a line or a table cell as it is.
func text(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteByte(' ')
		case unicode.IsControl(r) || r >= '\u202a' && r <= '\u202e' || r >= '\u2066' && r <= '\u2069': // the latter turn the direction of text
			b.WriteString(strings.Trim(strconv.QuoteRuneToASCII(r), "'"))
		case r == '&':
			b.WriteString("&amp;")
		case r == '<':
			b.WriteString("&lt;")
		case strings.ContainsRune("\\`*_{}[]>#|~!", r):
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// quote is text of several lines. prefix comes before all but the first.
func quote(s, prefix string) string {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(s), "\r\n", "\n"), "\n")
	for i, l := range lines {
		l = text(strings.TrimSpace(l))
		if l != "" && strings.ContainsRune("+-=:0123456789", rune(l[0])) { // no lists, rules or headings
			l = fmt.Sprintf("&#%d;%s", l[0], l[1:])
		}
		lines[i] = l
	}
	return strings.Join(lines, "\n"+prefix)
}

// code shows a string as it is, whatever is in it.
func code(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	longest, run := 0, 0
	for _, r := range s {
		if run++; r != '`' {
			run = 0
		}
		longest = max(longest, run)
	}
	fence := strings.Repeat("`", longest+1)
	if longest > 0 || strings.TrimSpace(s) != s || s == "" {
		s = " " + s + " "
	}
	return fence + s + fence
}

// cellCode is code for a table, where a | would end the cell even in code.
func cellCode(s string) string { return strings.ReplaceAll(code(s), "|", "\\|") }

func cut(s string) string {
	if len(s) <= payloadShown {
		return s
	}
	return strings.ToValidUTF8(s[:payloadShown], "") + "…"
}

// inner is a map as JSON without its braces.
func inner(m map[string]abi.Value) string {
	b, err := abi.Map(m).MarshalJSON()
	if err != nil {
		return "…" // nested too deeply to be read anyway
	}
	return strings.TrimSuffix(strings.TrimPrefix(string(b), "{"), "}")
}
