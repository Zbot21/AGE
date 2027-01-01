package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/host"
	httpapi "github.com/Zbot21/AGE/pkg/transport/http"
	"github.com/Zbot21/AGE/pkg/transport/mcp"
)

const (
	httpHeaderTimeout = 10 * time.Second
	httpCloseTimeout  = 2 * time.Second
	maxRetryAfterCap  = 30 * time.Second
)

// StuckError is returned when force_advance_step makes zero progress and on_failure.if_stuck == "abort".
type StuckError struct {
	Step    uint64
	Actors  []string
	Reasons map[string]string
}

func (e *StuckError) Error() string {
	return fmt.Sprintf("run stuck at step %d: force_advance_step made no progress (blocking actors: %s)", e.Step, strings.Join(e.Actors, ", "))
}

// RunOptions configures Orchestrator execution.
type RunOptions struct {
	KeepWorkDirs bool
	Log          io.Writer
	Out          io.Writer
}

// RunResult summarizes why an orchestrated run stopped.
type RunResult struct {
	Ended             bool
	Paused            bool
	PauseReason       string
	EndReason         string
	StuckActors       []string
	Step              uint64
	Time              uint64
	StateHash         string
	EventsHash        string
	TotalCostMicroUSD int64
}

// Orchestrator drives a multi-seat AGE run from a WorldConfig strictly over
// AGE's public --mcp-http server with per-seat bearer tokens.
type Orchestrator struct {
	cfg         *WorldConfig
	e           *engine.Engine
	opts        RunOptions
	launchNonce string

	logMu sync.Mutex
	logW  io.Writer

	host      *host.Host
	mcpSrv    *mcp.Server
	mcpURL    string
	httpURL   string
	servers   []*http.Server
	listeners []net.Listener

	runners    map[string]Runner
	semaphores map[string]chan struct{}

	// Seat lifecycle management (protected by seatsMu).
	seatsMu     sync.Mutex
	seatCancels map[string]context.CancelFunc
	seatConfigs map[string]resolvedSeat
	seatWG      sync.WaitGroup

	// Coordinated failure barrier state (protected by barrierMu).
	// A failure stands for as long as the seat faces the same prompt and has not
	// acted since, so TimeDelta==0 DM edits (which increment Step without advancing
	// players' PromptStep) never accidentally erase a failed player's barrier state.
	barrierMu    sync.Mutex
	failedSeats  map[string]seatFailure
	barrierCheck chan struct{}

	// Stop limits & pause state.
	costMicroUSD atomic.Int64
	pauseMu      sync.Mutex
	pauseReason  string
	stuckActors  []string
	stuckErr     error
	runCancel    context.CancelFunc
}

// maxForced is how many forced steps in a row may leave every failed seat as it was.
// Another actor's edits can take a few; more means that the cartridge never settles them.
const maxForced = 10

type seatFailure struct {
	promptStep uint64
	lastAction uint64 // the seat's LastActionStep when it was asked
	reason     string
	forced     int // steps forced since that did not settle it
}

func (f seatFailure) stands(st host.SeatTurnStatus) bool {
	return f.promptStep == st.PromptStep && f.lastAction == st.LastActionStep
}

type resolvedSeat struct {
	actorID     string
	role        string
	seatCfg     SeatConfig
	backendName string
	runner      Runner
	kind        string
	model       string
	canonicalID string
}

// NewOrchestrator constructs an Orchestrator for an already-initialized or resumed Engine.
func NewOrchestrator(e *engine.Engine, cfg *WorldConfig, opts RunOptions) (*Orchestrator, error) {
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	if opts.Out == nil {
		opts.Out = opts.Log
	}
	var nonceBytes [8]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return nil, fmt.Errorf("generate launch nonce: %w", err)
	}
	o := &Orchestrator{
		cfg:          cfg,
		e:            e,
		opts:         opts,
		launchNonce:  hex.EncodeToString(nonceBytes[:]),
		logW:         opts.Log,
		runners:      map[string]Runner{},
		semaphores:   map[string]chan struct{}{},
		seatCancels:  map[string]context.CancelFunc{},
		seatConfigs:  map[string]resolvedSeat{},
		failedSeats:  map[string]seatFailure{},
		barrierCheck: make(chan struct{}, 1),
	}

	// Instantiate only backends actually referenced by seats or new_actors,
	// so unused providers (e.g. under --override-player-runners) are never initialized.
	usedBackends := map[string]bool{}
	for _, s := range cfg.Seats {
		if s.Backend != "external" && !strings.HasPrefix(s.Backend, "bot:") {
			usedBackends[s.Backend] = true
		}
	}
	for _, s := range cfg.NewActors {
		if s.Backend != "external" && !strings.HasPrefix(s.Backend, "bot:") {
			usedBackends[s.Backend] = true
		}
	}
	factoryOpts := FactoryOptions{KeepWorkDirs: opts.KeepWorkDirs, Log: opts.Log}
	for name := range usedBackends {
		bcfg := cfg.Backends[name]
		r, err := NewRunner(name, bcfg, factoryOpts)
		if err != nil {
			o.closeRunners()
			return nil, err
		}
		o.runners[name] = r
		if bcfg.MaxConcurrent > 0 {
			o.semaphores[name] = make(chan struct{}, bcfg.MaxConcurrent)
		}
	}
	return o, nil
}

func (o *Orchestrator) closeRunners() {
	for _, r := range o.runners {
		_ = r.Close()
	}
}

func (o *Orchestrator) logf(format string, a ...any) {
	o.logMu.Lock()
	defer o.logMu.Unlock()
	fmt.Fprintf(o.logW, format+"\n", a...)
}

