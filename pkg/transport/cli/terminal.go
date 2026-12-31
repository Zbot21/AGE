package cli

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// modelCLI is the model_id logged for choices typed at the terminal.
const modelCLI = "human:cli"

// Terminal shows people their actors' views and reads their choices. Everything
// it shows about the world comes from Engine.View and Engine.Chronicle.
type Terminal struct {
	NeedRationale bool // insist on a reason for every action

	in      *bufio.Scanner
	out     io.Writer
	session string            // makes request IDs unique across resumes
	n       int               // requests made
	seen    map[string]uint64 // last chronicle seq shown, by actor and role: a new role renumbers it
	shown   map[string]uint64 // step of the view last shown, by actor
	stuck   bool              // the last turn ended because there was nothing to choose from
	later   bool              // the last turn ended with a player deciding later
}

// NewTerminal returns a terminal over a pair of streams.
func NewTerminal(in io.Reader, out io.Writer) *Terminal {
	var id [4]byte
	rand.Read(id[:])
	return &Terminal{in: bufio.NewScanner(in), out: out, session: hex.EncodeToString(id[:]), seen: map[string]uint64{}, shown: map[string]uint64{}}
}

func (t *Terminal) printf(format string, a ...any) { fmt.Fprintf(t.out, format, a...) }

// ask reads one trimmed line. The end of the input counts as leaving.
func (t *Terminal) ask(prompt string) (string, error) {
	t.printf("%s", prompt)
	if !t.in.Scan() {
		t.printf("\n")
		if err := t.in.Err(); err != nil {
			return "", err
		}
		return "", ErrQuit
	}
	return strings.TrimSpace(t.in.Text()), nil
}

// turn shows an actor its view and lets the person choose. A player acts once; a
// referee may act several times. An empty line ends the turn without a choice.
func (t *Terminal) turn(e *engine.Engine, s Seat) error {
	t.later = false
	for {
		view, err := e.View(s.ActorID)
		if err != nil {
			return err
		}
		t.shown[s.ActorID] = view.Step
		if view.Status == abi.GateEnded { // by what this actor just did: Finish shows it
			return nil
		}
		t.printf("\n=== %s (%s) | step %d, time %d ===\n", s.ActorID, s.Role, view.Step, view.Time)
		if err := t.news(e, s); err != nil {
			return err
		}
		t.printf("%s", Render(view))
		t.stuck = len(view.Affordances) == 0 && s.Role != roleDM
		if t.stuck {
			return nil
		}
		again, err := t.choose(e, s, view)
		if err != nil || !again {
			return err
		}
	}
}

