// Package playtest has clients for testing the network transports. They use
// nothing but the wire: an MCP client from the official SDK, and plain HTTP.
package playtest

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

// Reply is any answer of an action, control or wait, or a refusal.
type Reply struct {
	Status      string             `json:"status"`
	RequestID   string             `json:"request_id"`
	Code        string             `json:"code"`
	Error       string             `json:"error"`
	Message     string             `json:"message"`
	Step        uint64             `json:"resolved_step"`
	State       abi.StateSnapshot  `json:"state"`
	Affordances []abi.Affordance   `json:"affordances"`
	Chronicle   []store.ActorEvent `json:"chronicle"`
	Raw         string             `json:"-"`
	Failed      bool               `json:"-"` // MCP: isError
	HTTP        int                `json:"-"` // HTTP: status code
}

// Can returns the choices a verb offers now, or nil if it is not offered.
func (r Reply) Can(verb string) map[string][]string { return Can(r.Affordances, verb) }

// Can finds a verb among affordances.
func Can(as []abi.Affordance, verb string) map[string][]string {
	i := slices.IndexFunc(as, func(a abi.Affordance) bool { return a.Verb == verb })
	if i < 0 {
		return nil
	}
	if as[i].DynamicEnums == nil {
		return map[string][]string{}
	}
	return as[i].DynamicEnums
}

func decode(t testing.TB, raw string) Reply {
	t.Helper()
	r := Reply{Raw: raw}
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Errorf("not JSON: %v\n%s", err, raw)
	}
	return r
}

// Actor plays over some transport.
type Actor interface {
	State() abi.StateSnapshot
	Act(id string, basis uint64, verb string, args map[string]any) Reply
}

// ---- MCP ----

// MCP is a connected MCP client.
type MCP struct {
	T       testing.TB
	S       *sdk.ClientSession
	Changes chan struct{} // tools/list_changed notifications
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.token != "" {
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Streamable is the client side of Streamable HTTP with a bearer token.
func Streamable(url, token string) sdk.Transport {
	return &sdk.StreamableClientTransport{Endpoint: url, HTTPClient: &http.Client{Transport: bearer{token}}, MaxRetries: -1}
}

// Connect opens an MCP session. listen asks for notifications of tool changes.
func Connect(t testing.TB, transport sdk.Transport, listen bool) *MCP {
	t.Helper()
	c := &MCP{T: t, Changes: make(chan struct{}, 100)}
	opts := &sdk.ClientOptions{}
	if listen {
		opts.ToolListChangedHandler = func(context.Context, *sdk.ToolListChangedRequest) { c.Changes <- struct{}{} }
	}
	s, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, opts).Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.S = s
	t.Cleanup(func() { s.Close() })
	return c
}

// Call calls a tool and decodes the text of its result.
func (c *MCP) Call(tool string, args map[string]any) Reply {
	c.T.Helper()
	res, err := c.S.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return Reply{Failed: true, Error: err.Error(), Raw: err.Error()}
	}
	if len(res.Content) != 1 {
		c.T.Errorf("%s returned %d contents", tool, len(res.Content))
		return Reply{}
	}
	r := decode(c.T, res.Content[0].(*sdk.TextContent).Text)
	r.Failed = res.IsError
	return r
}

// Act calls the tool of a verb.
func (c *MCP) Act(id string, basis uint64, verb string, args map[string]any) Reply {
	c.T.Helper()
	all := map[string]any{"request_id": id, "basis_step": basis}
	for k, v := range args {
		all[k] = v
	}
	return c.Call(verb, all)
}

// Read reads a resource, or returns the error.
func (c *MCP) Read(uri string) (string, error) {
	res, err := c.S.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: uri})
	if err != nil {
		return "", err
	}
	if len(res.Contents) != 1 || res.CacheScope != "private" {
		return "", fmt.Errorf("%s: %+v", uri, res)
	}
	return res.Contents[0].Text, nil
}

// MustRead is Read without an error.
func (c *MCP) MustRead(uri string) string {
	c.T.Helper()
	s, err := c.Read(uri)
	if err != nil {
		c.T.Errorf("%s: %v", uri, err)
	}
	return s
}

// State reads the actor's view.
func (c *MCP) State() (v abi.StateSnapshot) {
	c.T.Helper()
	if err := json.Unmarshal([]byte(c.MustRead("age://view/state")), &v); err != nil {
		c.T.Error(err)
	}
	return v
}

// Tools returns the tool list as JSON, and the tools by name.
func (c *MCP) Tools() (string, map[string]*sdk.Tool) {
	c.T.Helper()
	res, err := c.S.ListTools(context.Background(), nil)
	if err != nil {
		c.T.Fatal(err)
	}
	b, _ := json.Marshal(res.Tools)
	out := map[string]*sdk.Tool{}
	for _, tool := range res.Tools {
		out[tool.Name] = tool
	}
	return string(b), out
}

// ---- HTTP ----

// HTTP is a client of the JSON API.
type HTTP struct {
	T     testing.TB
	URL   string
	Token string
}

// Do sends a request with an optional JSON body.
func (c *HTTP) Do(method, path string, body any) (int, string) {
	c.T.Helper()
	res := c.open(context.Background(), method, path, body)
	if res == nil {
		return 0, ""
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		c.T.Errorf("%s %s: %v", method, path, err)
	}
	return res.StatusCode, string(b)
}

func (c *HTTP) open(ctx context.Context, method, path string, body any) *http.Response {
	c.T.Helper()
	var in io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		in = strings.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		in = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, in)
	if err != nil {
		c.T.Error(err)
		return nil
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.T.Errorf("%s %s: %v", method, path, err)
		return nil
	}
	return res
}

// Post sends a request with a body and decodes the answer.
func (c *HTTP) Post(path string, body any) Reply {
	c.T.Helper()
	code, raw := c.Do("POST", path, body)
	r := decode(c.T, raw)
	r.HTTP = code
	return r
}

// Act submits an action.
func (c *HTTP) Act(id string, basis uint64, verb string, args map[string]any) Reply {
	c.T.Helper()
	return c.Post("/v1/actions", map[string]any{"request_id": id, "basis_step": basis, "verb": verb, "args": args})
}

// State reads the actor's view.
func (c *HTTP) State() (v abi.StateSnapshot) {
	c.T.Helper()
	code, raw := c.Do("GET", "/v1/view/state", nil)
	if err := json.Unmarshal([]byte(raw), &v); err != nil || code != 200 {
		c.T.Errorf("state: %d %v", code, err)
	}
	return v
}

// Events opens the event stream and returns its data lines. The stream is known
// to be open when Events returns.
func (c *HTTP) Events() <-chan string {
	c.T.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c.T.Cleanup(cancel)
	res := c.open(ctx, "GET", "/v1/events", nil)
	out := make(chan string, 1000)
	if res == nil || res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		c.T.Fatalf("no event stream: %+v", res)
	}
	lines := bufio.NewScanner(res.Body)
	if !lines.Scan() || !strings.HasPrefix(lines.Text(), ":") {
		c.T.Fatalf("the stream starts with %q", lines.Text())
	}
	go func() {
		defer res.Body.Close()
		defer close(out)
		for lines.Scan() {
			if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
				out <- data
			}
		}
	}()
	return out
}

// Quiet returns what arrives on ch within a short time.
func Quiet[T any](ch <-chan T) (got []T) {
	for {
		select {
		case v, ok := <-ch:
			if !ok {
				return got
			}
			got = append(got, v)
		case <-time.After(150 * time.Millisecond):
			return got
		}
	}
}
