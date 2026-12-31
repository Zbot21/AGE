// Package mcp lets models play over the Model Context Protocol (2026-07-28 and
// the versions before it that the official SDK still speaks). The verbs of a
// cartridge become tools and the lens of an actor becomes resources. Who a
// client is follows from its bearer token, or from the seat bound to stdio, and
// never from anything it says.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/transport/host"
)

const (
	keepAlive    = 15 * time.Second
	maxBody      = 1 << 20
	instructions = `You are one actor of a turn-based simulation. Each tool except the reading ones is an action. Give every action a new request_id and, as basis_step, the step of the state you decided on. A call blocks until the action is settled and returns your new state, what you saw happen (chronicle) and what you may do next (affordances). If status is pending, others are still deciding: call wait_for_turn with the step you know.`
)

// Options configures a Server.
type Options struct {
	// DynamicEnums puts the legal choices of the moment into the tool schemas and
	// announces every change. It costs clients their prompt cache.
	DynamicEnums bool
}

// Server has one MCP server for each remote actor of a host.
type Server struct {
	h    *host.Host
	opts Options

	mu    sync.Mutex
	seats map[string]*seat // by actor, made when first needed

	compiling sync.Mutex
	verbs     map[string][]abi.VerbSpec // by role
	tools     map[string][]*sdk.Tool    // by role, without live choices
}

// seat is the MCP server of one actor.
type seat struct {
	s        *Server
	actor    string
	srv      *sdk.Server
	gone     <-chan struct{} // closed when the actor loses its access
	stdio    bool            // the client stays when the actor is retired
	channels bool            // the cartridge has channels to read

	mu   sync.Mutex
	role string
	have map[string]*sdk.Tool // compiled from verbs, as last given to srv
}

