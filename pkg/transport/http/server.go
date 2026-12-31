// Package http offers a run as an HTTP/JSON API with server-sent events, for
// people's clients, referees and spectators. The bearer token of a request says
// which actor is asking; nothing else does.
package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/transport/host"
)

const (
	maxBody   = 1 << 20
	heartbeat = 15 * time.Second
)

type api struct{ h *host.Host }

// Handler serves the API of a host.
func Handler(h *host.Host) http.Handler {
	a, mux := api{h}, http.NewServeMux()
	mux.HandleFunc("GET /v1/view/state", a.state)
	mux.HandleFunc("GET /v1/view/chronicle", a.chronicle)
	mux.HandleFunc("GET /v1/cartridge/rules", a.rules)
	mux.HandleFunc("POST /v1/actions", a.action)
	mux.HandleFunc("POST /v1/controls", a.control)
	mux.HandleFunc("GET /v1/events", a.events)
	return h.Authenticate(mux)
}

func fail(w http.ResponseWriter, err error) {
	var known *host.Error
	if !errors.As(err, &known) {
		known = &host.Error{HTTPStatus: http.StatusInternalServerError, Code: "internal", Message: "the request could not be processed"}
	}
	host.WriteJSON(w, known.HTTPStatus, known)
}

func malformed(message string) error {
	return &host.Error{HTTPStatus: http.StatusBadRequest, Code: "malformed_request", Message: message}
}

func send(w http.ResponseWriter, v any, err error) {
	if err != nil {
		fail(w, err)
		return
	}
	host.WriteJSON(w, http.StatusOK, v)
}

func (a api) state(w http.ResponseWriter, r *http.Request) {
	v, err := a.h.State(r.Context(), host.ActorOf(r.Context()))
	send(w, v, err)
}

func (a api) chronicle(w http.ResponseWriter, r *http.Request) {
	since := uint64(0)
	if s := r.URL.Query().Get("since_seq"); s != "" {
		var err error
		if since, err = strconv.ParseUint(s, 10, 64); err != nil {
			fail(w, malformed("since_seq must be a whole number"))
			return
		}
	}
	body, err := a.h.Chronicle(r.Context(), host.ActorOf(r.Context()), since)
	send(w, json.RawMessage(body), err)
}

func (a api) rules(w http.ResponseWriter, _ *http.Request) {
	rules, err := a.h.Rules()
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Write([]byte(rules))
}

// body decodes a JSON object. Members it does not know are ignored, among them
// any claim about who the caller is.
func body(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	err := dec.Decode(v)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		fail(w, &host.Error{HTTPStatus: http.StatusRequestEntityTooLarge, Code: "too_large", Message: "the body may have 1 MiB at most"})
	case err != nil || dec.More():
		fail(w, malformed("the body must be one JSON object with members of the documented types; numbers must be whole"))
	default:
		return true
	}
	return false
}

func (a api) action(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RequestID string               `json:"request_id"`
		BasisStep *uint64              `json:"basis_step"`
		Verb      string               `json:"verb"`
		Args      map[string]abi.Value `json:"args"`
		Rationale string               `json:"rationale"`
	}
	if !body(w, r, &in) {
		return
	}
	if in.BasisStep == nil {
		fail(w, malformed("basis_step is required"))
		return
	}
	out, err := a.h.Act(r.Context(), host.ActorOf(r.Context()), host.Action{RequestID: in.RequestID, BasisStep: *in.BasisStep, Verb: in.Verb, Args: in.Args, Rationale: in.Rationale})
	send(w, out, err)
}

func (a api) control(w http.ResponseWriter, r *http.Request) {
	actor := host.ActorOf(r.Context())
	if a.h.Role(actor) != host.RoleDM { // whatever the body says
		_, err := a.h.Control(r.Context(), actor, abi.ControlInput{})
		fail(w, err)
		return
	}
	var in struct {
		ControlID string               `json:"control_id"`
		Kind      string               `json:"kind"`
		Payload   map[string]abi.Value `json:"payload"`
	}
	if !body(w, r, &in) {
		return
	}
	out, err := a.h.Control(r.Context(), actor, abi.ControlInput{ControlID: in.ControlID, Kind: in.Kind, Payload: in.Payload})
	send(w, out, err)
}

// events streams the wakes of the actor: at each step that concerns it, and at
// no other. The stream says nothing about steps that pass in silence, not even
// by its timing, because heartbeats follow the clock alone. It closes after
// telling that the run has ended, which everybody may know.
func (a api) events(w http.ResponseWriter, r *http.Request) {
	gone, err := a.h.Gone(r.Context(), host.ActorOf(r.Context()))
	if err != nil {
		fail(w, err)
		return
	}
	wakes, cancel := a.h.Subscribe(host.ActorOf(r.Context()))
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	out := http.NewResponseController(w)
	say := func(format string, args ...any) bool {
		out.SetWriteDeadline(time.Now().Add(heartbeat))
		_, err := fmt.Fprintf(w, format, args...)
		return err == nil && out.Flush() == nil
	}
	beat := time.NewTicker(heartbeat)
	defer beat.Stop()
	wake := func(k engine.Wake) bool {
		return say("event: wake\ndata: {\"step\":%d,\"time\":%d,\"awaited\":%t}\n\n", k.Step, k.Time, k.Awaited)
	}
	ok := say(": listening\n\n")
	for ok {
		select {
		case k := <-wakes:
			ok = wake(k)
		case <-a.h.Ended():
			select {
			case k := <-wakes: // of the last step
				ok = wake(k)
			default:
			}
			if ok {
				say("event: ended\ndata: {}\n\n")
			}
			return
		case <-beat.C:
			ok = say(": still here\n\n")
		case <-r.Context().Done():
			return
		case <-gone: // the actor was retired, or the host closed
			return
		}
	}
}
