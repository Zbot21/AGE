package studio

import (
	"fmt"
	"slices"
	"testing"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

type obj = map[string]abi.Value

// match is a game of mafia in which p1 and p2 are mafia (p2 the framer), p3 is the
// doctor and p4 a detective who gets every answer the wrong way round.
type match struct {
	*playtest.Run
	n int
}

func newMatch(t testing.TB) *match {
	roles := obj{}
	for i, role := range []string{"mafia", "mafia", "doctor", "detective", "villager", "villager", "villager"} {
		roles[fmt.Sprintf("p%d", i+1)] = abi.Str(role)
	}
	cart := playtest.Cartridge(t, "cartridges/mafia", obj{"fixed_roles": abi.Map(roles), "enable_framer": abi.Bool(true), "detective_sanity": abi.Str("insane")})
	var actors []abi.ActorRecord
	for i := range 7 {
		actors = append(actors, abi.ActorRecord{ActorID: fmt.Sprintf("p%d", i+1), Role: "player"})
	}
	return &match{Run: playtest.Record(t, 1, cart, actors, engine.Options{CheckpointEvery: 10})}
}

func (m *match) do(actor, verb string, args obj) {
	m.T.Helper()
	m.n++
	if got := m.Do(actor, fmt.Sprintf("r%d-%d", m.E.Last().Step, m.n), verb, args); got != store.StatusCommitted && got != store.StatusPending {
		m.T.Fatalf("%s by %s: %s", verb, actor, got)
	}
}

func (m *match) awaited() []string {
	m.T.Helper()
	ids, err := m.E.Absent()
	if err != nil {
		m.T.Fatal(err)
	}
	return ids
}

func (m *match) phase() string {
	v := m.Look("p1")
	i := slices.IndexFunc(v.Entities, func(e abi.Entity) bool { return e.ID == "phase:current" })
	return v.Entities[i].Props["name"].String
}

// talk lets everybody say their line, if they have one, until the phase is over.
func (m *match) talk(phase, channel string, lines map[string]string) {
	m.T.Helper()
	if m.phase() != phase {
		m.T.Fatalf("the phase is %s, want %s", m.phase(), phase)
	}
	said := map[string]bool{}
	for m.phase() == phase {
		for _, a := range m.awaited() {
			if m.phase() != phase {
				return
			}
			if lines[a] != "" && !said[a] {
				said[a] = true
				m.do(a, "post_message", obj{"channel_id": abi.Str(channel), "body": abi.Str(lines[a])})
			} else {
				m.do(a, "pass", nil)
			}
			m.Step()
		}
	}
}

// together lets those who are waited for act at the same time: each a verb and a target.
func (m *match) together(orders map[string][2]string) {
	m.T.Helper()
	for _, a := range m.awaited() {
		o, ok := orders[a]
		if !ok {
			o = [2]string{"cast_vote", "abstain"}
		}
		m.do(a, o[0], obj{"target_id": abi.Str(o[1])})
	}
	m.Step()
}

// firstTalk is the discussion of the first day.
func (m *match) firstTalk() {
	m.T.Helper()
	m.Step()
	m.talk("day_discussion", "chan:town_square", map[string]string{
		"p1": "Good morning. I suspect p5, who has been far too quiet since we sat down.",
		"p4": "Let us hear everybody before we vote. I will look into someone tonight.",
		"p5": "Quiet is not a crime! I suspect p1."})
}

// goOn plays from the first vote to the second night. The first vote is a tie unless
// out names someone. In the first night p4 is told that p5, whom p2 framed, is with the
// town, and p3 saves p6; in the second one p6 dies.
func (m *match) goOn(out string) {
	m.T.Helper()
	votes := map[string][2]string{"p1": {"cast_vote", "p5"}, "p5": {"cast_vote", "p1"}, "p6": {"cast_vote", "p1"}, "p7": {"cast_vote", "p5"}}
	if out != "" {
		for i := range 7 {
			votes[fmt.Sprintf("p%d", i+1)] = [2]string{"cast_vote", out}
		}
	}
	m.together(votes)
	m.talk("night_mafia_chat", "chan:mafia_den", map[string]string{"p1": "Let us take out p6.", "p2": "Agreed, and I frame p5."})
	target := "p5"
	if out == "p5" {
		target = "p7"
	}
	m.together(map[string][2]string{"p1": {"mafia_kill", "p6"}, "p2": {"mafia_frame", target}, "p3": {"doctor_protect", "p6"}, "p4": {"detective_investigate", target}})
	if out != "" {
		m.talk("dead_react", "chan:dead_lounge", map[string]string{out: "Well, that was quick."})
		return
	}
	m.talk("day_discussion", "chan:town_square", map[string]string{"p4": "I investigated p5: town", "p1": "I suspect p7."})
	m.together(map[string][2]string{"p1": {"cast_vote", "p7"}, "p2": {"cast_vote", "p7"}, "p3": {"cast_vote", "p7"}, "p4": {"cast_vote", "p7"}})
	m.talk("night_mafia_chat", "chan:mafia_den", map[string]string{"p1": "Now p6."})
	m.together(map[string][2]string{"p1": {"mafia_kill", "p6"}, "p2": {"mafia_frame", "p5"}, "p3": {"doctor_protect", "p3"}, "p4": {"detective_investigate", "p1"}})
	m.talk("dead_react", "chan:dead_lounge", map[string]string{"p7": "I told you it was not me."})
}
