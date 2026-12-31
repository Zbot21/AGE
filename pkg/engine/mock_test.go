package engine

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

type props = map[string]abi.Value

// mock is a cartridge assembled from Go functions. Every nil field has a
// permissive default.
type mock struct {
	manifest  abi.CartridgeManifest
	verbs     []abi.VerbSpec
	gate      func(w abi.WorldReadOnly, pending []abi.ActionRequest, controls []abi.ControlInput) (abi.GateDecision, error)
	canUse    func(actor, verb string, w abi.WorldReadOnly) (bool, error)
	enum      func(actor, resolver string, view abi.StateSnapshot) ([]string, error)
	verb      func(name string, in abi.ExecInput) (abi.ExecOutput, error)
	hook      func(name string, in abi.ExecInput) (abi.ExecOutput, error)
	arbitrate func(in abi.ArbitrateInput) (abi.ArbitrateOutput, error)
	validate  func(w abi.WorldReadOnly, d abi.DirtySet) (bool, string, error)
	project   func(actor, role string, w abi.WorldReadOnly) (abi.StateSnapshot, error)
	bot       func(name string, in abi.BotInput) (abi.ActionRequest, error)
	resolve   func(in abi.ConflictInput) (abi.ConflictOutput, error)
	fallback  func(actor string, w abi.WorldReadOnly) (*abi.ActionRequest, error) // DefaultAction
}

func (m *mock) Manifest() abi.CartridgeManifest { return m.manifest }
func (m *mock) ListVerbs(role string) []abi.VerbSpec {
	var out []abi.VerbSpec
	for _, v := range m.verbs {
		if len(v.Roles) == 0 || slices.Contains(v.Roles, role) {
			out = append(out, v)
		}
	}
	return out
}
func (m *mock) CheckGate(w abi.WorldReadOnly, p []abi.ActionRequest, c []abi.ControlInput) (abi.GateDecision, error) {
	return m.gate(w, p, c)
}
func (m *mock) CanUse(actor, _, verb string, w abi.WorldReadOnly) (bool, error) {
	if m.canUse == nil {
		return true, nil
	}
	return m.canUse(actor, verb, w)
}
func (m *mock) ResolveEnum(actor, _, resolver string, v abi.StateSnapshot) ([]string, error) {
	return m.enum(actor, resolver, v)
}
func (m *mock) CallVerb(name string, in abi.ExecInput) (abi.ExecOutput, error) {
	if m.verb == nil {
		return abi.ExecOutput{}, nil
	}
	return m.verb(name, in)
}
func (m *mock) CallHook(name string, in abi.ExecInput) (abi.ExecOutput, error) {
	if m.hook == nil {
		return abi.ExecOutput{}, nil
	}
	return m.hook(name, in)
}
func (m *mock) CallBot(name string, in abi.BotInput) (abi.ActionRequest, error) {
	return m.bot(name, in)
}
func (m *mock) DefaultAction(actor, _ string, w abi.WorldReadOnly) (*abi.ActionRequest, error) {
	if m.fallback == nil {
		return nil, nil
	}
	return m.fallback(actor, w)
}
func (m *mock) ArbitrateIntents(in abi.ArbitrateInput) (abi.ArbitrateOutput, error) {
	if m.arbitrate == nil {
		return abi.ArbitrateOutput{OrderedRequests: in.Requests}, nil
	}
	return m.arbitrate(in)
}
func (m *mock) ResolveConflicts(in abi.ConflictInput) (abi.ConflictOutput, error) {
	return m.resolve(in)
}
func (m *mock) ValidateInvariants(w abi.WorldReadOnly, d abi.DirtySet) (bool, string, error) {
	if m.validate == nil {
		return true, "", nil
	}
	return m.validate(w, d)
}
func (m *mock) ProjectView(actor, role string, w abi.WorldReadOnly) (abi.StateSnapshot, error) {
	if m.project == nil {
		return abi.StateSnapshot{}, nil
	}
	return m.project(actor, role, w)
}

// ---- mutation helpers ----

func create(id, kind string, p props, tag string) abi.Mutation {
	return abi.Mutation{Op: "create", EntityID: id, Kind: kind, OwnerRole: "world", Value: abi.Map(p), Tag: tag}
}
func set(id, path string, v abi.Value) abi.Mutation {
	return abi.Mutation{Op: "set_prop", EntityID: id, Path: path, Value: v}
}
func add(id, path string, d int64) abi.Mutation {
	return abi.Mutation{Op: "add", EntityID: id, Path: path, AddDelta: d}
}
func schedule(id string, due uint64, hook string) abi.Mutation {
	return abi.Mutation{Op: "schedule_event", Scheduled: &abi.ScheduledEvent{EventID: id, DueTime: due, HookName: hook}}
}
func out(m ...abi.Mutation) (abi.ExecOutput, error) { return abi.ExecOutput{Mutations: m}, nil }

