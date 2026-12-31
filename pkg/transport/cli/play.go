// Package cli plays a run from the terminal: it seats people and cartridge bots
// at the actors of an engine and takes turns between them.
package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// DriverCLI seats a person at the terminal; DriverBot, followed by a name, seats
// one of the cartridge's bots.
const (
	DriverCLI = "cli"
	DriverBot = "bot:"
)

// Seat says who acts for an actor.
type Seat struct {
	ActorID string
	Role    string
	Driver  string
}

// ParseSeat reads "<id>:<role>=<driver>".
func ParseSeat(s string) (Seat, error) {
	who, driver, ok := strings.Cut(s, "=")
	id, role, ok2 := strings.Cut(who, ":")
	if !ok || !ok2 || id == "" || role == "" {
		return Seat{}, fmt.Errorf("actor %q: want <id>:<role>=<driver>", s)
	}
	seat := Seat{id, role, driver}
	if driver != DriverCLI && (!strings.HasPrefix(driver, DriverBot) || driver == DriverBot) {
		return seat, fmt.Errorf("actor %q: unknown driver %q; use cli or bot:<name>", s, driver)
	}
	return seat, nil
}

// Drivers returns who was last seated at each actor of a stored run, as logged
// by Connect.
func Drivers(b store.Backend) (map[string]string, error) {
	rows, err := b.ConnectionInputs()
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, r := range rows {
		if d := r.Args["driver"].String; r.Verb == "connect" && d != "" {
			out[r.ActorID] = d
		}
	}
	return out, nil
}

// CheckDrivers reports a seat whose bot the cartridge does not have, or whose
// actor is seated already.
func CheckDrivers(m abi.CartridgeManifest, seats []Seat) error {
	for i, s := range seats {
		if slices.ContainsFunc(seats[:i], func(o Seat) bool { return o.ActorID == s.ActorID }) {
			return fmt.Errorf("actor %q is seated twice", s.ActorID)
		}
		if bot, ok := strings.CutPrefix(s.Driver, DriverBot); ok && !slices.Contains(m.Bots, bot) {
			return fmt.Errorf("actor %q: the cartridge has no bot %q, only %q", s.ActorID, bot, m.Bots)
		}
	}
	return nil
}

// Connect checks every seat against the run and logs that its actor is present.
func Connect(e *engine.Engine, seats []Seat) error {
	if err := CheckSeats(e.Manifest(), e.Actors(), seats); err != nil {
		return err
	}
	for _, s := range seats {
		if err := connection(e, "connect", s); err != nil {
			return err
		}
	}
	return nil
}

// CheckSeats checks what CheckDrivers does, and that the actors exist with the
// roles their seats give.
func CheckSeats(m abi.CartridgeManifest, actors []abi.ActorRecord, seats []Seat) error {
	if err := CheckDrivers(m, seats); err != nil {
		return err
	}
	for _, s := range seats {
		n := slices.IndexFunc(actors, func(a abi.ActorRecord) bool { return a.ActorID == s.ActorID })
		if n < 0 {
			return fmt.Errorf("the run has no actor %q", s.ActorID)
		}
		if actors[n].Role != s.Role {
			return fmt.Errorf("actor %q has the role %q, not %q", s.ActorID, actors[n].Role, s.Role)
		}
	}
	return nil
}

func connection(e *engine.Engine, kind string, s Seat) error {
	res, err := e.Control(abi.ControlInput{Kind: kind, ActorID: s.ActorID, Payload: map[string]abi.Value{"driver": abi.Str(s.Driver)}})
	if err == nil && res.Status == store.StatusRejected {
		err = fmt.Errorf("%s of actor %q was refused: %s", kind, s.ActorID, res.Code)
	}
	return err
}

// ErrQuit is returned by Play when a person leaves the terminal. The run can be
// resumed.
var ErrQuit = errors.New("cli: left the run")

// roleDM may act at any time, is never waited for, and may force a step.
const roleDM = "dm"

// Play runs until the gate ends the run, a person quits, or the run waits for an
// actor whom nobody can act for. term may be nil when every seat is a bot.
//
// In each round the bots choose first, then the people one after another, and
// referees last, so that they can still step in before the turn runs. Nobody is
// shown another's pending choice.
func Play(e *engine.Engine, seats []Seat, term *Terminal) (engine.StepReport, error) {
	for {
		rep, err := e.Step()
		if err != nil || rep.Status == abi.GateEnded {
			return rep, err
		}
		if rep.Committed {
			continue
		}
		if err := round(e, seats, term); err != nil {
			return rep, err
		}
	}
}

// current gives the seats the roles their actors have now: the rules may change them.
func current(e *engine.Engine, seats []Seat) []Seat {
	seats = slices.Clone(seats)
	for _, a := range e.Actors() {
		if i := slices.IndexFunc(seats, func(s Seat) bool { return s.ActorID == a.ActorID }); i >= 0 {
			seats[i].Role = a.Role
		}
	}
	return seats
}

// round lets every absent actor choose once.
func round(e *engine.Engine, seats []Seat, term *Terminal) error {
	absent, err := e.Absent()
	if err != nil {
		return err
	}
	seats = current(e, seats)
	bots := false
	var people, referees []Seat
	var missing []string
	for _, id := range absent {
		i := slices.IndexFunc(seats, func(s Seat) bool { return s.ActorID == id })
		if i < 0 {
			missing = append(missing, id)
			continue
		}
		bot, isBot := strings.CutPrefix(seats[i].Driver, DriverBot)
		switch {
		case !isBot && seats[i].Role == roleDM:
			referees = append(referees, seats[i])
		case !isBot:
			people = append(people, seats[i])
		default:
			res, err := e.RunBot(id, bot)
			if err != nil {
				return err
			}
			if res.Status == store.StatusRejected {
				return fmt.Errorf("bot %q of actor %q chose an illegal action: %s: %s", bot, id, res.Code, res.Message)
			}
			bots = true
		}
	}
	people = append(people, referees...)
	if len(people) == 0 && !bots {
		if len(missing) == 0 {
			return errors.New("the run is waiting, but no actor can act")
		}
		return fmt.Errorf("the run is waiting for %s, who has no driver", strings.Join(missing, ", "))
	}
	for _, s := range people {
		step := e.Last().Step
		if err := term.turn(e, s); err != nil {
			return err
		}
		if e.Last().Step != step { // the choice ran a step: the others face a new world
			return nil
		}
	}
	return nil
}

// Disconnect logs that the seated actors have left.
func Disconnect(e *engine.Engine, seats []Seat) error {
	for _, s := range seats {
		if err := connection(e, "disconnect", s); err != nil {
			return err
		}
	}
	return nil
}