// MCPURL returns the live Streamable HTTP MCP endpoint URL once started.
func (o *Orchestrator) MCPURL() string { return o.mcpURL }

// HTTPURL returns the live HTTP/SSE endpoint URL if configured.
func (o *Orchestrator) HTTPURL() string { return o.httpURL }

// LaunchNonce returns the launch-unique 8-byte hex nonce for this run.
func (o *Orchestrator) LaunchNonce() string { return o.launchNonce }

// resolvePolicy applies seats[actor_id] -> new_actors[role] -> new_actors["default"] -> external.
func (o *Orchestrator) resolvePolicy(a abi.ActorRecord) (SeatConfig, string) {
	if s, ok := o.cfg.Seats[a.ActorID]; ok {
		if s.Role != "" && s.Role != a.Role {
			o.logf("warning: seat %q specifies role %q in YAML, honoring save role %q", a.ActorID, s.Role, a.Role)
		}
		s.Role = a.Role
		return s, "seats"
	}
	if s, ok := o.cfg.NewActors[a.Role]; ok {
		s.Role = a.Role
		return s, "new_actors." + a.Role
	}
	if s, ok := o.cfg.NewActors["default"]; ok {
		s.Role = a.Role
		return s, "new_actors.default"
	}
	return SeatConfig{
		Role:        a.Role,
		Backend:     "external",
		ActWhen:     "manual",
		TurnTimeout: Duration(DefaultTurnTimeout),
	}, "default-external"
}

func (o *Orchestrator) onAssign(a abi.ActorRecord) host.SeatAssignment {
	sc, _ := o.resolvePolicy(a)
	if botName, ok := strings.CutPrefix(sc.Backend, "bot:"); ok {
		o.seatsMu.Lock()
		o.seatConfigs[a.ActorID] = resolvedSeat{
			actorID:     a.ActorID,
			role:        a.Role,
			seatCfg:     sc,
			kind:        "bot",
			model:       sc.Backend,
			canonicalID: sc.Backend,
		}
		o.seatsMu.Unlock()
		return host.SeatAssignment{Kind: host.AssignBot, Bot: botName, ModelID: sc.Backend}
	}
	if sc.Backend == "external" {
		o.seatsMu.Lock()
		o.seatConfigs[a.ActorID] = resolvedSeat{
			actorID: a.ActorID,
			role:    a.Role,
			seatCfg: sc,
			kind:    "external",
		}
		o.seatsMu.Unlock()
		return host.SeatAssignment{Kind: host.AssignExternal}
	}

	r := o.runners[sc.Backend]
	canonical := sc.Model
	kind := sc.Backend
	if r != nil {
		canonical = r.CanonicalModelID(sc.Model)
		kind = r.Kind()
	}
	o.seatsMu.Lock()
	o.seatConfigs[a.ActorID] = resolvedSeat{
		actorID:     a.ActorID,
		role:        a.Role,
		seatCfg:     sc,
		backendName: sc.Backend,
		runner:      r,
		kind:        kind,
		model:       sc.Model,
		canonicalID: canonical,
	}
	o.seatsMu.Unlock()
	return host.SeatAssignment{
		Kind:    host.AssignRemote,
		ModelID: canonical,
	}
}

func (o *Orchestrator) onSeated(runCtx context.Context, s host.AssignedSeat) {
	o.seatsMu.Lock()
	rs := o.seatConfigs[s.Actor.ActorID]
	o.seatsMu.Unlock()

	paramsBytes, _ := json.Marshal(rs.seatCfg.Params)
	if len(paramsBytes) == 0 || string(paramsBytes) == "null" {
		paramsBytes = []byte("{}")
	}
	memMode := "notebook"
	if rs.runner != nil {
		memMode = rs.runner.MemoryMode()
	} else if rs.kind == "bot" || rs.kind == "external" {
		memMode = "none"
	}
	_ = o.host.RecordRunnerSeat(store.RunnerSeatRow{
		FromStep:       o.host.LastStep().Step,
		ActorID:        s.Actor.ActorID,
		RunnerKind:     rs.kind,
		RequestedModel: rs.canonicalID,
		ParamsJSON:     string(paramsBytes),
		MemoryMode:     memMode,
		PromptVersion:  o.cfg.Prompt.Version,
	})

	if s.Assignment.Kind == host.AssignExternal {
		o.logf("token of %s (role %s): %s", s.Actor.ActorID, s.Actor.Role, s.Token)
		if rs.seatCfg.ActWhen == "manual" && rs.seatCfg.TurnTimeout.Duration() > 0 {
			o.logf("warning: external seat %q has turn_timeout=%s with act_when=manual; set act_when: awaited to enforce turn_timeout on an external player", rs.actorID, rs.seatCfg.TurnTimeout.Duration())
		}
		if rs.seatCfg.ActWhen != "manual" && rs.seatCfg.TurnTimeout.Duration() > 0 {
			seatCtx, cancel := context.WithCancel(runCtx)
			o.seatsMu.Lock()
			if prev := o.seatCancels[s.Actor.ActorID]; prev != nil {
				prev()
			}
			o.seatCancels[s.Actor.ActorID] = cancel
			o.seatsMu.Unlock()
			o.seatWG.Add(1)
			go func() {
				defer o.seatWG.Done()
				defer cancel()
				o.runExternalTimeoutLoop(seatCtx, rs)
			}()
		}
		return
	}
	if s.Assignment.Kind != host.AssignRemote || rs.runner == nil {
		return
	}
	if o.cfg.Stop.MaxCostUSD > 0 && EstimateCostMicroUSD(o.cfg.Pricing, rs.model, rs.canonicalID, 1, 0, 0, 0) == nil {
		o.logf("warning: stop.max_cost_usd is set, but seat %q (model %q) has no pricing entry and will not count toward the budget", rs.actorID, rs.model)
	}
	if rs.seatCfg.ActWhen == "manual" {
		return
	}

	seatCtx, cancel := context.WithCancel(runCtx)
	o.seatsMu.Lock()
	if prev := o.seatCancels[s.Actor.ActorID]; prev != nil {
		prev()
	}
	o.seatCancels[s.Actor.ActorID] = cancel
	o.seatsMu.Unlock()

	o.seatWG.Add(1)
	go func() {
		defer o.seatWG.Done()
		defer cancel()
		o.runSeatLoop(seatCtx, rs, s.Token)
	}()
}