// choose reads and submits one choice. again asks for another round.
func (t *Terminal) choose(e *engine.Engine, s Seat, view abi.StateSnapshot) (again bool, err error) {
	verbs, err := e.Verbs(s.Role)
	if err != nil {
		return false, err
	}
	type option struct {
		spec    abi.VerbSpec
		choices map[string][]string
	}
	var names []string
	var options []option
	for _, a := range view.Affordances {
		i := slices.IndexFunc(verbs, func(v abi.VerbSpec) bool { return v.Name == a.Verb })
		if i < 0 || slices.ContainsFunc(verbs[i].Params, func(p abi.ParamSpec) bool {
			return p.Required && p.Type == "dynamic_enum" && len(a.DynamicEnums[p.Name]) == 0
		}) {
			continue // nothing legal could be submitted
		}
		names, options = append(names, a.Verb), append(options, option{verbs[i], a.DynamicEnums})
		t.printf("  %d) %s  %s\n", len(names), a.Verb, verbs[i].Description)
	}
	if len(names) == 0 && s.Role != roleDM {
		t.printf("  there is nothing you can do now\n")
	}
	help := "number or name, empty to decide later, quit"
	if s.Role == roleDM {
		help = "number or name, force to act for absent actors, empty to go on, quit"
	}
	pick := ""
	for pick == "" {
		line, err := t.ask(s.ActorID + "> verb (" + help + "): ")
		switch {
		case err != nil:
			return false, err
		case line == "":
			t.later = s.Role != roleDM
			return false, nil
		case line == "quit":
			return false, ErrQuit
		case line == "force" && s.Role == roleDM:
			_, err := e.Control(abi.ControlInput{Kind: "force_advance_step", ActorID: s.ActorID})
			return false, err
		}
		if pick = choice(line, names); pick == "" {
			t.printf("  there is no choice %s\n", text(line))
		}
	}
	args := map[string]abi.Value{}
	picked := options[slices.Index(names, pick)]
	for _, p := range picked.spec.Params {
		v, given, err := t.param(s.ActorID, p, picked.choices[p.Name])
		if err != nil {
			return false, err
		}
		if given {
			args[p.Name] = v
		}
	}
	why, prompt := "", s.ActorID+"> why (optional, private): "
	if t.NeedRationale {
		prompt = s.ActorID + "> why (private): "
	}
	for asked := false; !asked || (why == "" && t.NeedRationale); asked = true {
		if why, err = t.ask(prompt); err != nil {
			return false, err
		}
	}

	t.n++
	req := abi.ActionRequest{RequestID: fmt.Sprintf("cli-%s-%d", t.session, t.n), BasisStep: view.Step, ActorID: s.ActorID, Role: s.Role,
		Verb: pick, Args: args, Rationale: why, ModelID: modelCLI}
	submit := e.Submit
	if s.Role == roleDM { // see the edit at once; players' choices run when the loop steps
		submit = e.SubmitAndRun
	}
	res, err := submit(req)
	if err != nil {
		return false, err
	}
	if r := res[0]; r.Status == store.StatusPending || r.Status == store.StatusCommitted {
		t.printf("  %s\n", r.Status)
	} else {
		t.printf("  %s: %s\n", r.Status, plain(r.Message))
		return true, nil
	}
	return s.Role == roleDM, nil
}

// choice reads an option by number or by name; "" if it is neither.
func choice(line string, options []string) string {
	if slices.Contains(options, line) {
		return line
	}
	if n, err := strconv.Atoi(line); err == nil && n >= 1 && n <= len(options) {
		return options[n-1]
	}
	return ""
}

// param asks for one argument until it is well-formed. given is false for an
// optional parameter left empty.
func (t *Terminal) param(actor string, p abi.ParamSpec, legal []string) (v abi.Value, given bool, err error) {
	prompt := fmt.Sprintf("%s> %s", actor, p.Name)
	if p.Description != "" {
		prompt += ", " + p.Description
	}
	switch p.Type {
	case "enum":
		legal = p.Enum
		fallthrough
	case "dynamic_enum":
		if len(legal) == 0 {
			prompt += " (no legal choice)"
		}
		for i, o := range legal {
			t.printf("    %d) %s\n", i+1, text(o))
		}
	case "int":
		if p.Min != nil {
			prompt += fmt.Sprintf(", at least %d", *p.Min)
		}
		if p.Max != nil {
			prompt += fmt.Sprintf(", at most %d", *p.Max)
		}
	case "bool":
		prompt += ", yes or no"
	}
	if !p.Required {
		prompt += ", optional"
	}
	for {
		line, err := t.ask(prompt + ": ")
		if err != nil {
			return v, false, err
		}
		if line == "" && !p.Required {
			return v, false, nil
		}
		if v, err := parseArg(p, line, legal); err == nil {
			return v, true, nil
		} else {
			t.printf("  %v\n", err)
		}
	}
}