// New compiles the tools of every actor of h. It fails if a verb of the
// cartridge cannot be a tool.
func New(h *host.Host, opts Options) (*Server, error) {
	s := &Server{h: h, opts: opts, seats: map[string]*seat{}, verbs: map[string][]abi.VerbSpec{}, tools: map[string][]*sdk.Tool{}}
	for _, id := range h.Actors() {
		if _, err := s.seat(context.Background(), id); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// seat returns the seat of an actor who has access now.
func (s *Server) seat(ctx context.Context, actorID string) (*seat, error) {
	gone, err := s.h.Gone(ctx, actorID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.seats[actorID]; t != nil && (t.gone == gone || t.stdio) {
		return t, nil
	}
	name, version := s.h.Name()
	rules, _ := s.h.Rules()
	t := &seat{s: s, actor: actorID, gone: gone, stdio: s.h.Stdio(actorID), channels: s.h.HasChannels(), have: map[string]*sdk.Tool{}}
	t.srv = sdk.NewServer(&sdk.Implementation{Name: "age-" + name, Version: version}, &sdk.ServerOptions{
		Instructions: instructions,
		PageSize:     10_000,
		SetCacheable: func(_ context.Context, _ sdk.Request, c *sdk.Cacheable) { *c = private },
	})
	t.srv.AddTool(waitTool(), t.wait)
	if t.channels {
		t.srv.AddTool(channelTool(), t.readChannel)
	}
	t.resources(rules != "")
	t.srv.AddReceivingMiddleware(t.intercept)
	if err := t.sync(); err != nil {
		return nil, err
	}
	s.seats[actorID] = t
	go t.follow()
	return t, nil
}

// private marks results that belong to one actor and to one moment.
var private = sdk.Cacheable{CacheScope: "private"}

// Handler serves Streamable HTTP to actors with a bearer token. It keeps no
// sessions: every request stands for itself.
func (s *Server) Handler() http.Handler {
	return s.h.Authenticate(sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		t, err := s.seat(r.Context(), host.ActorOf(r.Context()))
		if err != nil {
			return nil
		}
		return t.srv
	}, &sdk.StreamableHTTPOptions{Stateless: true, PropagateRequestCancellation: true, StreamKeepAlive: keepAlive, MaxRequestBodyBytes: maxBody}))
}

// ServeStdio serves one actor over a pair of streams until the client closes in
// or ctx is done.
func (s *Server) ServeStdio(ctx context.Context, actorID string, in io.ReadCloser, out io.WriteCloser) error {
	t, err := s.seat(ctx, actorID)
	if err != nil {
		return fmt.Errorf("mcp: actor %q: %w", actorID, err)
	}
	err = t.srv.Run(ctx, &sdk.IOTransport{Reader: in, Writer: out})
	if errors.Is(err, io.EOF) || ctx.Err() != nil {
		return nil
	}
	return err
}

// ---- tools ----

// compiled returns the verbs of a role and their tools, always the same ones.
func (s *Server) compiled(role string) ([]abi.VerbSpec, []*sdk.Tool, error) {
	s.compiling.Lock()
	defer s.compiling.Unlock()
	if tools, ok := s.tools[role]; ok {
		return s.verbs[role], tools, nil
	}
	verbs, err := s.h.Verbs(role)
	if err != nil {
		return nil, nil, err
	}
	tools := make([]*sdk.Tool, len(verbs))
	for i, v := range verbs {
		if tools[i], err = compileVerb(v, s.h.RequireRationale(), nil); err != nil {
			return nil, nil, err
		}
	}
	s.verbs[role], s.tools[role] = verbs, tools
	return verbs, tools, nil
}

// sync gives the seat the tools of its actor's role, and with DynamicEnums the
// choices of the moment. Tools that stay the same are not touched, because the
// SDK announces a new list whenever one is.
func (t *seat) sync() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	role := t.s.h.Role(t.actor)
	if role == t.role && !t.s.opts.DynamicEnums {
		return nil
	}
	verbs, tools, err := t.s.compiled(role)
	if err != nil {
		return err
	}
	if t.s.opts.DynamicEnums {
		now, err := t.s.h.Affordances(t.actor)
		if err != nil {
			return err
		}
		tools = slices.Clone(tools)
		for i, v := range verbs {
			if n := slices.IndexFunc(now, func(a abi.Affordance) bool { return a.Verb == v.Name }); n >= 0 {
				if tools[i], err = compileVerb(v, t.s.h.RequireRationale(), now[n].DynamicEnums); err != nil {
					return err
				}
			}
		}
	}
	keep := map[string]bool{}
	for i, tool := range tools {
		keep[tool.Name] = true
		if old := t.have[tool.Name]; old == nil || !reflect.DeepEqual(old, tool) {
			t.srv.AddTool(tool, t.act(verbs[i]))
			t.have[tool.Name] = tool
		}
	}
	for name := range t.have {
		if !keep[name] {
			t.srv.RemoveTools(name)
			delete(t.have, name)
		}
	}
	t.role = role
	return nil
}

// follow keeps the tools up to date while no client asks, so that clients who
// listen for changes hear of them. It obeys the scoped wakes: nothing happens at
// steps that do not concern the actor.
func (t *seat) follow() {
	wakes, cancel := t.s.h.Subscribe(t.actor)
	defer cancel()
	gone := t.gone
	if t.stdio { // the client may still see its actor come back
		gone = t.s.h.Done()
	}
	for {
		select {
		case <-wakes:
			t.sync() // the next request of the client reports an error
		case <-gone:
			t.s.mu.Lock()
			if t.s.seats[t.actor] == t {
				delete(t.s.seats, t.actor)
			}
			t.s.mu.Unlock()
			return
		}
	}
}

func text(v any) *sdk.CallToolResult {
	b, ok := v.([]byte)
	if !ok {
		var err error
		if b, err = json.Marshal(v); err != nil {
			return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: `{"error":"internal","message":"the response could not be encoded"}`}}}
		}
	}
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(b)}}}
}