func (o *Orchestrator) onRetire(actorID string) {
	o.seatsMu.Lock()
	if cancel := o.seatCancels[actorID]; cancel != nil {
		cancel()
		delete(o.seatCancels, actorID)
	}
	delete(o.seatConfigs, actorID)
	o.seatsMu.Unlock()
}

// Run starts the MCP/HTTP servers, runs the host and all seats until the game ends,
// a stop limit triggers, the run pauses/aborts on a stuck step, or ctx is canceled.
func (o *Orchestrator) Run(ctx context.Context) (RunResult, error) {
	defer o.closeRunners()

	runCtx, cancel := context.WithCancel(ctx)
	o.runCancel = cancel
	defer cancel()

	// Initialize host with unified dynamic assignment callback.
	hOpts := host.Options{
		ActionTimeout:    o.cfg.ActionTimeout.Duration(),
		RequireRationale: o.cfg.RequireRationale,
		Log:              o.opts.Log,
		OnAssign:         o.onAssign,
		OnSeated: func(s host.AssignedSeat) {
			o.onSeated(runCtx, s)
		},
		OnRetire: o.onRetire,
		ShouldStop: func() bool {
			if reason := o.checkStopLimits(); reason != "" {
				o.requestPause(reason, nil, nil)
				return true
			}
			return false
		},
	}
	h, err := host.New(o.e, hOpts)
	if err != nil {
		return RunResult{}, err
	}
	o.host = h
	defer h.Close()

	// Seed accumulated cost from existing telemetry on resume.
	if prevCost, err := h.TotalTelemetryCostMicroUSD(); err == nil {
		o.costMicroUSD.Store(prevCost)
	}

	mcpSrv, err := mcp.New(h, mcp.Options{})
	if err != nil {
		return RunResult{}, err
	}
	o.mcpSrv = mcpSrv

	// Always start Streamable HTTP MCP server so all API & harness runners
	// strictly communicate over AGE's public --mcp-http surface.
	mcpAddr := o.cfg.MCPHTTPAddr
	if mcpAddr == "" {
		mcpAddr = "127.0.0.1:0"
	}
	mcpLn, err := net.Listen("tcp", mcpAddr)
	if err != nil {
		return RunResult{}, fmt.Errorf("listen mcp_http_addr %s: %w", mcpAddr, err)
	}
	o.listeners = append(o.listeners, mcpLn)
	o.mcpURL = "http://" + mcpLn.Addr().String()
	mcpHTTP := &http.Server{
		Handler:           mcpSrv.Handler(),
		ReadHeaderTimeout: httpHeaderTimeout,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	o.servers = append(o.servers, mcpHTTP)
	srvErrCh := make(chan error, 2)
	go func() {
		if err := mcpHTTP.Serve(mcpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErrCh <- err
		}
	}()
	if o.cfg.MCPHTTPAddr != "" {
		o.logf("MCP at %s", o.mcpURL)
	}

	if o.cfg.HTTPAddr != "" {
		httpLn, err := net.Listen("tcp", o.cfg.HTTPAddr)
		if err != nil {
			o.shutdownServers()
			return RunResult{}, fmt.Errorf("listen http_addr %s: %w", o.cfg.HTTPAddr, err)
		}
		o.listeners = append(o.listeners, httpLn)
		o.httpURL = "http://" + httpLn.Addr().String()
		apiSrv := &http.Server{
			Handler:           httpapi.Handler(h),
			ReadHeaderTimeout: httpHeaderTimeout,
			ErrorLog:          log.New(io.Discard, "", 0),
		}
		o.servers = append(o.servers, apiSrv)
		go func() {
			if err := apiSrv.Serve(httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				srvErrCh <- err
			}
		}()
		o.logf("HTTP at %s", o.httpURL)
	}
	defer o.shutdownServers()

	// Check stop limits immediately (e.g. resuming a run already past max_steps).
	if reason := o.checkStopLimits(); reason != "" {
		o.requestPause(reason, nil, nil)
		last := o.e.Last()
		return RunResult{
			Paused:            true,
			PauseReason:       reason,
			Step:              last.Step,
			Time:              last.Time,
			StateHash:         last.StateHash.String(),
			EventsHash:        last.EventsHash.String(),
			TotalCostMicroUSD: o.costMicroUSD.Load(),
		}, nil
	}

	// Start coordinated failure barrier & stop-limit monitor.
	coordDone := make(chan struct{})
	go func() {
		defer close(coordDone)
		o.runCoordinator(runCtx)
	}()

	type hostEnd struct {
		rep engine.StepReport
		err error
	}
	hostDone := make(chan hostEnd, 1)
	go func() {
		rep, err := h.Run(runCtx)
		hostDone <- hostEnd{rep, err}
	}()

	var end hostEnd
	select {
	case end = <-hostDone:
	case serr := <-srvErrCh:
		cancel()
		end = <-hostDone
		end.err = errors.Join(serr, end.err)
	}

	// Stop all seats, coordinator, and servers cleanly.
	cancel()
	h.Close()
	o.seatWG.Wait()
	<-coordDone
	_ = o.e.Flush()

	last := o.e.Last()
	res := RunResult{
		Step:              last.Step,
		Time:              last.Time,
		StateHash:         last.StateHash.String(),
		EventsHash:        last.EventsHash.String(),
		TotalCostMicroUSD: o.costMicroUSD.Load(),
	}

	o.pauseMu.Lock()
	pauseReason := o.pauseReason
	stuckActors := o.stuckActors
	stuckErr := o.stuckErr
	o.pauseMu.Unlock()

	if end.err == nil && end.rep.Status == abi.GateEnded {
		res.Ended = true
		res.EndReason = end.rep.EndReason
		return res, nil
	}
	if stuckErr != nil {
		res.StuckActors = stuckActors
		return res, stuckErr
	}
	if pauseReason != "" {
		res.Paused = true
		res.PauseReason = pauseReason
		res.StuckActors = stuckActors
		return res, nil
	}
	if errors.Is(end.err, context.Canceled) && ctx.Err() != nil {
		res.Paused = true
		res.PauseReason = "interrupted"
		return res, nil
	}
	return res, end.err
}

func (o *Orchestrator) shutdownServers() {
	ctx, cancel := context.WithTimeout(context.Background(), httpCloseTimeout)
	defer cancel()
	for _, srv := range o.servers {
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
		}
	}
	for _, ln := range o.listeners {
		_ = ln.Close()
	}
}