func num(w abi.WorldReadOnly, id, prop string) int64 {
	e, ok := w.GetEntity(id)
	if !ok {
		return 0
	}
	return e.Props[prop].Int64
}

func ids(reqs []abi.ActionRequest) []string {
	var out []string
	for _, r := range reqs {
		out = append(out, RequestRef(r.ActorID, r.RequestID))
	}
	return out
}

func act(actor, id, verb string, basis uint64, args props) abi.ActionRequest {
	role := "player"
	if actor == "dm" {
		role = "dm"
	}
	return abi.ActionRequest{RequestID: id, BasisStep: basis, ActorID: actor, Role: role, Verb: verb, Args: args}
}

// awaitAll waits until n requests are pending, then runs them all as a turn.
func awaitAll(n int, verbs []string, actors ...string) func(abi.WorldReadOnly, []abi.ActionRequest, []abi.ControlInput) (abi.GateDecision, error) {
	return func(_ abi.WorldReadOnly, p []abi.ActionRequest, _ []abi.ControlInput) (abi.GateDecision, error) {
		d := abi.GateDecision{Status: abi.GateWait, StepKind: "turn", TimeDelta: 1}
		for _, a := range actors {
			d.AwaitedActors = append(d.AwaitedActors, abi.AwaitedActor{ActorID: a, AllowedVerbs: verbs})
		}
		if len(p) >= n {
			d.Status, d.RunRequestIDs = abi.GateRun, ids(p)
		}
		return d, nil
	}
}

var trio = []abi.ActorRecord{{ActorID: "dm", Role: "dm"}, {ActorID: "p1", Role: "player", EntityID: "m1"}, {ActorID: "p2", Role: "player", EntityID: "m2"}}

