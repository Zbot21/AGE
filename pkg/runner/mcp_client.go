package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/host"
)

// MCPToolReply is the decoded result of calling an AGE MCP tool.
type MCPToolReply struct {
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
	IsError     bool               `json:"-"`
}

// MCPClient communicates strictly over AGE's public Streamable HTTP MCP server
// using a seat's bearer token. It never imports pkg/engine internals.
type MCPClient struct {
	session   *sdk.ClientSession
	transport *http.Transport

	toolsMu     sync.Mutex
	cachedTools []*sdk.Tool
}

type bearerRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (b bearerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	if b.token != "" {
		clone.Header.Set("Authorization", "Bearer "+b.token)
	}
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

// ConnectMCP opens a Streamable HTTP MCP client session for one seat.
func ConnectMCP(ctx context.Context, endpoint, token string) (*MCPClient, error) {
	// Connections of its own, so that Close can end them all. net/http sometimes dials
	// one more than it needs, and a server that shuts down waits for a connection that
	// has not sent anything yet.
	c := &MCPClient{transport: http.DefaultTransport.(*http.Transport).Clone()}
	transport := &sdk.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: &http.Client{Transport: bearerRoundTripper{token: token, base: c.transport}},
		MaxRetries: -1,
	}
	opts := &sdk.ClientOptions{
		ToolListChangedHandler: func(context.Context, *sdk.ToolListChangedRequest) {
			c.toolsMu.Lock()
			c.cachedTools = nil
			c.toolsMu.Unlock()
		},
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "age-runner", Version: "0.3.6"}, opts)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		c.transport.CloseIdleConnections()
		return nil, fmt.Errorf("mcp connect %s: %w", endpoint, err)
	}
	c.session = session
	return c, nil
}

// Close closes the underlying MCP client session and its connections.
func (c *MCPClient) Close() error {
	if c == nil || c.session == nil {
		return nil
	}
	defer c.transport.CloseIdleConnections()
	return c.session.Close()
}

// ListTools fetches the seat's MCP tools (caching until tools/list_changed).
func (c *MCPClient) ListTools(ctx context.Context) ([]*sdk.Tool, error) {
	c.toolsMu.Lock()
	if c.cachedTools != nil {
		out := c.cachedTools
		c.toolsMu.Unlock()
		return out, nil
	}
	c.toolsMu.Unlock()

	res, err := c.session.ListTools(ctx, nil)
	if err != nil {
		return nil, err
	}
	c.toolsMu.Lock()
	c.cachedTools = res.Tools
	c.toolsMu.Unlock()
	return res.Tools, nil
}

// InvalidateTools clears the cached tool list (e.g. after a role change).
func (c *MCPClient) InvalidateTools() {
	c.toolsMu.Lock()
	c.cachedTools = nil
	c.toolsMu.Unlock()
}

// ReadResource reads a text resource from the AGE MCP server.
func (c *MCPClient) ReadResource(ctx context.Context, uri string) (string, error) {
	res, err := c.session.ReadResource(ctx, &sdk.ReadResourceParams{URI: uri})
	if err != nil {
		return "", err
	}
	if len(res.Contents) == 0 {
		return "", fmt.Errorf("mcp resource %s returned empty contents", uri)
	}
	return res.Contents[0].Text, nil
}

// ReadState reads age://view/state and returns both parsed snapshot and raw canonical JSON.
func (c *MCPClient) ReadState(ctx context.Context) (abi.StateSnapshot, []byte, error) {
	text, err := c.ReadResource(ctx, host.URIState)
	if err != nil {
		return abi.StateSnapshot{}, nil, err
	}
	var snap abi.StateSnapshot
	if err := json.Unmarshal([]byte(text), &snap); err != nil {
		return abi.StateSnapshot{}, nil, fmt.Errorf("decode state snapshot: %w", err)
	}
	return snap, []byte(text), nil
}

// ReadRules reads age://cartridge/rules. If the cartridge has no rulebook, returns "".
func (c *MCPClient) ReadRules(ctx context.Context) (string, error) {
	text, err := c.ReadResource(ctx, host.URIRules)
	if err != nil {
		if strings.Contains(err.Error(), "not_found") || strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "-32002") {
			return "", nil
		}
		return "", err
	}
	return text, nil
}

type chronicleResp struct {
	Events       []store.ActorEvent `json:"events"`
	NextSinceSeq uint64             `json:"next_since_seq"`
	More         bool               `json:"more"`
}

// ReadChronicle reads age://view/chronicle?since_seq=<sinceSeq>.
func (c *MCPClient) ReadChronicle(ctx context.Context, sinceSeq uint64) ([]store.ActorEvent, uint64, bool, error) {
	uri := fmt.Sprintf("%s?since_seq=%d", host.URIChronicle, sinceSeq)
	text, err := c.ReadResource(ctx, uri)
	if err != nil {
		return nil, sinceSeq, false, err
	}
	var resp chronicleResp
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		return nil, sinceSeq, false, fmt.Errorf("decode chronicle: %w", err)
	}
	return resp.Events, resp.NextSinceSeq, resp.More, nil
}

// CallTool invokes an MCP tool on the AGE server and decodes its JSON response.
func (c *MCPClient) CallTool(ctx context.Context, name string, args map[string]any) (MCPToolReply, error) {
	res, err := c.session.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return MCPToolReply{IsError: true, Error: err.Error(), Raw: err.Error()}, err
	}
	var raw string
	for _, content := range res.Content {
		if tc, ok := content.(*sdk.TextContent); ok {
			raw += tc.Text
		}
	}
	reply := MCPToolReply{Raw: raw, IsError: res.IsError}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &reply)
	}
	return reply, nil
}