func (o *Orchestrator) checkStopLimits() string {
	last := o.e.Last()
	if o.cfg.Stop.MaxSteps > 0 && last.Step >= o.cfg.Stop.MaxSteps {
		return fmt.Sprintf("stop.max_steps reached (%d/%d)", last.Step, o.cfg.Stop.MaxSteps)
	}
	if o.cfg.Stop.MaxTime > 0 && last.Time >= o.cfg.Stop.MaxTime {
		return fmt.Sprintf("stop.max_time reached (%d/%d)", last.Time, o.cfg.Stop.MaxTime)
	}
	if o.cfg.Stop.MaxCostUSD > 0 {
		limitMicro := int64(math.Round(o.cfg.Stop.MaxCostUSD * 1_000_000))
		if o.costMicroUSD.Load() >= limitMicro {
			return fmt.Sprintf("stop.max_cost_usd reached ($%.4f/$%.4f)", float64(o.costMicroUSD.Load())/1_000_000, o.cfg.Stop.MaxCostUSD)
		}
	}
	return ""
}

func (o *Orchestrator) requestPause(reason string, stuckActors []string, err error) {
	o.pauseMu.Lock()
	if o.pauseReason == "" && o.stuckErr == nil {
		o.pauseReason = reason
		o.stuckActors = stuckActors
		o.stuckErr = err
	}
	o.pauseMu.Unlock()
	if o.runCancel != nil {
		o.runCancel()
	}
}

// markSeatFailed records that the seat failed the turn it was asked for at st.
func (o *Orchestrator) markSeatFailed(actorID string, st host.SeatTurnStatus, reason string) {
	o.barrierMu.Lock()
	o.failedSeats[actorID] = seatFailure{promptStep: st.PromptStep, lastAction: st.LastActionStep, reason: reason}
	o.barrierMu.Unlock()
	select {
	case o.barrierCheck <- struct{}{}:
	default:
	}
}

func (o *Orchestrator) isSeatFailed(actorID string, st host.SeatTurnStatus) bool {
	o.barrierMu.Lock()
	defer o.barrierMu.Unlock()
	f, ok := o.failedSeats[actorID]
	return ok && f.stands(st)
}

func (o *Orchestrator) runCoordinator(ctx context.Context) {
	activity := o.host.Activity()
	for {
		if reason := o.checkStopLimits(); reason != "" {
			o.logf("pausing run: %s", reason)
			o.requestPause(reason, nil, nil)
			return
		}
		o.evaluateFailureBarrier(ctx)

		select {
		case <-ctx.Done():
			return
		case <-o.host.Ended():
			return
		case <-o.barrierCheck:
		case <-activity:
		}
	}
}

