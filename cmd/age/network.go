package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/transport/cli"
	"github.com/Zbot21/AGE/pkg/transport/host"
	httpapi "github.com/Zbot21/AGE/pkg/transport/http"
	"github.com/Zbot21/AGE/pkg/transport/mcp"
)

const (
	headerTimeout = 10 * time.Second
	closeTimeout  = 2 * time.Second // for answers under way when the servers stop
)

// network is how run and resume let actors in from outside the process.
type network struct {
	mcpAddr, httpAddr string
	actionTimeout     time.Duration
	dynamicEnums      bool
	requireRationale  bool
	recordViews       bool

	stdio     string // the actor bound to mcp-stdio
	listeners map[string]net.Listener
	host      *host.Host // nil if everybody is at the terminal or a bot
	mcp       *mcp.Server
	servers   []*http.Server

	ctx     context.Context // done when the operator or a client ends the run
	cancel  context.CancelFunc
	failed  chan error    // a server stopped by itself
	left    chan struct{} // the stdio client is gone
	waiting bool          // clients may still want to see how it ended
}

func networkFlags(fs *flag.FlagSet) *network {
	n := &network{}
	fs.StringVar(&n.mcpAddr, "mcp-http", "", "")
	fs.StringVar(&n.httpAddr, "http", "", "")
	fs.DurationVar(&n.actionTimeout, "action-timeout", host.DefaultActionTimeout, "")
	fs.BoolVar(&n.dynamicEnums, "mcp-dynamic-enums", false, "")
	fs.BoolVar(&n.requireRationale, "require-rationale", false, "")
	fs.BoolVar(&n.recordViews, "record-views", false, "")
	return n
}

// check finds mistakes in how the seats and the flags go together.
func (n *network) check(seats []cli.Seat) error {
	if n.actionTimeout <= 0 {
		return usagef("--action-timeout must be positive")
	}
	n.stdio = ""
	tokens := map[string]string{}
	terminal := ""
	for _, s := range seats {
		switch s.Driver {
		case cli.DriverStdio:
			if n.stdio != "" {
				return usagef("only one actor can use mcp-stdio, not both %s and %s; give them tokens and use --mcp-http", n.stdio, s.ActorID)
			}
			n.stdio = s.ActorID
		case cli.DriverCLI:
			terminal = s.ActorID
		case cli.DriverToken:
			if other := tokens[s.Token]; other != "" {
				return usagef("actors %s and %s have the same token", other, s.ActorID)
			}
			tokens[s.Token] = s.ActorID
			if n.mcpAddr == "" && n.httpAddr == "" {
				return usagef("actor %s has a token, but neither --mcp-http nor --http says where to use it", s.ActorID)
			}
		}
	}
	if n.stdio != "" && terminal != "" {
		return usagef("mcp-stdio of actor %s needs the standard input that actor %s uses as cli", n.stdio, terminal)
	}
	return nil
}

func (n *network) listen() error {
	n.listeners = map[string]net.Listener{}
	for what, addr := range map[string]string{"MCP": n.mcpAddr, "HTTP": n.httpAddr} {
		if addr == "" {
			continue
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			n.close()
			return err
		}
		n.listeners[what] = ln
	}
	return nil
}

func (n *network) close() {
	for _, ln := range n.listeners {
		ln.Close()
	}
}

// open prepares to serve the seats that act from outside, if there are any. It
// fails if the cartridge cannot be offered over MCP.
func (n *network) open(e *engine.Engine, seats []cli.Seat, errOut io.Writer) (err error) {
	opts := host.Options{ActionTimeout: n.actionTimeout, RequireRationale: n.requireRationale, Bots: map[string]string{}, Log: errOut}
	for _, s := range seats {
		if s.Remote() {
			opts.Remotes = append(opts.Remotes, host.Remote{ActorID: s.ActorID, Token: s.Token, ModelID: s.Model})
		} else {
			opts.Bots[s.ActorID], _ = strings.CutPrefix(s.Driver, cli.DriverBot)
		}
		if s.Driver == cli.DriverCLI {
			opts.Bots[s.ActorID] = ""
		}
	}
	if len(n.listeners) > 0 {
		opts.OnToken = func(c host.Credential) {
			fmt.Fprintf(errOut, "token of %s, whom nobody plays yet (role %s): %s\n", c.ActorID, c.Role, c.Token)
		}
	} else if len(opts.Remotes) == 0 {
		return nil
	}
	if n.host, err = host.New(e, opts); err != nil {
		return err
	}
	if n.stdio != "" || n.mcpAddr != "" {
		if n.mcp, err = mcp.New(n.host, mcp.Options{DynamicEnums: n.dynamicEnums}); err != nil {
			n.host.Close()
			return err
		}
	}
	return nil
}

