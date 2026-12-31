// Package studio serves a browser-based director's view of a run: what happened, what
// each actor could see of it and why it acted, step by step, from a save file that it
// only reads. It knows nothing of any particular game.
//
// Whoever can reach the server sees everything, hidden roles and private thoughts
// included. A lens narrows the view to what one actor could see; it does not guard
// the rest from the person at the browser.
package studio

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Zbot21/AGE/pkg/archive"
)

//go:embed web
var assets embed.FS

// Options configures a Server.
type Options struct {
	Save    string // path of the save file
	Compare string // path of a fork of it to compare with, or empty
	// CacheBudgetBytes bounds the memory that rebuilt states may take; see
	// archive.Options. Two save files share it.
	CacheBudgetBytes int64
	Follow           bool // the run is still going on: tell the browser of new steps
	// DMURL and DMToken are the address of the run's own HTTP API and the bearer token
	// of a dm. Without both nobody can intervene. The token is never sent to a browser.
	DMURL, DMToken string
	ViewportsDir   string // of <cartridge>/hints.js and <cartridge>/viewport.js, or empty
	Addr           string // the address served, to tell requests to other names apart; empty means loopback
}

// Server serves one save file, and perhaps a fork of it.
type Server struct {
	opts      Options
	runs      [2]*run // the save file, and the fork or nil
	viewports *os.Root
	host      string // of Addr
	exposed   bool   // Addr is not a loopback address

	comparing sync.Mutex // guards the next
	compared  *alignment
}

// run is an open save file.
type run struct {
	*archive.Reader
	views views
}

const defaultCacheBudget = 512 << 20

// New opens the save files.
func New(opts Options) (s *Server, err error) {
	if (opts.DMURL == "") != (opts.DMToken == "") {
		return nil, errors.New("studio: dm controls need both a URL and a token")
	}
	if opts.DMURL != "" {
		u, err := url.Parse(opts.DMURL)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("studio: the dm URL must be like http://127.0.0.1:8080")
		}
		opts.DMURL = strings.TrimRight(opts.DMURL, "/")
	}
	if opts.CacheBudgetBytes <= 0 {
		opts.CacheBudgetBytes = defaultCacheBudget
	}
	s = &Server{opts: opts}
	opened := s
	defer func() {
		if err != nil {
			opened.Close()
		}
	}()
	if opts.Addr != "" {
		if s.host, _, err = net.SplitHostPort(opts.Addr); err != nil {
			return nil, fmt.Errorf("studio: %w", err)
		}
		ip, err := netip.ParseAddr(s.host)
		s.exposed = s.host != "localhost" && (err != nil || !ip.IsLoopback())
	}
	saves, budget := []string{opts.Save}, opts.CacheBudgetBytes
	if opts.Compare != "" {
		saves, budget = append(saves, opts.Compare), budget/2
	}
	for i, path := range saves {
		r, err := archive.Open(path, archive.Options{CacheBudgetBytes: budget})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		s.runs[i] = &run{Reader: r}
	}
	if opts.Compare != "" { // the page needs it first of all, and it tells if there is nothing to compare
		if _, err := s.align(); err != nil {
			return nil, fmt.Errorf("%s: %w", opts.Compare, err)
		}
	}
	if opts.ViewportsDir != "" {
		if s.viewports, err = os.OpenRoot(opts.ViewportsDir); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Close closes the save files.
func (s *Server) Close() error {
	var errs []error
	for _, r := range s.runs {
		if r != nil {
			errs = append(errs, r.Close())
		}
	}
	if s.viewports != nil {
		errs = append(errs, s.viewports.Close())
	}
	return errors.Join(errs...)
}

// Exposed reports whether other machines may be able to reach the server.
func (s *Server) Exposed() bool { return s.exposed }

// Handler serves the API and the page that uses it.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	get := func(path string, f func(*http.Request) (any, error)) {
		mux.HandleFunc("GET /api/studio/"+path, func(w http.ResponseWriter, r *http.Request) {
			v, err := f(r)
			reply(w, v, err)
		})
	}
	get("meta", s.meta)
	get("timeline/buckets", s.buckets)
	get("events", s.events)
	get("frame", s.frame)
	get("causal", s.causal)
	get("compare", s.compare)
	mux.HandleFunc("GET /api/studio/live/stream", s.stream)
	mux.HandleFunc("GET /api/studio/sandbox/{name}", s.sandbox)
	mux.HandleFunc("GET /api/studio/sandbox.js", s.sandboxScript)
	mux.HandleFunc("POST /api/studio/dm/control", s.dmControl)
	mux.HandleFunc("POST /api/studio/dm/action", s.dmAction)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { reply(w, nil, notFound("there is nothing at this path")) })
	web, err := fs.Sub(assets, "web")
	if err != nil {
		panic(err) // the directory is embedded
	}
	files := http.FileServerFS(web)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; "+
			"frame-src "+source(r, "/api/studio/sandbox/")+"; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
	guard := http.NewCrossOriginProtection()
	inner := guard.Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !s.known(r.Host) {
			reply(w, nil, &failure{http.StatusForbidden, "unknown_host", "open Studio by the address it was started with"})
			return
		}
		if strings.HasPrefix(r.URL.Path, viewportsPath) { // before the mux would tidy up the path
			s.viewport(w, r)
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// known tells whether a request was meant for this server. A page of another site can
// make a browser send requests here under a name of its own that it lets point to this
// machine, and could then read the answers.
func (s *Server) known(hostport string) bool {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.Trim(hostport, "[]")
	}
	if strings.ContainsFunc(port, func(c rune) bool { return c < '0' || c > '9' }) {
		return false
	}
	if host == "localhost" || host == s.host && host != "" {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == ""
	}
	// Whoever opens Studio to a network may call the machine by the names that such a
	// network gives out, which are none that a site of the internet can have.
	if !s.exposed || host == "" || strings.ContainsFunc(host, func(c rune) bool {
		return c != '.' && c != '-' && c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z')
	}) {
		return false
	}
	return !strings.Contains(host, ".") || slices.ContainsFunc([]string{".local", ".lan", ".internal", ".home.arpa"}, func(end string) bool {
		return strings.HasSuffix(strings.ToLower(host), end)
	})
}