func (o *Orchestrator) evaluateFailureBarrier(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	o.barrierMu.Lock()
	if len(o.failedSeats) == 0 {
		o.barrierMu.Unlock()
		return
	}
	failedCopy := make(map[string]seatFailure, len(o.failedSeats))
	for k, v := range o.failedSeats {
		failedCopy[k] = v
	}
	o.barrierMu.Unlock()

	missing, err := o.host.MissingActors()
	if err != nil || len(missing) == 0 {
		return
	}

	// Exclude non-blocking DM seats from blocking the failure barrier.
	var blocking []string
	reasons := map[string]string{}
	for _, id := range missing {
		if o.host.Role(id) == host.RoleDM {
			continue
		}
		st, err := o.host.SeatStatus(id)
		if err != nil || st.Status != host.SeatMissing {
			continue
		}
		blocking = append(blocking, id)
		// Coordinated failure barrier: NEVER force while any remaining missing seat is still thinking.
		f, ok := failedCopy[id]
		if !ok || !f.stands(st) {
			return
		}
		reasons[id] = f.reason
	}
	if len(blocking) == 0 {
		return
	}

	curStep := o.host.LastStep().Step

	// Every remaining missing seat has failed for its current prompt!
	switch o.cfg.OnFailure.Then {
	case "pause":
		o.logf("pausing at step %d: all missing seats failed (%v)", curStep, reasons)
		o.requestPause(fmt.Sprintf("all missing seats failed at step %d", curStep), blocking, nil)
		return
	case "abort":
		err := &StuckError{Step: curStep, Actors: blocking, Reasons: reasons}
		o.logf("aborting at step %d: all missing seats failed (%v)", curStep, reasons)
		o.requestPause("aborted on failure", blocking, err)
		return
	}

	// Default: invoke internal orchestrator force_advance_step handle.
	controlID := fmt.Sprintf("orch-%s-s%d", o.launchNonce, curStep)
	advanced, before, after, err := o.host.ForceAdvanceStep(controlID)
	if errors.Is(err, engine.ErrEnded) {
		return
	}
	if err != nil {
		o.logf("force_advance_step at step %d failed: %v", curStep, err)
		o.requestPause("force_advance_step error", blocking, err)
		return
	}
	stuck := "force_advance_step made zero progress"
	if advanced {
		o.logf("force_advance_step advanced step %d -> %d (failed seats: %s)", before, after, strings.Join(blocking, ", "))
		// The step may have been another actor's, such as a dm edit that came in just
		// before. The failures of the seats then still stand, and the next round forces
		// again instead of asking a model that has already failed.
		if !o.countForced(blocking) {
			return
		}
		curStep, stuck = after, fmt.Sprintf("%d forced steps left the failed seats as they were", maxForced)
	}

	// Stuck-Step Guard: forcing does not help (e.g. scarred_world successor with no DefaultAction).
	var parts []string
	for _, id := range blocking {
		parts = append(parts, fmt.Sprintf("%s (%s)", id, reasons[id]))
	}
	o.logf("stuck at step %d: %s; blocking actors: %s", curStep, stuck, strings.Join(parts, ", "))
	_ = o.host.Flush()
	if o.cfg.OnFailure.IfStuck == "abort" {
		o.requestPause("stuck", blocking, &StuckError{Step: curStep, Actors: blocking, Reasons: reasons})
		return
	}
	o.requestPause(fmt.Sprintf("stuck at step %d (blocking actors: %s)", curStep, strings.Join(parts, ", ")), blocking, nil)
}

// countForced counts a forced step for each of the seats whose failure still stands
// after it, and reports whether that was the last one allowed for all of the seats.
func (o *Orchestrator) countForced(seats []string) bool {
	o.barrierMu.Lock()
	defer o.barrierMu.Unlock()
	spent := true
	for _, id := range seats {
		f := o.failedSeats[id]
		if st, err := o.host.SeatStatus(id); err != nil || !f.stands(st) {
			spent = false
			continue
		}
		f.forced++
		o.failedSeats[id] = f
		spent = spent && f.forced >= maxForced
	}
	return spent
}

func (o *Orchestrator) acquireSemaphore(ctx context.Context, backendName string) (func(), error) {
	sem := o.semaphores[backendName]
	if sem == nil {
		return func() {}, nil
	}
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// runExternalTimeoutLoop enforces an explicit turn_timeout on an external
// (human/Studio) player seat when act_when != "manual" and turn_timeout > 0.
func (o *Orchestrator) runExternalTimeoutLoop(ctx context.Context, rs resolvedSeat) {
	wakes, cancelSub := o.host.Subscribe(rs.actorID)
	defer cancelSub()

	timeout := rs.seatCfg.TurnTimeout.Duration()
	var armedPrompt uint64
	var timer *time.Timer
	var timerCh <-chan time.Time

	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
			timerCh = nil
		}
	}
	defer stopTimer()

	syncTimer := func() {
		st, err := o.host.SeatStatus(rs.actorID)
		if err != nil || st.Ended || st.Status != host.SeatMissing {
			stopTimer()
			return
		}
		if o.isSeatFailed(rs.actorID, st) {
			stopTimer()
			return
		}
		if timer == nil || armedPrompt != st.PromptStep {
			stopTimer()
			armedPrompt = st.PromptStep
			timer = time.NewTimer(timeout)
			timerCh = timer.C
		}
	}

	syncTimer()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-o.host.Ended():
			return
		case <-wakes:
			syncTimer()
		case <-poll.C:
			syncTimer()
		case <-timerCh:
			stopTimer()
			st, err := o.host.SeatStatus(rs.actorID)
			if err == nil && !st.Ended && st.Status == host.SeatMissing && st.PromptStep == armedPrompt {
				o.logf("external seat %s hit turn_timeout (%s) at step %d", rs.actorID, timeout, st.Step)
				o.markSeatFailed(rs.actorID, st, "timeout")
			}
		}
	}
}

// drainChronicle pages through all visible events after sinceSeq so long worlds
// (>1000 events) always advance cleanly to the newest cursor.
func drainChronicle(ctx context.Context, mcpClient *MCPClient, sinceSeq uint64) ([]store.ActorEvent, uint64, error) {
	var all []store.ActorEvent
	cursor := sinceSeq
	for {
		evs, nextSeq, more, err := mcpClient.ReadChronicle(ctx, cursor)
		if err != nil {
			return all, cursor, err
		}
		all = append(all, evs...)
		if nextSeq > cursor {
			cursor = nextSeq
		}
		if !more || len(evs) == 0 {
			return all, cursor, nil
		}
	}
}

func retryCap(turnTimeout time.Duration) time.Duration {
	cap := maxRetryAfterCap
	if turnTimeout > 0 && turnTimeout < cap {
		cap = turnTimeout
	}
	return cap
}

