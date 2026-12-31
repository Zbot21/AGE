// Package transport_test plays through the network transports the way real
// clients do, over sockets.
package transport_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/host"
	httpapi "github.com/Zbot21/AGE/pkg/transport/http"
	"github.com/Zbot21/AGE/pkg/transport/mcp"
)

const (
	monbattle = "../../cartridges/monbattle"
	parley    = "../runtime/starlark/testdata/parley"
)

type (
	obj   = map[string]abi.Value
	args  = map[string]any
	reply = playtest.Reply
)

// rig is a run served over both transports. The token of an actor is
// "token-<id>" and its model "model-of-<id>".
type rig struct {
	t               *testing.T
	e               *engine.Engine
	b               *store.SQLite
	h               *host.Host
	mcpURL, httpURL string
	log             *syncBuffer
	runErr          error
	stopped         chan struct{} // the pump has returned
	cancel          context.CancelFunc
	n               int
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type setup struct {
	cart    engine.Cartridge
	actors  []abi.ActorRecord
	bots    map[string]string // everybody else is remote
	host    host.Options
	mcp     mcp.Options
	views   bool // --record-views
	stopped bool // do not run steps
}

func load(t *testing.T, dir string, config obj) engine.Cartridge {
	t.Helper()
	c, err := starlark.LoadDir(dir, config)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func serve(t *testing.T, s setup) *rig {
	t.Helper()
	b, err := store.CreateSQLite(filepath.Join(t.TempDir(), "run.db"), store.Meta{WorldSeed: 7}, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(b, s.cart, s.actors, engine.Options{CheckpointEvery: 5, RecordViews: s.views})
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, e: e, b: b, log: &syncBuffer{}, stopped: make(chan struct{})}
	s.host.Bots, s.host.Log = s.bots, r.log
	if s.host.ActionTimeout == 0 {
		s.host.ActionTimeout = 20 * time.Second
	}
	for _, a := range s.actors {
		if _, bot := s.bots[a.ActorID]; !bot {
			s.host.Remotes = append(s.host.Remotes, host.Remote{ActorID: a.ActorID, Token: "token-" + a.ActorID, ModelID: "model-of-" + a.ActorID})
		}
	}
	if r.h, err = host.New(e, s.host); err != nil {
		t.Fatal(err)
	}
	m, err := mcp.New(r.h, s.mcp)
	if err != nil {
		t.Fatal(err)
	}
	ms, hs := httptest.NewServer(m.Handler()), httptest.NewServer(httpapi.Handler(r.h))
	r.mcpURL, r.httpURL = ms.URL, hs.URL
	var ctx context.Context
	ctx, r.cancel = context.WithCancel(context.Background())
	go func() {
		defer close(r.stopped)
		if !s.stopped {
			_, r.runErr = r.h.Run(ctx)
		}
	}()
	t.Cleanup(func() {
		r.h.Close()
		r.cancel()
		<-r.stopped
		http.DefaultTransport.(*http.Transport).CloseIdleConnections()
		ms.CloseClientConnections()
		hs.CloseClientConnections()
		ms.Close()
		hs.Close()
		e.Close()
		b.Close()
	})
	return r
}

func (r *rig) mcp(actor string) *playtest.MCP {
	r.t.Helper()
	return playtest.Connect(r.t, playtest.Streamable(r.mcpURL, "token-"+actor), false)
}

func (r *rig) http(actor string) *playtest.HTTP {
	return &playtest.HTTP{T: r.t, URL: r.httpURL, Token: "token-" + actor}
}

// inputs is the log after the rows that seat the actors.
func (r *rig) inputs() []store.InputRow {
	r.t.Helper()
	rows, err := r.b.InputsAfter(uint64(len(r.e.Actors())), 100_000)
	if err != nil {
		r.t.Fatal(err)
	}
	return rows
}

func (r *rig) input(actor, request string) (found store.InputRow) {
	r.t.Helper()
	n := 0
	for _, row := range r.inputs() {
		if row.ActorID == actor && row.RequestID == request {
			found = row
			n++
		}
	}
	if n != 1 {
		r.t.Fatalf("request %s of %s is in the log %d times", request, actor, n)
	}
	return found
}

func (r *rig) verify() {
	r.t.Helper()
	if err := r.e.Flush(); err != nil {
		r.t.Fatal(err)
	}
	if _, err := engine.Verify(r.b, starlark.Load, engine.VerifyOptions{StarlarkVersion: starlark.Version}); err != nil {
		r.t.Error(err)
	}
}

func (r *rig) want(got reply, status string) reply {
	r.t.Helper()
	if got.Status != status {
		r.t.Fatalf("got %s %s %s %s, want %s\n%s", got.Status, got.Code, got.Error, got.Message, status, got.Raw)
	}
	return got
}

func (r *rig) refused(got reply, code string) reply {
	r.t.Helper()
	if got.Code != code && got.Error != code {
		r.t.Fatalf("got %s %s %s, want %s\n%s", got.Status, got.Code, got.Error, code, got.Raw)
	}
	return got
}

func mon(species string, hp int64) abi.Value {
	return abi.Map(obj{"species": abi.Str(species), "hp": abi.Int(hp)})
}

// duel is a match with known teams, long enough for a test: mon_1 to mon_3 are
// p1's and mon_4 to mon_6 p2's.
func duel(t *testing.T) engine.Cartridge {
	return load(t, monbattle, obj{"teams": abi.Map(obj{
		"p1": abi.List(mon("tidefin", 72), mon("emberling", 60), mon("galewing", 58)),
		"p2": abi.List(mon("thornback", 80), mon("cragmaw", 83), mon("voltkit", 53)),
	})})
}

var trainers = []abi.ActorRecord{{ActorID: "p1", Role: "player"}, {ActorID: "p2", Role: "player"}, {ActorID: "ref", Role: "dm"}, {ActorID: "eve", Role: "spectator"}}

func jsonOf(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func lacks(t *testing.T, what, text string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if strings.Contains(text, s) {
			t.Errorf("%s has %q:\n%s", what, s, text)
		}
	}
}

func has(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	for _, s := range parts {
		if !strings.Contains(text, s) {
			t.Errorf("%s has no %q:\n%s", what, s, text)
		}
	}
}

// serveHost is a host without transports or steps.
func serveHost(t *testing.T, cart engine.Cartridge, actors []abi.ActorRecord) *host.Host {
	t.Helper()
	e, err := engine.New(store.NewMem(store.Meta{}), cart, actors, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h, err := host.New(e, host.Options{Remotes: []host.Remote{{ActorID: actors[0].ActorID}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h
}