// serve plays the run with everybody at once, until it ends, a person at the
// terminal or the stdio client leaves, or the process is asked to stop. Only in
// the first case do the servers stay up; see linger.
func (n *network) serve(e *engine.Engine, seats []cli.Seat, in io.Reader, out, human io.Writer) (rep engine.StepReport, term *cli.Terminal, err error) {
	n.ctx, n.cancel = signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	n.failed, n.left = make(chan error, 2), make(chan struct{})
	for what, handler := range map[string]func() http.Handler{
		"MCP":  func() http.Handler { return n.mcp.Handler() },
		"HTTP": func() http.Handler { return httpapi.Handler(n.host) },
	} {
		ln := n.listeners[what]
		if ln == nil {
			continue
		}
		srv := &http.Server{Handler: handler(), ReadHeaderTimeout: headerTimeout, ErrorLog: log.New(io.Discard, "", 0)}
		n.servers = append(n.servers, srv)
		go func() {
			if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				n.failed <- err
			}
		}()
		fmt.Fprintf(human, "%s at http://%s\n", what, ln.Addr())
	}
	if n.stdio != "" {
		go func() {
			defer close(n.left)
			if err := n.mcp.ServeStdio(n.ctx, n.stdio, io.NopCloser(in), nopCloser{out}); err != nil {
				fmt.Fprintf(human, "mcp-stdio: %v\n", err)
			}
		}()
	}

	// The terminal reads through a pipe, so that the end of the run can end a question.
	typed, typing := io.Pipe()
	term = cli.NewTerminal(typed, human)
	term.NeedRationale = n.requireRationale
	quit := make(chan error, 1)
	play, stop := context.WithCancel(n.ctx)
	defer stop()
	attended := false
	if slices.ContainsFunc(seats, func(s cli.Seat) bool { return s.Driver == cli.DriverCLI }) {
		attended = true
		go func() {
			_, err := io.Copy(typing, in)
			typing.CloseWithError(err)
		}()
		go func() { quit <- cli.Attend(play, e, seats, term, n.host.Kick) }()
	}

	type ending struct {
		rep engine.StepReport
		err error
	}
	ended := make(chan ending, 1)
	go func() {
		rep, err := n.host.Run(play)
		ended <- ending{rep, err}
	}()
	var end *ending
	select {
	case got := <-ended:
		end = &got
	case err = <-quit:
		attended = false
	case <-n.left:
	case <-n.ctx.Done():
	case err = <-n.failed:
	}
	if end == nil || end.err != nil || end.rep.Status != abi.GateEnded {
		n.shutdown() // nobody may act any more
	}
	stop()
	typing.Close()
	if end == nil {
		got := <-ended
		end = &got
	}
	if attended {
		<-quit // the terminal is free again
	}
	switch {
	case end.err == nil: // the gate ended the run, perhaps just as somebody left
		n.waiting = n.ctx.Err() == nil
		return end.rep, term, nil
	case !errors.Is(end.err, context.Canceled):
		err = end.err
	case err == nil || errors.Is(err, context.Canceled):
		err = cli.ErrQuit
	}
	return end.rep, term, err
}

// linger lets clients look at how the run ended: over the network for one action
// timeout, over stdio until the client leaves.
func (n *network) linger(human io.Writer) {
	defer n.shutdown()
	if !n.waiting {
		return
	}
	if len(n.servers) > 0 {
		fmt.Fprintf(human, "serving the end for %s\n", n.actionTimeout)
		select {
		case <-time.After(n.actionTimeout):
		case <-n.ctx.Done():
		}
	}
	if n.stdio != "" {
		select {
		case <-n.left:
		case <-n.ctx.Done():
		}
	}
}

// shutdown ends blocked calls with what they have and stops the servers.
func (n *network) shutdown() {
	n.host.Close()
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	for _, srv := range n.servers {
		if srv.Shutdown(ctx) != nil {
			srv.Close()
		}
	}
	n.cancel()
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// shared lets several goroutines write to one stream.
type shared struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *shared) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(b)
}