func start(t testing.TB, m *mock, actors []abi.ActorRecord, opts Options) *Engine {
	t.Helper()
	e, err := New(store.NewMem(store.Meta{WorldSeed: 42}), Cartridge{Runtime: m}, actors, opts)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// peek reads committed state directly.
func peek(e *Engine) *world { return e.committedWorld() }

// ---- the duel: a small stateful cartridge exercising every record type ----

const duelBundle, duelBundleV2 = "duel v1", "duel v2"

// duelStyles are suffixes of the two bundles that change how steps execute. All
// but the first have simultaneous turns; "mixed" has them in even steps only.
var duelStyles = []string{"", " first_wins", " reject_all", " script", " mixed"}

// loadDuel is the Loader for the replay tests. Version 2 hits harder, adds a
// new hook, and migrates the world.
func loadDuel(bundle []byte) (Cartridge, error) {
	bonus := int64(0)
	hooks := []string{"poison", "spawn"}
	migrate := ""
	name, style := string(bundle)[:min(len(bundle), len(duelBundle))], string(bundle)[min(len(bundle), len(duelBundle)):]
	if !slices.Contains(duelStyles, style) {
		return Cartridge{}, fmt.Errorf("unknown bundle %q", bundle)
	}
	switch name {
	case duelBundle:
	case duelBundleV2:
		bonus, migrate, hooks = 5, "on_migrate", append(hooks, "frost")
	default:
		return Cartridge{}, fmt.Errorf("unknown bundle %q", bundle)
	}
	players := []string{"hit", "poison", "summon", "cheat", "refuse", "crash"}
	specs := []abi.VerbSpec{{Name: "edit", Roles: []string{"dm"}, StalenessPolicy: abi.StalenessRevalidate,
		Params: []abi.ParamSpec{{Name: "by", Type: "int", Required: true}}}}
	for _, v := range players {
		specs = append(specs, abi.VerbSpec{Name: v, Roles: []string{"player"}})
	}
	foe := map[string]string{"p1": "m2", "p2": "m1"}
	m := &mock{
		manifest: abi.CartridgeManifest{Name: "duel", EntityKinds: []string{"mon", "minion", "log"}, Hooks: hooks,
			OnStepEnd: []abi.HookSpec{{Name: "regen", StepKinds: []string{"turn"}}, {Name: "cleanup"}}, InitHook: "init", MigrateHook: migrate},
		verbs: specs,
		gate: func(w abi.WorldReadOnly, p []abi.ActionRequest, c []abi.ControlInput) (abi.GateDecision, error) {
			awaited := []abi.AwaitedActor{{ActorID: "dm", AllowedVerbs: []string{"edit"}}, {ActorID: "p1", AllowedVerbs: players}, {ActorID: "p2", AllowedVerbs: players}}
			d := abi.GateDecision{Status: abi.GateWait, AwaitedActors: awaited}
			for _, r := range p {
				if r.ActorID == "dm" { // a DM edit runs alone, at time +0
					d.Status, d.StepKind, d.RunRequestIDs = abi.GateRun, "dm", []string{RequestRef("dm", r.RequestID)}
					return d, nil
				}
			}
			for _, ctl := range c {
				if ctl.Kind == "advance" {
					d.Status, d.StepKind, d.TimeDelta = abi.GateRun, "tick", 3
					if _, ok := w.NextScheduledTime(); ok {
						d.Status, d.TimeDelta = abi.GateJump, 0
					}
					return d, nil
				}
			}
			if need := 2 - len(w.ConnectedActors()); len(p) >= max(need, 1) { // connected players may skip a turn
				d.Status, d.StepKind, d.TimeDelta, d.RunRequestIDs = abi.GateRun, "turn", 1, ids(p)
			}
			return d, nil
		},
		canUse: func(actor, verb string, w abi.WorldReadOnly) (bool, error) {
			return verb != "summon" || len(w.EntitiesByTag("minion")) < 4, nil
		},
		verb: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			ctx := in.World.(abi.IDAllocator)
			rng := rand.New(rand.NewPCG(in.Seed, 0))
			target := foe[in.ActorID]
			switch name {
			case "edit":
				return out(add("m1", "hp", in.Args["by"].Int64))
			case "hit":
				ev := ctx.NextEventID()
				dmg := 1 + rng.Int64N(6) + bonus
				return abi.ExecOutput{Mutations: []abi.Mutation{add(target, "hp", -dmg), set(target, "last.hit_by", abi.Str(ev))},
					Events: []abi.Event{{EventID: ev, Type: "hit", Visibility: []string{"public"}, Salience: dmg, Payload: props{"dmg": abi.Int(dmg)}}}}, nil
			case "poison":
				ev := ctx.NextEventID()
				s := schedule(ctx.AllocID("psn"), in.Time+1+rng.Uint64N(6), "poison")
				s.Scheduled.TargetEntityID, s.Scheduled.CausedBy = target, []string{ev}
				return abi.ExecOutput{Mutations: []abi.Mutation{s}, Events: []abi.Event{{EventID: ev, Type: "poisoned", Visibility: []string{"actor:" + in.ActorID}}}}, nil
			case "summon":
				id := ctx.AllocID("min")
				return out(create(id, "minion", props{"owner": abi.Str(in.ActorID)}, "minion"),
					abi.Mutation{Op: "link", Relation: &abi.RelationDelta{FromID: id, RelType: "guards", ToID: in.World.Actors()[1].EntityID}},
					schedule("", in.Time+2, "spawn"))
			case "cheat":
				return out(add(target, "hp", -1_000_000))
			case "refuse":
				return abi.ExecOutput{Error: "you may not"}, nil
			}
			panic("secret stack trace")
		},
		hook: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			switch name {
			case "init":
				return out(create("m1", "mon", props{"hp": abi.Int(10_000)}, "alive"), create("m2", "mon", props{"hp": abi.Int(10_000)}, "alive"),
					schedule("first", 4, "spawn"))
			case "regen":
				var ms []abi.Mutation
				for _, e := range in.World.EntitiesByTag("alive") {
					ms = append(ms, add(e.ID, "hp", int64(in.Seed%2)))
				}
				return out(ms...)
			case "cleanup": // drop the oldest minion once four exist
				if ms := in.World.EntitiesByTag("minion"); len(ms) >= 4 {
					return out(abi.Mutation{Op: "delete", EntityID: ms[0].ID})
				}
			case "poison":
				ev := in.ScheduledEvent
				return abi.ExecOutput{Mutations: []abi.Mutation{add(ev.TargetEntityID, "hp", -2)}, Events: []abi.Event{{Type: "poison_tick", Visibility: []string{"public"}}}}, nil
			case "on_migrate":
				return out(set("m1", "migrated", abi.Bool(true)), schedule("cold", in.Time+3, "frost"))
			}
			return out()
		},
		validate: func(w abi.WorldReadOnly, d abi.DirtySet) (bool, string, error) {
			for _, id := range d.EntityIDs {
				if num(w, id, "hp") < 0 {
					return false, id + " has negative hp", nil
				}
			}
			return true, "", nil
		},
		project: func(actor, _ string, w abi.WorldReadOnly) (abi.StateSnapshot, error) {
			var s abi.StateSnapshot
			for _, e := range w.EntitiesByTag("alive") {
				s.Entities = append(s.Entities, *e)
			}
			return s, nil
		},
	}
	if style != "" {
		styleDuel(m, style[1:])
	}
	return Cartridge{Runtime: m, Bundle: bundle}, nil
}

