// Package cli plays a run from the terminal: it seats people and cartridge bots
// at the actors of an engine and takes turns between them.
package cli

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// Drivers of a seat. DriverBot is followed by the name of one of the cartridge's
// bots. DriverToken is the network: on the command line it is followed by ":" and
// the actor's bearer token, but the token goes no further than Seat.Token.
const (
	DriverCLI   = "cli"
	DriverBot   = "bot:"
	DriverStdio = "mcp-stdio"
	DriverToken = "token"
)

// Seat says who acts for an actor.
type Seat struct {
	ActorID string
	Role    string
	Driver  string
	Token   string // secret; never logged or saved
	Model   string // logged as the model_id of what the actor does over the network
}

// Remote reports whether the actor acts from outside this process.
func (s Seat) Remote() bool { return s.Driver == DriverStdio || s.Driver == DriverToken }

var bearer = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

// ParseSeat reads "<id>:<role>=<driver>[,model=<model_id>]". Its errors do not
// repeat a token.
func ParseSeat(s string) (Seat, error) {
	who, driver, ok := strings.Cut(s, "=")
	id, role, ok2 := strings.Cut(who, ":")
	if !ok || !ok2 || id == "" || role == "" {
		return Seat{}, fmt.Errorf("actor %q: want <id>:<role>=<driver>", who)
	}
	seat := Seat{ActorID: id, Role: role}
	model := ""
	if i := strings.LastIndex(driver, ",model="); i >= 0 {
		driver, model = driver[:i], driver[i+len(",model="):]
		if model == "" || !utf8.ValidString(model) {
			return seat, fmt.Errorf("actor %q: model= needs a name", who)
		}
	}
	token, isToken := strings.CutPrefix(driver, DriverToken+":")
	switch {
	case isToken && !bearer.MatchString(token):
		return seat, fmt.Errorf("actor %q: a token is made of letters, digits and . _ ~ + / -", who)
	case isToken:
		seat.Driver, seat.Token, seat.Model = DriverToken, token, model
	case driver == DriverStdio:
		seat.Driver, seat.Model = driver, model
	case driver != DriverCLI && (!strings.HasPrefix(driver, DriverBot) || driver == DriverBot):
		return seat, fmt.Errorf("actor %q: unknown driver; use cli, bot:<name>, mcp-stdio or token:<bearer_token>", who)
	case model != "":
		return seat, fmt.Errorf("actor %q: only mcp-stdio and token: take a model", who)
	default:
		seat.Driver = driver
	}
	return seat, nil
}

// Drivers returns who was last seated at each actor of a stored run, as logged
// by Connect. Tokens are not among it.
func Drivers(b store.Backend) (map[string]Seat, error) {
	rows, err := b.ConnectionInputs()
	if err != nil {
		return nil, err
	}
	out := map[string]Seat{}
	for _, r := range rows {
		if d := r.Args["driver"].String; r.Verb == "connect" && d != "" {
			out[r.ActorID] = Seat{ActorID: r.ActorID, Driver: d, Model: r.ModelID}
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
		res, err := e.Connect(s.ActorID, s.Driver, s.Model)
		if err := refused("connect", s, res, err); err != nil {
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

func refused(what string, s Seat, res engine.Result, err error) error {
	if err == nil && res.Status == store.StatusRejected {
		err = fmt.Errorf("%s of actor %q was refused: %s", what, s.ActorID, res.Code)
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

// Attend is Play for the people at the terminal while somebody else runs the
// steps, the bots and the actors who are not here: submitted is called after
// every choice. Whoever puts off a choice is asked again after everybody else at
// the terminal has had a turn. It returns when a person quits or ctx is done; to interrupt a
// question, also close the terminal's input.
func Attend(ctx context.Context, e *engine.Engine, seats []Seat, term *Terminal, submitted func()) error {
	seats = slices.DeleteFunc(slices.Clone(seats), func(s Seat) bool { return s.Driver != DriverCLI })
	woken := make([]atomic.Uint64, len(seats)) // step of the last wake
	news := make(chan struct{}, 1)
	for i, s := range seats {
		wakes, cancel := e.Subscribe(s.ActorID, true)
		go func() {
			defer cancel()
			for {
				select {
				case w := <-wakes:
					woken[i].Store(w.Step)
					select {
					case news <- struct{}{}:
					default:
					}
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	passed := map[string]bool{} // who has nothing to add to what they last saw
	later := map[string]bool{}  // which players put off their choice
	for ctx.Err() == nil {
		absent, err := e.Absent()
		if err != nil {
			return err
		}
		next, waiting := -1, false
		for i, s := range current(e, seats) {
			if passed[s.ActorID] && woken[i].Load() > term.shown[s.ActorID] {
				delete(passed, s.ActorID)
				delete(later, s.ActorID)
			}
			seats[i] = s
			if !slices.Contains(absent, s.ActorID) || passed[s.ActorID] {
				continue
			}
			if later[s.ActorID] {
				waiting = true
				continue
			}
			if s.Role != roleDM { // players before referees
				next = i
				break
			}
			if next < 0 {
				next = i
			}
		}
		if next < 0 && waiting { // a new round, for referees too: no wake may ever come
			clear(later)
			for _, s := range seats {
				if s.Role == roleDM {
					delete(passed, s.ActorID)
				}
			}
			continue
		}
		if next < 0 {
			select {
			case <-news:
			case <-ctx.Done():
			}
			continue
		}
		s := seats[next]
		if err := term.turn(e, s); err != nil {
			return err
		}
		if s.Role == roleDM || term.stuck {
			passed[s.ActorID] = true
		}
		later[s.ActorID] = term.later
		submitted()
	}
	return ctx.Err()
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
		res, err := e.Control(abi.ControlInput{Kind: "disconnect", ActorID: s.ActorID, Payload: map[string]abi.Value{"driver": abi.Str(s.Driver)}})
		if err := refused("disconnect", s, res, err); err != nil {
			return err
		}
	}
	return nil
}
