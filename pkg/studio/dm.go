package studio

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
)

// The run's own HTTP API answers an action once it is settled, or after its
// --action-timeout.
const dmPatience = 5 * time.Minute

var dmClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Controls that a dm may send.
var dmControls = []string{"force_advance_step", "advance"}

func (s *Server) dmControl(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ControlID string               `json:"control_id"`
		Kind      string               `json:"kind"`
		Payload   map[string]abi.Value `json:"payload,omitempty"`
	}
	if !s.dmBody(w, r, &in) {
		return
	}
	if !slices.Contains(dmControls, in.Kind) {
		reply(w, nil, badRequest("kind must be force_advance_step or advance"))
		return
	}
	if in.ControlID == "" {
		in.ControlID = "studio-" + rand.Text()
	}
	s.forward(w, r, "/v1/controls", in)
}

func (s *Server) dmAction(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RequestID string               `json:"request_id"`
		BasisStep *uint64              `json:"basis_step"`
		Verb      string               `json:"verb"`
		Args      map[string]abi.Value `json:"args"`
		Rationale string               `json:"rationale,omitempty"`
	}
	if !s.dmBody(w, r, &in) {
		return
	}
	if in.Verb == "" {
		reply(w, nil, badRequest("verb is required"))
		return
	}
	if in.RequestID == "" {
		in.RequestID = "studio-" + rand.Text()
	}
	if in.BasisStep == nil {
		last, err := s.runs[0].LastStep()
		if err != nil {
			reply(w, nil, err)
			return
		}
		in.BasisStep = &last.Step
	}
	if in.Args == nil {
		in.Args = map[string]abi.Value{}
	}
	s.forward(w, r, "/v1/actions", in)
}

// dmBody reads the body of a request to intervene. A page of another site cannot send
// one: the type of the body makes the browser ask first, and Handler refuses other
// origins.
func (s *Server) dmBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if s.opts.DMToken == "" {
		reply(w, nil, &failure{http.StatusForbidden, "dm_disabled", "Studio was started without --dm-http and --dm-token"})
		return false
	}
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/json" {
		reply(w, nil, &failure{http.StatusUnsupportedMediaType, "bad_request", "the body must be application/json"})
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil || dec.More() {
		reply(w, nil, badRequest("the body must be one JSON object of the documented form; numbers must be whole"))
		return false
	}
	return true
}

// forward sends a request on to the run with the dm's token. Only how it went comes
// back: the rest of the answer is the dm's view of the world.
func (s *Server) forward(w http.ResponseWriter, r *http.Request, path string, body any) {
	unreachable := func(why string) {
		reply(w, nil, &failure{http.StatusBadGateway, "dm_unreachable", "the run at --dm-http " + why})
	}
	text, err := json.Marshal(body)
	if err != nil {
		reply(w, nil, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), dmPatience)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.opts.DMURL+path, bytes.NewReader(text))
	if err != nil {
		reply(w, nil, errors.New("the request to --dm-http cannot be made"))
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.opts.DMToken)
	res, err := dmClient.Do(req)
	if err != nil {
		unreachable("does not answer")
		return
	}
	defer res.Body.Close()
	var out struct {
		Status    string `json:"status,omitempty"`
		RequestID string `json:"request_id,omitempty"`
		Code      string `json:"code,omitempty"`
		Error     string `json:"error,omitempty"`
		Message   string `json:"message,omitempty"`
		Step      uint64 `json:"resolved_step,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 256<<20)).Decode(&out); err != nil || res.StatusCode < 200 || res.StatusCode >= 300 && res.StatusCode < 400 {
		unreachable("gave an answer that is not one of the AGE HTTP API")
		return
	}
	if res.StatusCode >= 400 {
		reply(w, nil, &failure{res.StatusCode, s.hush(out.Error), s.hush(out.Message)})
		return
	}
	for _, text := range []*string{&out.Status, &out.RequestID, &out.Code, &out.Error, &out.Message} {
		*text = s.hush(*text)
	}
	reply(w, out, nil)
}

// hush keeps the token from the browser even if the other side repeats it.
func (s *Server) hush(text string) string {
	return strings.ReplaceAll(text, s.opts.DMToken, "***")
}