// styleDuel makes the duel simultaneous, and gives the players things to fight
// over: hits and poison contend for a prop, summons for a lock.
func styleDuel(m *mock, style string) {
	switch style {
	case "script":
		m.manifest.ConflictPolicy = "script:judge"
	case "reject_all":
		m.manifest.ConflictPolicy = "builtin:reject_all"
	}
	m.manifest.ExecMode = abi.ExecSimultaneous
	if style == "mixed" {
		m.manifest.ExecMode = ""
		gate := m.gate
		m.gate = func(w abi.WorldReadOnly, p []abi.ActionRequest, c []abi.ControlInput) (abi.GateDecision, error) {
			d, err := gate(w, p, c)
			if d.ExecMode = abi.ExecSequential; w.Step()%2 == 0 {
				d.ExecMode = abi.ExecSimultaneous
			}
			return d, err
		}
	}
	verb := m.verb
	m.verb = func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
		o, err := verb(name, in)
		switch name {
		case "hit", "poison":
			o.Mutations = append(o.Mutations, set("m1", "last.actor", abi.Str(in.ActorID)))
		case "summon":
			o.Mutations[0].LockKey = "circle"
		}
		return o, err
	}
	m.resolve = func(in abi.ConflictInput) (abi.ConflictOutput, error) {
		// The dice decide, and the world remembers it.
		winner := int(in.Seed % uint64(len(in.Batches)))
		ev := in.World.(abi.IDAllocator).NextEventID()
		o := abi.ConflictOutput{AcceptedBatchIDs: []string{in.Batches[winner].BatchID}, Mutations: []abi.Mutation{add("m2", "clashes", int64(len(in.Conflicts)))},
			Events: []abi.Event{{EventID: ev, Type: "clash", Visibility: []string{"public"}}}}
		for i, b := range in.Batches {
			if i != winner {
				o.DroppedBatchIDs = append(o.DroppedBatchIDs, b.BatchID)
			}
		}
		return o, nil
	}
}

func duel(t testing.TB, bundle string) Cartridge {
	t.Helper()
	c, err := loadDuel([]byte(bundle))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// playDuel feeds random valid, stale, duplicate and illegal inputs, in random
// groupings, until the run reaches the target step.
func playDuel(t testing.TB, e *Engine, r *rand.Rand, until uint64) {
	t.Helper()
	verbs := []string{"hit", "hit", "poison", "summon", "cheat", "refuse", "crash", "edit", "fly"}
	kinds := []string{"advance", "connect", "disconnect", "force_advance_step", "bogus"}
	var sent []abi.ActionRequest
	for n := 0; e.Last().Step < until; n++ {
		at := e.Last().Step
		if r.IntN(5) == 0 {
			if _, err := e.Control(abi.ControlInput{ControlID: fmt.Sprint("c", n), Kind: kinds[r.IntN(len(kinds))], ActorID: []string{"p1", "p2", "ghost"}[r.IntN(3)]}); err != nil {
				t.Fatal(err)
			}
		}
		var reqs []abi.ActionRequest
		for range 1 + r.IntN(3) {
			q := act([]string{"p1", "p2"}[r.IntN(2)], fmt.Sprintf("a%d-%d-%d", at, n, len(reqs)), verbs[r.IntN(len(verbs))], at-min(at, uint64(r.IntN(2))), nil)
			switch {
			case r.IntN(8) == 0:
				q = act("dm", q.RequestID, "edit", 0, props{"by": abi.Int(r.Int64N(20))})
			case len(sent) > 0 && r.IntN(10) == 0:
				q = sent[r.IntN(len(sent))] // retry of an old request
			}
			q.Rationale, q.ModelID = fmt.Sprint("secret thought ", n), "model-x"
			reqs = append(reqs, q)
			sent = append(sent, q)
		}
		var err error
		if r.IntN(2) == 0 {
			_, err = e.SubmitAndRun(reqs...)
		} else if _, err = e.Submit(reqs...); err == nil && r.IntN(3) > 0 {
			_, err = e.Step()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func openDB(t testing.TB, path string, opts store.SQLiteOptions) *store.SQLite {
	t.Helper()
	db, err := store.OpenSQLite(path, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func createDB(t testing.TB, opts store.SQLiteOptions) (*store.SQLite, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "run.sqlite")
	db, err := store.CreateSQLite(path, store.Meta{WorldSeed: 42}, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}