// failed reports a refusal together with what the actor could do instead.
func (t *seat) failed(err error) (*sdk.CallToolResult, error) {
	var known *host.Error
	if !errors.As(err, &known) {
		known = &host.Error{Code: "internal", Message: "the request could not be processed"}
	}
	now, _ := t.s.h.Affordances(t.actor)
	res := text(struct {
		*host.Error
		Affordances []abi.Affordance `json:"affordances"`
	}{known, append([]abi.Affordance{}, now...)})
	res.IsError = true
	return res, nil
}

func (t *seat) answered(a *host.Answer, err error) (*sdk.CallToolResult, error) {
	if err != nil {
		return t.failed(err)
	}
	res := text(a)
	res.IsError = a.Refused()
	return res, nil
}

func malformed(format string, a ...any) error {
	return &host.Error{HTTPStatus: http.StatusBadRequest, Code: "malformed_request", Message: fmt.Sprintf(format, a...)}
}

// arguments reads the arguments of a call into the given places and returns the
// rest. A place is a *string, or a **uint64 that stays nil when absent.
func arguments(raw json.RawMessage, into map[string]any) (map[string]json.RawMessage, error) {
	args := map[string]json.RawMessage{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, malformed("the arguments must be an object")
		}
	}
	for name, place := range into {
		if v, ok := args[name]; ok {
			if err := json.Unmarshal(v, place); err != nil {
				return nil, malformed("%s has the wrong type or is out of range", name)
			}
		}
		delete(args, name)
	}
	return args, nil
}

// only is arguments for a tool that takes no others. What a client says about who
// it is counts for nothing, as in act.
func only(raw json.RawMessage, into map[string]any) error {
	rest, err := arguments(raw, into)
	for name := range rest {
		if !slices.Contains(serverSet, name) {
			return malformed("unknown argument %q", name)
		}
	}
	return err
}

func (t *seat) act(verb abi.VerbSpec) sdk.ToolHandler {
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		a, basis := host.Action{Verb: verb.Name, Args: map[string]abi.Value{}}, (*uint64)(nil)
		rest, err := arguments(req.Params.Arguments, map[string]any{argRequestID: &a.RequestID, argBasisStep: &basis, argRationale: &a.Rationale})
		if err != nil {
			return t.failed(err)
		}
		if basis == nil {
			return t.failed(malformed("%s is required", argBasisStep))
		}
		a.BasisStep = *basis
		for name, raw := range rest {
			if slices.Contains(serverSet, name) && !slices.ContainsFunc(verb.Params, func(p abi.ParamSpec) bool { return p.Name == name }) {
				continue
			}
			var v abi.Value
			if err := json.Unmarshal(raw, &v); err != nil {
				return t.failed(malformed("%s: numbers must be whole and fit in 64 bits, and values may not nest too deeply", name))
			}
			a.Args[name] = v
		}
		return t.answered(t.s.h.Act(ctx, t.actor, a))
	}
}

func (t *seat) wait(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	var since *uint64
	if err := only(req.Params.Arguments, map[string]any{"since_step": &since}); err != nil {
		return t.failed(err)
	}
	return t.answered(t.s.h.Wait(ctx, t.actor, since))
}

func (t *seat) readChannel(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	var id string
	var after, limit *uint64
	if err := only(req.Params.Arguments, map[string]any{"channel_id": &id, "after_seq": &after, "limit": &limit}); err != nil {
		return t.failed(err)
	}
	body, err := t.s.h.Channel(ctx, t.actor, id, value(after), value(limit))
	if err != nil {
		return t.failed(err)
	}
	return text(body), nil
}

func value(n *uint64) uint64 {
	if n == nil {
		return 0
	}
	return *n
}

// ---- resources ----

