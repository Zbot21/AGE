package host

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// crowd is a cartridge in which everybody acts at once, for a number of rounds.
// Its gate costs next to nothing, so that what is measured is the engine and the
// host.
type crowd struct {
	abi.Runtime
	rounds  uint64
	awaited []abi.AwaitedActor
	gates   int
}

func (c *crowd) Manifest() abi.CartridgeManifest {
	return abi.CartridgeManifest{Name: "crowd", Version: "1", Bots: []string{"b"}}
}
func (c *crowd) ListVerbs(string) []abi.VerbSpec {
	return []abi.VerbSpec{{Name: "go", Roles: []string{"player"}}}
}
func (c *crowd) CheckGate(w abi.WorldReadOnly, pending []abi.ActionRequest, _ []abi.ControlInput) (abi.GateDecision, error) {
	c.gates++
	switch {
	case w.Time() == c.rounds:
		return abi.GateDecision{Status: abi.GateEnded}, nil
	case len(pending) < len(c.awaited):
		return abi.GateDecision{Status: abi.GateWait, AwaitedActors: c.awaited}, nil
	}
	ids := make([]string, len(pending))
	for i, p := range pending {
		ids[i] = engine.RequestRef(p.ActorID, p.RequestID)
	}
	return abi.GateDecision{Status: abi.GateRun, StepKind: "turn", TimeDelta: 1, RunRequestIDs: ids}, nil
}
func (c *crowd) CanUse(string, string, string, abi.WorldReadOnly) (bool, error) { return true, nil }
func (c *crowd) CallVerb(string, abi.ExecInput) (abi.ExecOutput, error) {
	return abi.ExecOutput{}, nil
}
func (c *crowd) CallBot(string, abi.BotInput) (abi.ActionRequest, error) {
	return abi.ActionRequest{Verb: "go"}, nil
}
func (c *crowd) ArbitrateIntents(in abi.ArbitrateInput) (abi.ArbitrateOutput, error) {
	return abi.ArbitrateOutput{OrderedRequests: in.Requests}, nil
}
func (c *crowd) ValidateInvariants(abi.WorldReadOnly, abi.DirtySet) (bool, string, error) {
	return true, "", nil
}
func (c *crowd) ProjectView(string, string, abi.WorldReadOnly) (abi.StateSnapshot, error) {
	return abi.StateSnapshot{}, nil
}

// A round of many bots next to actors from the network asks the gate once per
// action, and does not go through everybody's actions again for every bot, let
// alone for every pair of them.
func TestManyBots(t *testing.T) {
	const remotes, rounds = 4, 3
	run := func(bots int) time.Duration {
		c := &crowd{rounds: rounds}
		opts := Options{Bots: map[string]string{}}
		var actors []abi.ActorRecord
		for i := range bots + remotes {
			id := fmt.Sprintf("a%05d", i)
			actors = append(actors, abi.ActorRecord{ActorID: id, Role: "player"})
			c.awaited = append(c.awaited, abi.AwaitedActor{ActorID: id, AllowedVerbs: []string{"go"}})
			if i%(bots/remotes+1) == 0 { // the network actors sit among the bots
				opts.Remotes = append(opts.Remotes, Remote{ActorID: id, Token: "token-" + id})
			} else {
				opts.Bots[id] = "b"
			}
		}
		e, err := engine.New(store.NewMem(store.Meta{WorldSeed: 1}), engine.Cartridge{Runtime: c}, actors, engine.Options{})
		if err != nil {
			t.Fatal(err)
		}
		h, err := New(e, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		failed := make(chan error, remotes)
		for _, r := range opts.Remotes {
			go func() {
				failed <- func() error {
					var since uint64
					for n := range rounds {
						a, err := h.Act(context.Background(), r.ActorID, Action{RequestID: fmt.Sprint(n), BasisStep: since, Verb: "go"})
						if err != nil || a.Status != store.StatusCommitted {
							return fmt.Errorf("%s, round %d: %+v, %v", r.ActorID, n, a, err)
						}
						since = a.State.Step
					}
					return nil
				}()
			}()
		}
		start := time.Now()
		rep, err := h.Run(context.Background())
		took := time.Since(start)
		if err != nil || rep.Row.Step != rounds {
			t.Fatalf("%+v, %v", rep, err)
		}
		for range remotes {
			if err := <-failed; err != nil {
				t.Fatal(err)
			}
		}
		if most := (rounds + 1) * (bots + remotes + 20); c.gates > most {
			t.Errorf("%d bots: the gate was asked %d times, want at most %d", bots, c.gates, most)
		}
		return took
	}
	// Eight times the bots would take 512 times as long if the work were cubic. What
	// is left of the quadratic part is the gate itself, which is asked after each
	// action and lists everybody it waits for. The best of three keeps noise out.
	best := func(bots int) time.Duration {
		d := run(bots)
		for range 2 {
			d = min(d, run(bots))
		}
		return d
	}
	small, large := best(500), best(4000)
	t.Logf("500 bots: %v, 4000 bots: %v", small, large)
	if large > 50*small {
		t.Errorf("500 bots took %v and 4000 bots %v", small, large)
	}
}