// source names a path of this server in a Content-Security-Policy. That has no way to
// write an IPv6 address, so there it is all of the server.
func source(r *http.Request, path string) string {
	if strings.Contains(r.Host, "[") {
		return "'self'"
	}
	return "http://" + r.Host + path
}

// ---- answers ----

// failure is an error with an answer of its own.
type failure struct {
	status        int
	Code, Message string
}

func (f *failure) Error() string { return f.Message }

func badRequest(format string, a ...any) error {
	return &failure{http.StatusBadRequest, "bad_request", fmt.Sprintf(format, a...)}
}

func notFound(format string, a ...any) error {
	return &failure{http.StatusNotFound, "not_found", fmt.Sprintf(format, a...)}
}

func reply(w http.ResponseWriter, v any, err error) {
	status := http.StatusOK
	if err != nil {
		var f *failure
		switch {
		case errors.As(err, &f):
		case errors.Is(err, archive.ErrNoActor):
			f = &failure{http.StatusNotFound, "no_such_actor", err.Error()}
		case errors.Is(err, archive.ErrNoEvent):
			f = &failure{http.StatusNotFound, "no_such_event", err.Error()}
		case errors.Is(err, archive.ErrVersion):
			f = &failure{http.StatusConflict, "other_version", err.Error()}
		default:
			f = &failure{http.StatusInternalServerError, "internal", err.Error()}
		}
		status, v = f.status, map[string]string{"error": f.Code, "message": f.Message}
	}
	body, err := json.Marshal(v)
	if err != nil {
		status, body = http.StatusInternalServerError, []byte(`{"error":"internal","message":"the answer cannot be encoded"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(body)
}

// ---- parameters ----

// query reads the parameters of a request and keeps the first mistake.
type query struct {
	url.Values
	err error
}

func newQuery(r *http.Request) *query {
	v, err := url.ParseQuery(r.URL.RawQuery)
	q := &query{Values: v}
	if err != nil {
		q.err = badRequest("the query cannot be parsed")
	}
	return q
}

func (q *query) wrong(format string, a ...any) {
	if q.err == nil {
		q.err = badRequest(format, a...)
	}
}

// step reads a number of a step.
func (q *query) step(name string, def uint64) uint64 {
	s := q.Get(name)
	if s == "" {
		return def
	}
	n, err := strconv.ParseUint(s, 10, 63)
	if err != nil {
		q.wrong("%s must be a whole number, 0 or more", name)
	}
	return n
}

func (q *query) int(name string, def, least, most int) int {
	s := q.Get(name)
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < least {
		q.wrong("%s must be a whole number, %d or more", name, least)
	}
	return min(n, most)
}

func (q *query) oneOf(name string, choices ...string) string {
	s := q.Get(name)
	if s == "" {
		return choices[0]
	}
	if !slices.Contains(choices, s) {
		q.wrong("%s must be one of %s", name, strings.Join(choices, ", "))
	}
	return s
}

func (q *query) flag(name string) bool { return q.oneOf(name, "0", "1") == "1" }

func (q *query) list(name string) []string {
	if s := q.Get(name); s != "" {
		return strings.Split(s, ",")
	}
	return nil
}

// lens reads whose eyes to look through: an actor's, or "" for the raw world.
func (q *query) lens() string {
	s := q.Get("lens")
	id, isActor := strings.CutPrefix(s, "actor:")
	if isActor && id != "" {
		return id
	}
	if s != "" && s != "raw" {
		q.wrong("lens must be raw or actor:<id>")
	}
	return ""
}

// run reads which of two compared runs is meant.
func (s *Server) run(q *query) *run {
	if q.oneOf("run", "base", "fork") == "fork" {
		if s.runs[1] != nil {
			return s.runs[1]
		}
		q.wrong("there is no fork to look at: Studio was started without --compare")
	}
	return s.runs[0]
}

const never = math.MaxInt64 // a step after any other

// ---- live ----

const (
	watchEvery = 250 * time.Millisecond
	heartbeat  = 15 * time.Second
)

// stream tells of new steps. Each look at the save file is over at once, so that the
// run can always tidy up its -wal.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	if !s.opts.Follow {
		reply(w, nil, notFound("Studio was started without --follow"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	out := http.NewResponseController(w)
	say := func(format string, a ...any) bool {
		out.SetWriteDeadline(time.Now().Add(heartbeat))
		_, err := fmt.Fprintf(w, format, a...)
		return err == nil && out.Flush() == nil
	}
	look, beat := time.NewTicker(watchEvery), time.NewTicker(heartbeat)
	defer look.Stop()
	defer beat.Stop()
	told, trouble := int64(-1), ""
	ok := true
	for ok {
		step, time, salience, err := s.runs[0].news(told)
		switch {
		case err != nil && err.Error() != trouble: // it may pass
			trouble = err.Error()
			text, _ := json.Marshal(map[string]string{"message": trouble})
			ok = say("event: trouble\ndata: %s\n\n", text)
		case err == nil && int64(step) > told:
			trouble, told = "", int64(step)
			ok = say("event: tick\ndata: {\"latest_step\":%d,\"latest_time\":%d,\"max_salience\":%d}\n\n", step, time, salience)
		}
		select {
		case <-look.C:
		case <-beat.C:
			ok = ok && say(": still here\n\n")
		case <-r.Context().Done():
			return
		}
	}
}

// news returns the last step and the highest salience of the steps after one.
func (r *run) news(after int64) (step, time uint64, salience int64, err error) {
	if err := r.Refresh(); err != nil {
		return 0, 0, 0, err
	}
	last, err := r.LastStep()
	if err != nil || int64(last.Step) <= after {
		return last.Step, last.Time, 0, err
	}
	b, err := r.TimelineBuckets(uint64(after+1), last.Step, 1)
	if len(b) > 0 {
		salience = b[0].MaxSalience
	}
	return last.Step, last.Time, salience, err
}