func (t *seat) resources(rules bool) {
	const asJSON = "application/json"
	add := func(uri, name, mime, description string) {
		t.srv.AddResource(&sdk.Resource{URI: uri, Name: name, MIMEType: mime, Description: description}, t.read)
	}
	add(host.URIState, "state", asJSON, "What you see of the world now, with what you may do (affordances).")
	add(host.URIChronicle, "chronicle", asJSON, "The first events you saw.")
	if rules {
		add(host.URIRules, "rules", "text/markdown", "The rulebook.")
	}
	t.srv.AddResourceTemplate(&sdk.ResourceTemplate{URITemplate: host.URIChronicle + "{?since_seq}", Name: "chronicle_since", MIMEType: asJSON,
		Description: "The events you saw after your sequence number since_seq, oldest first."}, t.read)
	if t.channels {
		t.srv.AddResourceTemplate(&sdk.ResourceTemplate{URITemplate: host.URIChannel + "{channel_id}{?after_seq,limit}", Name: "channel", MIMEType: asJSON,
			Description: "Messages of a channel that you may read, after after_seq, oldest first, at most limit (50 by default, 200 at most)."}, t.read)
	}
}

// intercept answers reads itself, because the SDK matches the query of a
// template only in the order it was written, and brings the tools up to date
// before they are listed or called.
func (t *seat) intercept(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		if !t.stdio {
			if now, err := t.s.h.Gone(ctx, t.actor); err != nil || now != t.gone { // the seat is another's
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "the actor no longer has access"}
			}
		}
		switch method {
		case "resources/read":
			if r, ok := req.(*sdk.ReadResourceRequest); ok {
				return t.read(ctx, r)
			}
		case "tools/list", "tools/call":
			if err := t.sync(); err != nil {
				return nil, rpcError(err)
			}
		}
		return next(ctx, method, req)
	}
}

func rpcError(err error) error {
	var known *host.Error
	if !errors.As(err, &known) {
		return &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "the request could not be processed"}
	}
	code := int64(jsonrpc.CodeInternalError)
	if known.HTTPStatus < 500 {
		code = jsonrpc.CodeInvalidParams
	}
	return &jsonrpc.Error{Code: code, Message: known.Error()}
}

func (t *seat) read(ctx context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
	base, channel, query, ok := parseURI(req.Params.URI)
	if !ok {
		return nil, sdk.ResourceNotFoundError(req.Params.URI)
	}
	number := func(name string) (n uint64) {
		if s := query.Get(name); s != "" && ok {
			var err error
			n, err = strconv.ParseUint(s, 10, 64)
			ok = err == nil
		}
		return n
	}
	mime, body, err := "application/json", []byte(nil), error(nil)
	switch base {
	case host.URIState:
		var v abi.StateSnapshot
		if v, err = t.s.h.State(ctx, t.actor); err == nil {
			body, err = json.Marshal(v)
		}
	case host.URIChronicle:
		since := number("since_seq")
		if ok {
			body, err = t.s.h.Chronicle(ctx, t.actor, since)
		}
	case host.URIChannel:
		after, limit := number("after_seq"), number("limit")
		if !t.channels {
			return nil, sdk.ResourceNotFoundError(req.Params.URI)
		}
		if ok {
			body, err = t.s.h.Channel(ctx, t.actor, channel, after, limit)
		}
	case host.URIRules:
		var rules string
		rules, err = t.s.h.Rules()
		mime, body = "text/markdown", []byte(rules)
	default:
		return nil, sdk.ResourceNotFoundError(req.Params.URI)
	}
	if !ok {
		err = malformed("since_seq, after_seq and limit must be whole numbers")
	}
	if err != nil {
		return nil, rpcError(err)
	}
	return &sdk.ReadResourceResult{Cacheable: private, Contents: []*sdk.ResourceContents{{URI: req.Params.URI, MIMEType: mime, Text: string(body)}}}, nil
}

// parseURI splits a resource name into its base and query. The base of a channel
// is host.URIChannel, and its ID comes back unescaped.
func parseURI(uri string) (base, channel string, query url.Values, ok bool) {
	base, raw, _ := strings.Cut(uri, "?")
	query, err := url.ParseQuery(raw)
	if err != nil {
		return "", "", nil, false
	}
	if id, isChannel := strings.CutPrefix(base, host.URIChannel); isChannel {
		if channel, err = url.PathUnescape(id); err != nil {
			return "", "", nil, false
		}
		base = host.URIChannel
	}
	return base, channel, query, true
}