func parseArg(p abi.ParamSpec, line string, legal []string) (abi.Value, error) {
	switch p.Type {
	case "enum", "dynamic_enum":
		if o := choice(line, legal); o != "" {
			return abi.Str(o), nil
		}
		return abi.Value{}, fmt.Errorf("choose a number or a name from the list")
	case "int":
		n, err := strconv.ParseInt(line, 10, 64)
		if err != nil || (p.Min != nil && n < *p.Min) || (p.Max != nil && n > *p.Max) {
			return abi.Value{}, fmt.Errorf("want a whole number in range")
		}
		return abi.Int(n), nil
	case "bool":
		switch strings.ToLower(line) {
		case "y", "yes", "true":
			return abi.Bool(true), nil
		case "n", "no", "false":
			return abi.Bool(false), nil
		}
		return abi.Value{}, fmt.Errorf("want yes or no")
	}
	if line == "" {
		return abi.Value{}, fmt.Errorf("a value is required")
	}
	return abi.Str(strings.ToValidUTF8(line, "�")), nil
}

const newsPage = 200

// news prints the chronicle events an actor has not been shown yet, numbered as
// the actor's own chronicle numbers them.
func (t *Terminal) news(e *engine.Engine, s Seat) error {
	key := s.ActorID + ":" + s.Role
	for {
		evs, err := e.Chronicle(s.ActorID, t.seen[key], newsPage)
		if err != nil {
			return err
		}
		for _, ev := range evs {
			t.printf("%s\n", RenderEvent(ev))
			t.seen[key] = ev.Seq
		}
		if len(evs) < newsPage {
			return nil
		}
	}
}

// Finish shows everybody at the terminal how the run stands now.
func (t *Terminal) Finish(e *engine.Engine, seats []Seat) error {
	for _, s := range current(e, seats) {
		if s.Driver != DriverCLI {
			continue
		}
		t.printf("\n=== %s (%s) | the end ===\n", s.ActorID, s.Role)
		if err := t.news(e, s); err != nil {
			return err
		}
	}
	return nil
}

// RenderEvent formats a chronicle event as "#seq [t<time>] type key=value ...".
func RenderEvent(ev store.ActorEvent) string {
	s := fmt.Sprintf("#%d [t%d] %s", ev.Seq, ev.Time, text(ev.Type))
	if p := fields(ev.Payload); p != "" {
		s += "  " + p
	}
	return s
}

// Render formats a snapshot as text, one entity or relation per line.
func Render(v abi.StateSnapshot) string {
	var b strings.Builder
	for _, e := range v.Entities {
		fmt.Fprintf(&b, "  %s %s  %s", text(e.Kind), text(e.ID), fields(e.Props))
		for _, tag := range e.Tags {
			fmt.Fprintf(&b, " #%s", text(tag))
		}
		b.WriteByte('\n')
	}
	for _, r := range v.Relations {
		fmt.Fprintf(&b, "  %s -%s-> %s  %s\n", text(r.FromID), text(r.RelType), text(r.ToID), fields(r.Meta))
	}
	for _, a := range v.Actors {
		fmt.Fprintf(&b, "  actor %s  role=%s active=%t\n", text(a.ActorID), text(a.Role), a.Active)
	}
	return b.String()
}

func fields(m map[string]abi.Value) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for i, k := range keys {
		keys[i] = text(k) + "=" + show(m[k])
	}
	return strings.Join(keys, " ")
}

func show(v abi.Value) string {
	switch v.Kind {
	case abi.ValBool:
		return strconv.FormatBool(v.Bool)
	case abi.ValInt64:
		return strconv.FormatInt(v.Int64, 10)
	case abi.ValString:
		return text(v.String)
	case abi.ValList:
		var out []string
		for _, e := range v.List {
			out = append(out, show(e))
		}
		return "[" + strings.Join(out, ", ") + "]"
	case abi.ValMap:
		return "{" + fields(v.Map) + "}"
	}
	return "none"
}

// text quotes a string that could act on the terminal or be taken for several
// fields: other actors may have written it.
func text(s string) string {
	if s == "" || strings.ContainsAny(s, " =,[]{}#\"") {
		return strconv.Quote(s)
	}
	return plain(s)
}

// plain quotes only what could act on the terminal.
func plain(s string) string {
	if strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(s)
	}
	return s
}
