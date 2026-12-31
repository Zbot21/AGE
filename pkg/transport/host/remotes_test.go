package host

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// lodge is a cartridge in which the actor "boss" lets in and shuts out "ann".
type lodge struct{ crowd }

func (c *lodge) ListVerbs(string) []abi.VerbSpec {
	return []abi.VerbSpec{{Name: "spawn_actor", Roles: []string{"player"}}, {Name: "retire_actor", Roles: []string{"player"}}, {Name: "rest", Roles: []string{"player"}}}
}

func (c *lodge) CallVerb(verb string, _ abi.ExecInput) (abi.ExecOutput, error) {
	if verb == "rest" {
		return abi.ExecOutput{}, nil
	}
	return abi.ExecOutput{Mutations: []abi.Mutation{{Op: verb, Actor: &abi.ActorRecord{ActorID: "ann", Role: "player"}}}}, nil
}

// open returns a host that runs no steps by itself, so that a test decides what
// comes between two of them; boss runs one.
func open(t *testing.T) (h *Host, tokens *[]Credential, boss func(verb string)) {
	t.Helper()
	c := &lodge{crowd{rounds: 1000, awaited: []abi.AwaitedActor{{ActorID: "boss", AllowedVerbs: []string{"spawn_actor", "retire_actor", "rest"}}}}}
	e, err := engine.New(store.NewMem(store.Meta{}), engine.Cartridge{Runtime: c}, []abi.ActorRecord{{ActorID: "boss", Role: "player"}}, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	tokens = &[]Credential{}
	h, err = New(e, Options{Bots: map[string]string{"boss": ""}, OnToken: func(c Credential) { *tokens = append(*tokens, c) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h, tokens, func(verb string) {
		t.Helper()
		at := e.Last().Step
		res, err := e.SubmitAndRun(abi.ActionRequest{RequestID: string(rune('a' + at)), ActorID: "boss", Role: "player", BasisStep: at, Verb: verb})
		if err != nil || res[0].Status != store.StatusCommitted {
			t.Fatal(verb, res, err)
		}
	}
}

func (h *Host) ann(t *testing.T) *remote {
	t.Helper()
	r, err := h.remote("ann")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A request that was let in just before its actor was retired logs nothing and
// gets nothing, neither before Run has seen to the retirement nor after, nor once
// somebody else plays the actor.
func TestLateRequest(t *testing.T) {
	h, tokens, boss := open(t)
	refused := func(when string, who *remote) {
		t.Helper()
		if err := h.attach(who); err != nil {
			t.Fatal(err)
		}
		if on := h.e.Connected(); len(on) != 0 {
			t.Errorf("%s: connected are %v", when, on)
		}
		ctx := context.WithValue(context.Background(), actorKey{}, who)
		_, state := h.State(ctx, "ann")
		_, chronicle := h.Chronicle(ctx, "ann", 0)
		_, channel := h.Channel(ctx, "ann", "c", 0, 0)
		_, gone := h.Gone(ctx, "ann")
		_, act := h.Act(ctx, "ann", Action{RequestID: "x", Verb: "rest"})
		_, wait := h.Wait(ctx, "ann", nil)
		for what, err := range map[string]error{"state": state, "chronicle": chronicle, "channel": channel, "events": gone, "act": act, "wait": wait} {
			var known *Error
			if !errors.As(err, &known) || known.Code != "unknown_actor" {
				t.Errorf("%s: %s gave %v", when, what, err)
			}
		}
	}
	boss("spawn_actor")
	old := h.ann(t)
	boss("retire_actor")
	refused("retired", old)
	if err := h.tellRoster(); err != nil {
		t.Fatal(err)
	}
	refused("retired and seen to", old)
	boss("spawn_actor")
	refused("spawned again", old)
	if err := h.tellRoster(); err != nil {
		t.Fatal(err)
	}

	// Over HTTP the token is good up to the retirement, and no longer.
	served := 0
	web := h.Authenticate(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served++ }))
	ask := func() int {
		w, r := httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", "Bearer "+(*tokens)[len(*tokens)-1].Token)
		web.ServeHTTP(w, r)
		return w.Code
	}
	if got := ask(); got != 200 || served != 1 || !slices.Equal(h.e.Connected(), []string{"ann"}) {
		t.Errorf("status %d, served %d, connected %v", got, served, h.e.Connected())
	}
	boss("retire_actor")
	if got := ask(); got != 401 || served != 1 {
		t.Errorf("status %d, served %d after the retirement", got, served)
	}
}

// Steps can follow each other before Run logs who has left.
func TestBackBeforeTheDisconnect(t *testing.T) {
	for _, attach := range []bool{true, false} {
		h, _, boss := open(t)
		boss("spawn_actor")
		if err := h.attach(h.ann(t)); err != nil {
			t.Fatal(err)
		}
		boss("retire_actor")
		boss("spawn_actor")
		var want []string
		if attach {
			want = []string{"ann"}
			if err := h.attach(h.ann(t)); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.tellRoster(); err != nil {
			t.Fatal(err)
		}
		if on := h.e.Connected(); !slices.Equal(on, want) {
			t.Errorf("connected are %v, want %v", on, want)
		}
	}
}

// A spawned actor has news from the step that spawned it, and none from steps that
// do not concern it, however soon they follow.
func TestSpawnedWakes(t *testing.T) {
	for range 200 {
		h, _, boss := open(t)
		boss("spawn_actor")
		boss("rest")
		boss("rest")
		r := h.ann(t)
		if woken, _ := r.news(0); !woken {
			t.Fatal("no news of the spawning")
		}
		if woken, _ := r.news(1); woken {
			t.Fatal("woken by another's step")
		}
		h.Close()
	}
	h, _, boss := open(t)
	boss("spawn_actor")
	boss("rest")
	time.Sleep(20 * time.Millisecond)
	if woken, _ := h.ann(t).news(1); woken {
		t.Error("woken later by another's step")
	}
}