func retryWait(ctx context.Context, retryNum int, retryAfter, cap time.Duration) bool {
	delay := retryAfter
	if delay <= 0 {
		shift := min(retryNum-1, 6)
		delay = min(250*time.Millisecond<<shift, cap)
	}
	if cap > 0 && delay > cap {
		delay = cap
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (o *Orchestrator) runSeatLoop(ctx context.Context, rs resolvedSeat, token string) {
	var mcpClient *MCPClient
	maxRetries := o.cfg.OnFailure.MaxRetries()
	for attempt := 0; ; attempt++ {
		var err error
		mcpClient, err = ConnectMCP(ctx, o.mcpURL, token)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		o.logf("seat %s: MCP connect failed (attempt %d): %v", rs.actorID, attempt+1, err)
		if attempt >= maxRetries {
			if st, serr := o.host.SeatStatus(rs.actorID); serr == nil {
				o.markSeatFailed(rs.actorID, st, "mcp_connect")
			}
			return
		}
		if !retryWait(ctx, attempt+1, 0, retryCap(rs.seatCfg.TurnTimeout.Duration())) {
			return
		}
	}
	defer mcpClient.Close()

	// Initial state read attaches the actor on the host (needed for cartridges
	// like scarred_world where arrival waits for heir to connect).
	_, _, _ = mcpClient.ReadState(ctx)
	rules, _ := mcpClient.ReadRules(ctx)

	wakes, cancelSub := o.host.Subscribe(rs.actorID)
	defer cancelSub()

	var lastChronicleSeq uint64
	var lastOwnStep uint64
	// Seed chronicle cursor:
	// - act_when: on_event starts from the current end so historical events don't immediately fire.
	// - Otherwise, if the actor has a prior logged move (e.g. on resume), start from the
	//   chronicle position of its last move's basis_step so old history already seen is skipped
	//   while the outcome of its last move (e.g. fainted monster) is still delivered!
	// - A newly spawned actor with no prior moves starts from 0 (bounded by BoundChronicleEvents).
	if rs.seatCfg.ActWhen == "on_event" {
		if _, nextSeq, err := drainChronicle(ctx, mcpClient, 0); err == nil {
			lastChronicleSeq = nextSeq
		}
	} else if seq, hasLastMove, err := o.host.ResumeChronicleSeq(rs.actorID); err == nil && hasLastMove {
		lastChronicleSeq = seq
	}

	// Evaluate immediately once, then on every wake or host activity.
	trigger := make(chan struct{}, 1)
	trigger <- struct{}{}

	go func() {
		for {
			select {
			case <-wakes:
				select {
				case trigger <- struct{}{}:
				default:
				}
			case <-ctx.Done():
				return
			case <-o.host.Ended():
				select {
				case trigger <- struct{}{}:
				default:
				}
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-trigger:
		}
		if ctx.Err() != nil {
			return
		}
		if reason := o.checkStopLimits(); reason != "" {
			o.requestPause(reason, nil, nil)
			return
		}

		// Host-authoritative turn check before invoking any model or harness.
		st, err := o.host.SeatStatus(rs.actorID)
		if err != nil {
			return
		}
		if st.Ended {
			return
		}
		if st.Awaited && len(st.AllowedVerbs) == 0 {
			// Ensure actor is attached (e.g. scarred_world arrival gate).
			_, _, _ = mcpClient.ReadState(ctx)
			continue
		}
		if st.Status != host.SeatMissing {
			// idle, pending, or committed: NEVER invoke the model!
			continue
		}
		if o.isSeatFailed(rs.actorID, st) {
			continue
		}

		// Enforce act_when policy and advance chronicle cursor cleanly past >1000 events.
		var newEvents []store.ActorEvent
		if rs.seatCfg.ActWhen == "on_event" {
			evs, nextSeq, err := drainChronicle(ctx, mcpClient, lastChronicleSeq)
			if err != nil {
				continue
			}
			lastChronicleSeq = nextSeq
			// Ignore events emitted exclusively by this actor's own previous step
			// (prevents DM self-wake loops).
			hasExternalEvent := false
			for _, ev := range evs {
				if lastOwnStep == 0 || ev.Step != lastOwnStep {
					hasExternalEvent = true
					break
				}
			}
			if !hasExternalEvent {
				continue
			}
			newEvents = evs
		} else {
			if evs, nextSeq, err := drainChronicle(ctx, mcpClient, lastChronicleSeq); err == nil {
				newEvents = evs
				lastChronicleSeq = nextSeq
			}
		}

		// Execute one turn with retry policy.
		resolvedStep := o.executeSeatTurn(ctx, rs, token, mcpClient, rules, st.Step, st, newEvents, &lastChronicleSeq)
		if resolvedStep > 0 {
			lastOwnStep = resolvedStep
		}
		// After acting, re-check if another turn is already needed (e.g., replacement step).
		if ctx.Err() == nil {
			if nextSt, err := o.host.SeatStatus(rs.actorID); err == nil && !nextSt.Ended && nextSt.Status == host.SeatMissing && nextSt.Step != st.Step {
				select {
				case trigger <- struct{}{}:
				default:
				}
			}
		}
	}
}

func (o *Orchestrator) executeSeatTurn(
	ctx context.Context,
	rs resolvedSeat,
	token string,
	mcpClient *MCPClient,
	rules string,
	basisStep uint64,
	asked host.SeatTurnStatus,
	newEvents []store.ActorEvent,
	lastChronicleSeq *uint64,
) (ownResolvedStep uint64) {
	maxRetries := o.cfg.OnFailure.MaxRetries()
	prevError := ""
	attempt := 0
	transportRetries := 0

	for attempt <= maxRetries {
		if ctx.Err() != nil {
			return 0
		}
		if reason := o.checkStopLimits(); reason != "" {
			o.requestPause(reason, nil, nil)
			return 0
		}

		// Host-authoritative check before acquiring semaphore / invoking model.
		curStatus, err := o.host.SeatStatusForStep(rs.actorID, basisStep)
		if err != nil || curStatus == host.SeatPending || curStatus == host.SeatCommitted || curStatus == host.SeatIdle {
			return 0
		}

		snap, rawState, err := mcpClient.ReadState(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return 0
			}
			transportRetries++
			if transportRetries > maxRetries {
				o.logf("seat %s at step %d: ReadState failed after retries: %v", rs.actorID, basisStep, err)
				o.markSeatFailed(rs.actorID, asked, "mcp_read_state")
				return 0
			}
			if !retryWait(ctx, transportRetries, 0, retryCap(rs.seatCfg.TurnTimeout.Duration())) {
				return 0
			}
			continue
		}
		if snap.Status == abi.GateEnded {
			return 0
		}
		// Refresh basisStep if a step occurred between wake and ReadState
		// (e.g. another player spoke in Mafia open_floor), and drain any newly
		// arrived chronicle events so none are missed on this turn or after resume.
		if snap.Step > basisStep {
			curStatus, err = o.host.SeatStatusForStep(rs.actorID, basisStep)
			if err != nil || curStatus != host.SeatMissing {
				return 0
			}
			basisStep = snap.Step
		}
		if lastChronicleSeq != nil {
			if moreEvs, nextSeq, cerr := drainChronicle(ctx, mcpClient, *lastChronicleSeq); cerr == nil && len(moreEvs) > 0 {
				newEvents = append(newEvents, moreEvs...)
				*lastChronicleSeq = nextSeq
			}
		}

		stateText, truncated := TruncateState(rawState, o.cfg.Prompt.MaxStateBytes)
		if truncated {
			o.logf("warning: seat %s state at step %d truncated from %d to %d bytes", rs.actorID, basisStep, len(rawState), o.cfg.Prompt.MaxStateBytes)
		}

		// Read latest notebook up to basisStep (never reading uncommitted or post-fork notes).
		notebook, _, _, _ := o.host.LatestNotebookAtOrBefore(rs.actorID, basisStep)

		// Target step being decided matches input_log.step (basisStep + 1),
		// so `age fork --step N` cleanly drops telemetry and notes from step N+1!
		targetStep := basisStep + 1

		// Launch-unique request_id: <actor_id>-<launch_nonce>-s<basis_step>-a<attempt>
		// Reused verbatim on idempotent transport retries of this exact attempt.
		requestID := fmt.Sprintf("%s-%s-s%d-a%d", rs.actorID, o.launchNonce, basisStep, attempt)

		tc := &TurnContext{
			ActorID:          rs.actorID,
			Role:             o.host.Role(rs.actorID),
			BasisStep:        basisStep,
			LaunchNonce:      o.launchNonce,
			Attempt:          attempt,
			RequestID:        requestID,
			MCPURL:           o.mcpURL,
			BearerToken:      token,
			Model:            rs.model,
			CanonicalModel:   rs.canonicalID,
			Params:           rs.seatCfg.Params,
			TurnTimeout:      rs.seatCfg.TurnTimeout.Duration(),
			ActionTimeout:    o.cfg.ActionTimeout.Duration(),
			Rules:            rules,
			State:            snap,
			StateJSON:        stateText,
			StateTruncated:   truncated,
			Chronicle:        newEvents,
			Affordances:      snap.Affordances,
			Notebook:         notebook,
			NotebookMaxBytes: o.cfg.Prompt.NotebookMaxBytes,
			RequireRationale: o.cfg.RequireRationale,
			PromptVersion:    o.cfg.Prompt.Version,
			PrevError:        prevError,
			KeepWorkDirs:     o.opts.KeepWorkDirs,
			MCP:              mcpClient,
			CheckSeatStatus: func() (host.SeatStatus, error) {
				return o.host.SeatStatusForStep(rs.actorID, basisStep)
			},
			AcquireSlot: func(actx context.Context) (func(), error) {
				return o.acquireSemaphore(actx, rs.backendName)
			},
			ArmSingleActionTurn: func() {
				o.host.ArmSingleActionTurn(rs.actorID)
			},
			DisarmSingleActionTurn: func() {
				o.host.DisarmSingleActionTurn(rs.actorID)
			},
			Log: o.opts.Log,
		}

		res, runErr := rs.runner.RunTurn(ctx, tc)

		// Record telemetry rows stamped with targetStep (matching input_log.step).
		o.recordTurnTelemetry(rs, targetStep, requestID, attempt, res)

		// Persist optional notebook update stamped with targetStep through the single SQLite writer.
		if res.NotebookUpdate != nil {
			clamped := ClampNotebook(*res.NotebookUpdate, o.cfg.Prompt.NotebookMaxBytes)
			if err := o.host.SaveNotebook(store.SeatNotebookRow{
				Step:    targetStep,
				ActorID: rs.actorID,
				Content: clamped,
			}); err != nil {
				o.logf("seat %s: save notebook failed: %v", rs.actorID, err)
			}
		}

		if reason := o.checkStopLimits(); reason != "" {
			o.requestPause(reason, nil, nil)
			return res.ResolvedStep
		}

		if runErr != nil && res.Outcome == "" {
			res.Outcome = OutcomeTransport
			res.ErrorKind = "transport"
			res.ErrorDetail = runErr.Error()
		}

		switch res.Outcome {
		case OutcomeActed:
			return res.ResolvedStep
		case OutcomeEnded, OutcomeCanceled:
			return 0
		case OutcomeRefusal:
			// First-class refusal: NEVER retry; go straight to failure barrier / on_failure.then.
			o.logf("seat %s at step %d refused (%s); skipping retries", rs.actorID, basisStep, res.ErrorDetail)
			o.markSeatFailed(rs.actorID, asked, "refusal")
			return 0
		case OutcomeTimeout:
			o.logf("seat %s at step %d hit turn_timeout", rs.actorID, basisStep)
			o.markSeatFailed(rs.actorID, asked, "timeout")
			return 0
		case OutcomeTransport:
			// Reuse the exact same request_id for idempotent transport retries,
			// honoring Retry-After (bounded by retryCap so a provider can never
			// stall the run for hours) or exponential backoff.
			cap := retryCap(rs.seatCfg.TurnTimeout.Duration())
			if res.RetryAfter > cap {
				o.logf("seat %s at step %d: provider requested Retry-After %s exceeding cap %s (%s); failing turn", rs.actorID, basisStep, res.RetryAfter, cap, res.ErrorKind)
				o.markSeatFailed(rs.actorID, asked, nonEmpty(res.ErrorKind, "rate_limited"))
				return 0
			}
			transportRetries++
			prevError = res.ErrorDetail
			problem := nonEmpty(res.ErrorKind, "transport")
			if detail := logDetail(res.ErrorDetail); detail != "" {
				problem += ": " + detail
			}
			if transportRetries > maxRetries {
				o.logf("seat %s at step %d exhausted transport retries (%s)", rs.actorID, basisStep, problem)
				o.markSeatFailed(rs.actorID, asked, nonEmpty(res.ErrorKind, "transport"))
				return 0
			}
			waitFor := res.RetryAfter
			if waitFor <= 0 {
				shift := min(transportRetries-1, 6)
				waitFor = min(250*time.Millisecond<<shift, cap)
			}
			o.logf("seat %s at step %d: retrying in %s after %s (attempt %d/%d)", rs.actorID, basisStep, waitFor, problem, transportRetries, maxRetries)
			if !retryWait(ctx, transportRetries, waitFor, cap) {
				return 0
			}
			continue
		case OutcomeValidation:
			prevError = res.ErrorDetail
			attempt++
			if attempt > maxRetries {
				o.logf("seat %s at step %d exhausted validation retries (%s)", rs.actorID, basisStep, res.ErrorDetail)
				o.markSeatFailed(rs.actorID, asked, nonEmpty(res.ErrorKind, "validation"))
				return 0
			}
		case OutcomeFailed:
			o.logf("seat %s at step %d failed (%s: %s); a retry would fail the same way", rs.actorID, basisStep, nonEmpty(res.ErrorKind, "error"), logDetail(res.ErrorDetail))
			o.markSeatFailed(rs.actorID, asked, nonEmpty(res.ErrorKind, "error"))
			return 0
		default:
			o.markSeatFailed(rs.actorID, asked, nonEmpty(res.ErrorKind, "error"))
			return 0
		}
	}
	return 0
}

func (o *Orchestrator) recordTurnTelemetry(rs resolvedSeat, step uint64, requestID string, attempt int, res TurnResult) {
	calls := res.Calls
	if len(calls) == 0 && (res.Outcome != "" && res.Outcome != OutcomeCanceled && res.Outcome != OutcomeEnded) {
		calls = []CallMetrics{{ErrorKind: res.ErrorKind}}
	}
	// A price listed under the full model_id (e.g. "harness:claude/<model>") wins
	// over the bare model's: a harness may cache on other terms than the API.
	priced := rs.model
	if _, ok := o.cfg.Pricing[rs.canonicalID]; ok {
		priced = rs.canonicalID
	}
	for _, c := range calls {
		var cost *int64
		if c.UsageKnown {
			cost = EstimateCostMicroUSD(
				o.cfg.Pricing,
				priced,
				c.RespondingModel,
				c.PromptTokens,
				c.CachedTokens,
				c.CacheWriteTokens,
				c.CompletionTokens,
			)
		}
		if cost != nil {
			o.costMicroUSD.Add(*cost)
		}
		row := store.RunnerTelemetryRow{
			Step:                  step,
			RequestID:             requestID,
			ActorID:               rs.actorID,
			RunnerKind:            rs.kind,
			RequestedModel:        rs.canonicalID,
			RespondingModel:       c.RespondingModel,
			PromptTokens:          c.PromptTokens,
			CachedTokens:          c.CachedTokens,
			CacheWriteTokens:      c.CacheWriteTokens,
			CompletionTokens:      c.CompletionTokens,
			LatencyMs:             c.LatencyMs,
			Attempt:               attempt,
			EstimatedCostMicroUSD: cost, // nil -> SQL NULL when unpriced
			ErrorKind:             c.ErrorKind,
		}
		if err := o.host.RecordTelemetry(row); err != nil {
			o.logf("seat %s: record telemetry failed: %v", rs.actorID, err)
		}
	}
}

// logDetail fits an error detail, which may be a whole HTTP body, on a log line.
func logDetail(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if clamped := ClampNotebook(s, 300); clamped != s {
		return clamped + "..."
	}
	return s
}

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// VerifySeatOverrideBots validates all bot references in cfg against validBots.
func VerifySeatOverrideBots(cfg *WorldConfig, validBots []string) error {
	for id, s := range cfg.Seats {
		if botName, ok := strings.CutPrefix(s.Backend, "bot:"); ok {
			if !slices.Contains(validBots, botName) {
				return fmt.Errorf("seat %q: cartridge has no bot %q", id, botName)
			}
		}
	}
	for role, s := range cfg.NewActors {
		if botName, ok := strings.CutPrefix(s.Backend, "bot:"); ok {
			if !slices.Contains(validBots, botName) {
				return fmt.Errorf("new_actors.%s: cartridge has no bot %q", role, botName)
			}
		}
	}
	return nil
}
