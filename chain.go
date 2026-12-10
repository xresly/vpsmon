package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------- traffic chain ("流量链"): client engine ----------
//
// Several vpsmon nodes form a path and pass a generated data
// stream along it, spending traffic on every hop. The member list
// configured on the panel decides the topology: if the last entry
// repeats the first, the path is a ring — members[0] (the
// initiator) generates at the session rate, relays forward what
// arrives, and the initiator discards what comes back, so every
// node spends both download and upload. Otherwise the path is a
// one-way line: the initiator generates, relays forward, and the
// last node (the sink) receives and discards without sending
// anything back. The panel (see chainserver.go) creates sessions
// and hands each member its tasks inside the ordinary /api/report
// response — no new inbound channel to the server is needed.
//
// A node may take part in several sessions at once. All of them
// share one TCP listener: the stream handshake carries the session
// id, and the accept loop demultiplexes streams to the owning
// session's run. Within a session, data flows one way along the
// path in chainStreams parallel streams.
//
// Sessions are recurring scheduled tasks: the server evaluates
// each session's weekly window schedule and hands the current
// window to members as a segment — desired=running with
// deadline_unix set to the window end inside a window,
// desired=paused otherwise (between windows, or while the
// operator's manual pause override is set). The engine starts or
// suspends the session's segment accordingly. Byte counters are
// cumulative across windows: when a finished run's session enters
// its next window, the arriving task revives the run and the
// totals keep accumulating until the session is stopped.

const chainStreams = 4

// chainChunkSize is the streaming buffer: also the burst tolerance
// of the pacing limiter (at most one chunk ahead of schedule).
const chainChunkSize = 64 * 1024

const (
	chainMaxRateMbps = 1000.0
	// chainMaxDurationSec caps one segment (one window): a window
	// is always shorter than 24h, so a longer segment means the
	// task is bogus.
	chainMaxDurationSec = 86400
	// chainGraceSec is how long after the current interval's
	// deadline a running session may still be draining before the
	// engine gives up on it.
	chainGraceSec = 120
	// chainRetention is how long a done/failed run stays in the
	// report list after the server stops sending tasks for its
	// session (a live recurring session keeps receiving tasks, so
	// its run is never reaped).
	chainRetention = 10 * time.Minute
)

// chainDialRetryWindow bounds how long dialChain retries the next
// hop before a leg gives up and fails its segment. A var rather
// than a const so tests can shrink it; production uses 60 s.
var chainDialRetryWindow = 60 * time.Second

// chainTask is one node's assignment for one session, delivered by
// the server inside the /api/report response under "chain_tasks".
type chainTask struct {
	SessionID string  `json:"session_id"`
	Token     string  `json:"token"`
	RateMbps  float64 `json:"rate_mbps"`
	StartAt   string  `json:"start_at"` // RFC3339: current window start, or the next window start while waiting
	// Mode is the session topology: "ring" | "line". Empty means
	// ring (tasks from a pre-1.9 server), so an old task can never
	// be misread as a line.
	Mode        string `json:"mode,omitempty"`
	IsInitiator bool   `json:"is_initiator"`
	// IsSink marks the last node of a line: it receives and
	// discards, and has no next hop (NextAddr is empty).
	IsSink   bool   `json:"is_sink,omitempty"`
	NextAddr string `json:"next_addr"` // dial address of the next member; empty for a line sink
	Desired  string `json:"desired"`   // "running" | "paused"
	// DeadlineUnix is the end of the current window as Unix
	// seconds; 0 when the session is not in a window (desired
	// is "paused" then).
	DeadlineUnix int64 `json:"deadline_unix"`
}

// mode resolves the task's topology, defaulting to ring.
func (t *chainTask) mode() string {
	if t.Mode == "line" {
		return "line"
	}
	return "ring"
}

// chainStatus is one session's state on this node, as carried in
// every Report (the report's chain field is a list of these).
type chainStatus struct {
	SessionID string  `json:"session_id"`
	State     string  `json:"state"` // scheduled|waiting|running|paused|done|failed
	RXG       float64 `json:"rx_g"`
	TXG       float64 `json:"tx_g"`
	Error     string  `json:"error,omitempty"`
}

// reportResponse is what the server answers to /api/report. It used
// to be just {"ok":true} and the client ignored the body; the chain
// command channel rides on it now.
type reportResponse struct {
	OK         bool         `json:"ok"`
	ChainTasks []*chainTask `json:"chain_tasks,omitempty"`
	ChainStops []string     `json:"chain_stops,omitempty"`
}

// chainRateBytes converts a session rate in Mbps (decimal, as users
// type it) to bytes per second.
func chainRateBytes(rateMbps float64) float64 { return rateMbps * 1e6 / 8 }

// chainSessionTotalBytes is the combined up+down traffic one ring
// node spends over durationSec at a session rate: it receives
// rate*duration bytes and sends the same amount again. The /chain
// page uses it with a window's length for its per-window and
// per-week figures.
func chainSessionTotalBytes(rateMbps float64, durationSec int) float64 {
	return 2 * chainRateBytes(rateMbps) * float64(durationSec)
}

// chainNodeWindowBytes is one node's expected traffic in one
// window of winSec at a session rate, by role: the stream carries
// rate*winSec bytes in each direction the node takes part in.
// Ring members and line relays take part in both directions (2x);
// a line's initiator only sends and its sink only receives (1x).
func chainNodeWindowBytes(rateMbps float64, winSec int, mode string, idx, n int) float64 {
	one := chainRateBytes(rateMbps) * float64(winSec)
	if mode == "line" && n >= 2 && (idx == 0 || idx == n-1) {
		return one
	}
	return 2 * one
}

func validateChainTask(t *chainTask) error {
	if t.SessionID == "" || t.Token == "" {
		return fmt.Errorf("chain task missing session_id/token")
	}
	if t.RateMbps <= 0 || t.RateMbps > chainMaxRateMbps {
		return fmt.Errorf("chain rate %v Mbps out of range (0, %v]", t.RateMbps, chainMaxRateMbps)
	}
	start, err := time.Parse(time.RFC3339, t.StartAt)
	if err != nil {
		return fmt.Errorf("chain start_at %q: %w", t.StartAt, err)
	}
	if t.Mode != "" && t.Mode != "ring" && t.Mode != "line" {
		return fmt.Errorf("chain mode %q unknown", t.Mode)
	}
	if t.IsInitiator && t.IsSink {
		return fmt.Errorf("chain task is both initiator and sink")
	}
	if t.IsSink && t.mode() != "line" {
		return fmt.Errorf("chain sink outside line mode")
	}
	if t.NextAddr == "" && !t.IsSink {
		return fmt.Errorf("chain task has no next_addr")
	}
	if t.Desired != "" && t.Desired != "running" && t.Desired != "paused" {
		return fmt.Errorf("chain desired %q unknown", t.Desired)
	}
	if t.DeadlineUnix < 0 {
		return fmt.Errorf("chain deadline_unix %d negative", t.DeadlineUnix)
	}
	if t.Desired == "running" {
		// A running task is one window segment: it must carry the
		// window end, and the segment (window start to end) is
		// always shorter than a day.
		if t.DeadlineUnix <= 0 {
			return fmt.Errorf("running chain task has no deadline")
		}
		if seg := t.DeadlineUnix - start.Unix(); seg < 0 || seg > chainMaxDurationSec {
			return fmt.Errorf("chain segment %ds out of range [0, %d]", seg, chainMaxDurationSec)
		}
	}
	return nil
}

// taskDeadline resolves the current window deadline of a task
// (zero when the task carries none, i.e. the session is waiting
// or manually paused).
func taskDeadline(t *chainTask) time.Time {
	if t.DeadlineUnix > 0 {
		return time.Unix(t.DeadlineUnix, 0)
	}
	return time.Time{}
}

// ---------- pacing ----------

// pacer is a simple token-bucket style limiter: after each write it
// sleeps until the cumulative bytes sent match the elapsed time at
// the configured rate. The schedule starts at the first write, so a
// stream can burst at most one chunk before pacing kicks in.
type pacer struct {
	rate  float64 // bytes per second
	start time.Time
	sent  int64
}

func (p *pacer) pace(n int) {
	if p.rate <= 0 {
		return
	}
	if p.start.IsZero() {
		p.start = time.Now()
	}
	p.sent += int64(n)
	target := time.Duration(float64(p.sent) / p.rate * float64(time.Second))
	if d := target - time.Since(p.start); d > 0 {
		time.Sleep(d)
	}
}

// ---------- chain manager (one per process, owned by the App) ----------

// chainManager owns every chain run on this node plus the shared
// listener. It is shared between the agent (which feeds it tasks
// from report responses and reads its snapshot for reports) and
// lives across agent restarts, so a settings save does not kill a
// running ring.
type chainManager struct {
	mu         sync.Mutex
	listenPort int
	runs       map[string]*chainRun
	ln         net.Listener
}

func newChainManager() *chainManager {
	return &chainManager{runs: map[string]*chainRun{}}
}

func (m *chainManager) setListenPort(p int) {
	m.mu.Lock()
	m.listenPort = p
	m.mu.Unlock()
}

// snapshot returns the status of every known run, sorted by
// session id for a stable report layout. It also reaps terminal
// runs whose retention window has passed.
func (m *chainManager) snapshot() []chainStatus {
	m.mu.Lock()
	m.reapLocked()
	out := make([]chainStatus, 0, len(m.runs))
	for _, r := range m.runs {
		out = append(out, r.status())
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}

// reapLocked drops done/failed runs the server has stopped
// sending tasks for (last task seen longer than chainRetention
// ago) and closes the shared listener once nothing is known any
// more. A live recurring session keeps receiving a task every
// report cycle, so its run — and its cumulative counters — are
// never reaped. The caller must hold m.mu.
func (m *chainManager) reapLocked() {
	now := time.Now()
	for id, r := range m.runs {
		if !r.terminal() {
			continue
		}
		last := r.finishedAt()
		if lt := r.lastSeen(); lt.After(last) {
			last = lt
		}
		if now.Sub(last) > chainRetention {
			delete(m.runs, id)
		}
	}
	if len(m.runs) == 0 && m.ln != nil {
		m.ln.Close()
		m.ln = nil
	}
}

// handleTasks applies the task list from one report response. New
// sessions get a run; known sessions just adopt the latest desired
// state and deadline (duplicate deliveries are no-ops).
func (m *chainManager) handleTasks(tasks []*chainTask) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range tasks {
		if t == nil {
			continue
		}
		if r, ok := m.runs[t.SessionID]; ok {
			r.applyTask(t)
			continue
		}
		r := newChainRun(m, t)
		m.runs[t.SessionID] = r
		if err := validateChainTask(t); err != nil {
			r.failNow(err.Error())
			continue
		}
		go r.supervise()
	}
	if len(tasks) > 0 {
		m.ensureListenerLocked()
	}
	m.reapLocked()
}

// handleStops deletes the named runs outright: a stopped session
// is aborted and never reported again.
func (m *chainManager) handleStops(ids []string) {
	m.mu.Lock()
	for _, id := range ids {
		if r, ok := m.runs[id]; ok {
			r.teardown()
			delete(m.runs, id)
		}
	}
	m.reapLocked()
	m.mu.Unlock()
}

// ensureListenerLocked opens the shared chain listener on first
// use. It stays open while any session is known. The caller must
// hold m.mu.
func (m *chainManager) ensureListenerLocked() {
	if m.ln != nil || m.listenPort <= 0 || m.listenPort > 65535 {
		return
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", m.listenPort))
	if err != nil {
		// Every known run will fail on its own terms (its inbound
		// side never completes); record the cause on scheduled ones.
		for _, r := range m.runs {
			r.noteListenError(err)
		}
		return
	}
	m.ln = ln
	go m.acceptLoop(ln)
}

func (m *chainManager) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go m.handleAccepted(conn)
	}
}

// handleAccepted reads the one-line handshake and demultiplexes
// the stream to the owning session's run. Unknown sessions, bad
// tokens and sessions that are not currently accepting streams are
// closed without an ack — the listen port is reachable from the
// internet and random scanners must get nothing.
func (m *chainManager) handleAccepted(conn net.Conn) {
	br := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	line, err := br.ReadString('\n')
	if err != nil {
		conn.Close()
		return
	}
	f := strings.Fields(line)
	if len(f) != 3 || f[0] != "vpsmon-chain/1" {
		conn.Close()
		return
	}
	m.mu.Lock()
	r, ok := m.runs[f[1]]
	m.mu.Unlock()
	if !ok || !r.tryAccept(conn, br, f[2]) {
		conn.Close()
	}
}

// ---------- one session on this node ----------

// chainRun is this node's participation in one session. Byte
// counters live for the whole session and survive pause/resume
// segments. A "segment" (epoch) is one continuous streaming
// interval: the epoch counter advances each time a segment fully
// ends, so stream completions from a draining segment never count
// toward the next one.
type chainRun struct {
	id  string
	mgr *chainManager

	mu         sync.Mutex
	task       *chainTask // latest task seen
	state      string     // scheduled|waiting|running|paused|done|failed
	errText    string
	failErr    string // first hard leg error, consumed by the supervisor
	desired    string
	startAt    time.Time
	lastTaskAt time.Time    // when the latest task for this session arrived
	deadlineNs atomic.Int64 // current window deadline (UnixNano); 0 = none

	epoch    int
	inDone   int // genuine inbound streams completed in the current epoch
	inActive int // inbound streams currently being served

	generating     bool
	genCancel      context.CancelFunc
	genDone        chan struct{} // closed when the current generators exit
	spawnDeadline  time.Time     // deadline the current/last generators were spawned for
	finishedAtTime time.Time
	gone           bool // deleted by a stop: supervisor and legs must wind down

	conns map[net.Conn]struct{}

	rx atomic.Uint64
	tx atomic.Uint64
}

func newChainRun(m *chainManager, t *chainTask) *chainRun {
	r := &chainRun{
		id:    t.SessionID,
		mgr:   m,
		state: "scheduled",
		conns: map[net.Conn]struct{}{},
	}
	r.applyTaskLocked(t)
	return r
}

// applyTaskLocked adopts a (possibly duplicate) task. The caller
// holds the manager lock (creation) or the run is not yet shared.
func (r *chainRun) applyTaskLocked(t *chainTask) {
	r.task = t
	r.lastTaskAt = time.Now()
	r.desired = t.Desired
	if r.desired == "" {
		r.desired = "running"
	}
	r.startAt, _ = time.Parse(time.RFC3339, t.StartAt)
	if dl := taskDeadline(t); r.desired != "paused" && !dl.IsZero() {
		r.deadlineNs.Store(dl.UnixNano())
	} else {
		r.deadlineNs.Store(0)
	}
	if r.state == "scheduled" && r.desired == "paused" {
		// Not in a window (yet): the run waits for its schedule.
		r.state = "waiting"
	}
}

// applyTask adopts a task for an existing run. A task that fails
// validation mid-session must not corrupt the run; the previously
// adopted task stays in force.
//
// Sessions recur weekly, so a task arriving for a done/failed run
// usually means the session entered its next window: the run is
// revived with its counters kept (they accumulate across windows
// until the session is stopped). The one exception is a stale
// re-delivery of the window that just ended — a running task
// whose deadline is already past — which leaves the run alone.
func (r *chainRun) applyTask(t *chainTask) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gone {
		return
	}
	if err := validateChainTask(t); err != nil {
		return
	}
	if r.state == "done" || r.state == "failed" {
		if t.Desired != "paused" && !taskDeadline(t).After(time.Now()) {
			r.lastTaskAt = time.Now()
			return
		}
		r.state = "scheduled"
		r.errText = ""
		r.failErr = ""
		r.finishedAtTime = time.Time{}
		r.epoch++
		r.inDone = 0
		// The supervisor exited when the run turned terminal;
		// start a new one for the revived run.
		go r.supervise()
	}
	r.applyTaskLocked(t)
}

func (r *chainRun) deadline() time.Time {
	if ns := r.deadlineNs.Load(); ns > 0 {
		return time.Unix(0, ns)
	}
	return time.Time{}
}

func (r *chainRun) terminal() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state == "done" || r.state == "failed"
}

func (r *chainRun) finishedAt() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.finishedAtTime
}

// lastSeen is when the latest task for this run's session arrived;
// the manager's reaper measures retention from it.
func (r *chainRun) lastSeen() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastTaskAt
}

func (r *chainRun) status() chainStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return chainStatus{
		SessionID: r.id,
		State:     r.state,
		RXG:       float64(r.rx.Load()) / bytesPerG,
		TXG:       float64(r.tx.Load()) / bytesPerG,
		Error:     r.errText,
	}
}

// failNow marks a run failed before its supervisor starts (invalid
// task at creation time).
func (r *chainRun) failNow(msg string) {
	r.mu.Lock()
	r.state = "failed"
	r.errText = msg
	r.finishedAtTime = time.Now()
	r.mu.Unlock()
}

// noteListenError records a shared-listener failure on a run that
// has not started streaming yet; its supervisor turns it into a
// proper failure.
func (r *chainRun) noteListenError(err error) {
	r.mu.Lock()
	if (r.state == "scheduled" || r.state == "paused") && r.failErr == "" {
		r.failErr = "chain listen: " + err.Error()
	}
	r.mu.Unlock()
}

// setFail records the first hard error any leg of this session hit;
// the supervisor performs the actual teardown and state change.
func (r *chainRun) setFail(err error) {
	r.mu.Lock()
	if r.failErr == "" && r.state != "done" && r.state != "failed" {
		r.failErr = err.Error()
	}
	r.mu.Unlock()
}

// teardown aborts everything belonging to the run (used when the
// session is deleted server-side). The run is dropped from the
// manager right after, so no state is recorded.
func (r *chainRun) teardown() {
	r.mu.Lock()
	r.gone = true
	cancel := r.genCancel
	conns := make([]net.Conn, 0, len(r.conns))
	for c := range r.conns {
		conns = append(conns, c)
	}
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, c := range conns {
		c.Close()
	}
}

func (r *chainRun) trackConn(c net.Conn) {
	r.mu.Lock()
	r.conns[c] = struct{}{}
	r.mu.Unlock()
}

func (r *chainRun) untrackConn(c net.Conn) {
	r.mu.Lock()
	delete(r.conns, c)
	r.mu.Unlock()
}

// closeConns force-closes every live stream of the run (failure and
// timeout teardown; pause deliberately does NOT do this — streams
// drain by EOF instead).
func (r *chainRun) closeConns() {
	r.mu.Lock()
	conns := make([]net.Conn, 0, len(r.conns))
	for c := range r.conns {
		conns = append(conns, c)
	}
	r.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

// supervise drives the run's state machine until it reaches a
// terminal state or is deleted.
func (r *chainRun) supervise() {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		<-tick.C
		if r.step() {
			return
		}
	}
}

// step is one supervisor evaluation; it reports whether the
// supervisor should exit.
func (r *chainRun) step() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gone {
		return true
	}
	now := time.Now()
	switch r.state {
	case "done", "failed":
		return true
	}

	// A hard leg error fails only this session.
	if r.failErr != "" {
		r.finishLocked("failed", r.failErr)
		return true
	}

	deadline := r.deadline()
	switch r.state {
	case "scheduled":
		if r.desired == "paused" {
			r.state = "waiting"
		} else if !now.Before(r.startAt) {
			r.state = "running"
		}
	case "paused", "waiting":
		if r.desired == "running" && !deadline.IsZero() && now.Before(deadline) {
			r.state = "running"
		}
	case "running":
		if r.desired == "paused" {
			// Suspend the segment: the initiator stops generating
			// at once; relays stop accepting new streams (dispatch
			// checks desired) and let the ones in flight drain by
			// EOF. The segment is over once nothing is in flight;
			// counters are kept for the next segment.
			if r.generating && r.genCancel != nil {
				r.genCancel()
			}
			if !r.generating && r.inActive == 0 {
				r.epoch++
				r.inDone = 0
				// The segment ended early, not by serving its
				// window: clear the spawn marker (the same
				// invariant as the failed path in finishLocked)
				// so a resume inside the same window may
				// generate again for the same deadline.
				r.spawnDeadline = time.Time{}
				r.state = "paused"
			}
			return false
		}
		// desired == running
		if !deadline.IsZero() && now.After(deadline.Add(time.Duration(chainGraceSec)*time.Second)) {
			r.finishLocked("failed", "chain session timed out before all streams completed")
			return true
		}
		if r.task != nil && r.task.IsInitiator {
			if r.generating {
				// Generators are streaming toward the deadline.
			} else if r.task.mode() == "line" {
				// Line initiator: nothing ever flows back, so
				// there are no returning streams to wait for —
				// the segment completes when generation has
				// ended at the deadline. Generation ending
				// earlier (a leg died quietly) is an
				// early-ended segment, not completion: clear
				// the spawn marker — the same invariant as
				// the ring paths — so the spawn logic below
				// regenerates for the rest of the window.
				if genDoneClosed(r.genDone) {
					if !deadline.IsZero() && !now.Before(deadline) {
						r.finishLocked("done", "")
						return true
					}
					r.spawnDeadline = time.Time{}
				}
			} else if genDoneClosed(r.genDone) && r.inDone >= chainStreams {
				if !deadline.IsZero() && !now.Before(deadline) {
					// Generated the full interval and the ring
					// came back around: session complete. Like
					// the relay below, completion requires the
					// deadline to have been reached — streams
					// ending early is not completion.
					r.finishLocked("done", "")
					return true
				}
				// The generators and the returning streams all
				// ended before the deadline: a peer went away
				// mid-window (e.g. its vpsmon restarted) and the
				// ring collapsed. Nothing failed on this node —
				// the segment just ended early. Clear the spawn
				// marker (the same invariant as the failed and
				// paused early-end paths) and restart the
				// inbound count for the fresh round, so the
				// spawn logic below regenerates for the rest
				// of the window. No epoch bump is needed:
				// reaching this point means every inbound
				// stream of the old round has already drained.
				// If the peer is still down, the new dials
				// exhaust their retry window and degrade to
				// the ordinary failed path.
				r.spawnDeadline = time.Time{}
				r.inDone = 0
			}
		} else if r.task != nil && r.task.IsSink {
			// Sink (the end of a line): it completes the way a
			// relay does — once every stream it accepted has
			// drained and the deadline has been reached.
			if r.inDone >= chainStreams && !deadline.IsZero() && !now.Before(deadline) {
				r.finishLocked("done", "")
				return true
			}
		} else {
			// Relay: complete once every stream of this segment
			// has drained and the deadline has been reached.
			if r.inDone >= chainStreams && !deadline.IsZero() && !now.Before(deadline) {
				r.finishLocked("done", "")
				return true
			}
		}
	}

	// Spawn the initiator's generators when a running interval
	// needs them: not currently generating, the start moment has
	// come, the deadline is still ahead, and this deadline is not
	// the one the previous generators already served to
	// completion. Segments that ended early clear the marker — a
	// failed segment in finishLocked, a paused segment where it
	// settles into "paused" above, and a segment whose ring
	// collapsed mid-window where that is detected above — so a
	// revival, a resume, or a re-formed ring inside the same
	// window may generate again for that same deadline.
	if r.state == "running" && r.desired == "running" && r.task != nil && r.task.IsInitiator &&
		!r.generating && !now.Before(r.startAt) && !deadline.IsZero() && now.Before(deadline) &&
		deadline.After(r.spawnDeadline) {
		r.spawnGeneratorsLocked(deadline)
	}
	return false
}

// finishLocked moves the run to a terminal state and tears its
// streams down. The caller must hold r.mu.
func (r *chainRun) finishLocked(state, errText string) {
	r.state = state
	r.errText = errText
	r.finishedAtTime = time.Now()
	if state == "failed" {
		// A failed segment has not served its window: clear the
		// spawn marker so that if a later task revives the run
		// while the same window is still open (e.g. a firewall
		// block is lifted mid-window), the supervisor may spawn
		// generators for that same deadline again. A "done"
		// segment keeps its marker — its window was fully served
		// and must never be generated twice.
		r.spawnDeadline = time.Time{}
	}
	if r.genCancel != nil {
		r.genCancel()
	}
	go r.closeConns()
}

func genDoneClosed(ch chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// spawnGeneratorsLocked starts the initiator's generator goroutines
// for one running interval. The caller must hold r.mu.
func (r *chainRun) spawnGeneratorsLocked(deadline time.Time) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.genCancel = cancel
	r.genDone = done
	r.generating = true
	r.spawnDeadline = deadline
	task := r.task
	go func() {
		defer close(done)
		defer func() {
			r.mu.Lock()
			if r.genDone == done {
				r.generating = false
			}
			r.mu.Unlock()
		}()
		r.generate(ctx, task, deadline)
	}()
}

// generate is the initiator's sending side: it dials the next hop
// chainStreams times and writes generated data at the session rate
// (split evenly across streams) until the interval deadline or
// cancellation (pause/stop/failure).
func (r *chainRun) generate(ctx context.Context, task *chainTask, deadline time.Time) {
	perStream := chainRateBytes(task.RateMbps) / chainStreams
	var wg sync.WaitGroup
	for i := 0; i < chainStreams; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := dialChain(ctx, task)
			if err != nil {
				if ctx.Err() == nil {
					r.setFail(err)
				}
				return
			}
			r.trackConn(conn)
			defer func() {
				r.untrackConn(conn)
				conn.Close()
			}()
			buf := make([]byte, chainChunkSize)
			_, _ = rand.Read(buf)
			p := &pacer{rate: perStream}
			for time.Now().Before(deadline) {
				select {
				case <-ctx.Done():
					return
				default:
				}
				n, err := conn.Write(buf)
				if n > 0 {
					r.tx.Add(uint64(n))
					p.pace(n)
				}
				if err != nil {
					return
				}
			}
		}()
	}
	wg.Wait()
}

// tryAccept validates an inbound stream against this run and, if
// the session is currently accepting, acks it and starts serving
// it. It reports whether the stream was accepted (the caller
// closes the connection otherwise).
func (r *chainRun) tryAccept(conn net.Conn, br *bufio.Reader, token string) bool {
	r.mu.Lock()
	if r.gone || r.task == nil || token != r.task.Token ||
		r.desired != "running" || r.state == "done" || r.state == "failed" {
		r.mu.Unlock()
		return false
	}
	epoch := r.epoch
	r.inActive++
	r.mu.Unlock()

	_ = conn.SetReadDeadline(time.Time{})
	if _, err := conn.Write([]byte("ok\n")); err != nil {
		r.mu.Lock()
		r.inActive--
		r.mu.Unlock()
		return false
	}
	r.trackConn(conn)
	go r.serveInbound(conn, br, epoch)
	return true
}

// serveInbound serves one accepted stream of this session: the
// ring initiator discards what came back around the ring and a
// line sink discards what it received (it is the end of the line
// and never dials onward); a relay dials onward and forwards with
// pacing, until EOF.
func (r *chainRun) serveInbound(conn net.Conn, br *bufio.Reader, epoch int) {
	defer func() {
		r.untrackConn(conn)
		conn.Close()
		r.mu.Lock()
		r.inActive--
		if epoch == r.epoch {
			r.inDone++
		}
		r.mu.Unlock()
	}()

	task := r.currentTask()
	if task == nil {
		return
	}
	if task.IsInitiator || task.IsSink {
		// Discard what arrived, counting each chunk as it is
		// read — the same accounting granularity as the relay
		// branch below — so the rx counter grows live during
		// the window instead of landing in one lump when the
		// streams close at the deadline (which made a closed
		// ring look identical to a broken one on the panel).
		buf := make([]byte, chainChunkSize)
		for {
			n, rerr := br.Read(buf)
			if n > 0 {
				r.rx.Add(uint64(n))
			}
			if rerr != nil {
				return
			}
		}
	}

	// Relay: open the onward leg, then forward with pacing.
	onward, err := dialChain(context.Background(), task)
	if err != nil {
		r.setFail(err)
		return
	}
	r.trackConn(onward)
	defer func() {
		r.untrackConn(onward)
		onward.Close()
	}()
	perStream := chainRateBytes(task.RateMbps) / chainStreams
	p := &pacer{rate: perStream}
	buf := make([]byte, chainChunkSize)
	for {
		n, rerr := br.Read(buf)
		if n > 0 {
			r.rx.Add(uint64(n))
			off := 0
			for off < n {
				wn, werr := onward.Write(buf[off:n])
				if wn > 0 {
					off += wn
					r.tx.Add(uint64(wn))
					p.pace(wn)
				}
				if werr != nil {
					return
				}
			}
		}
		if rerr != nil {
			return // EOF or error: close onward (deferred) so the next hop sees EOF
		}
	}
}

func (r *chainRun) currentTask() *chainTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.task
}

// dialChain dials the next hop and performs the sender side of the
// handshake, retrying for up to chainDialRetryWindow: the next
// hop's shared listener opens when it receives its first task, and
// a peer that has not adopted a resume yet rejects the handshake —
// both sort themselves out within the window.
func dialChain(ctx context.Context, task *chainTask) (net.Conn, error) {
	deadline := time.Now().Add(chainDialRetryWindow)
	var lastErr error
	for {
		d := net.Dialer{Timeout: 5 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", task.NextAddr)
		if err == nil {
			if err := chainHandshake(conn, task); err != nil {
				conn.Close()
				lastErr = err
			} else {
				return conn, nil
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("dial next hop %s: %w", task.NextAddr, lastErr)
		}
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// chainHandshake writes the sender greeting and waits for the ack.
func chainHandshake(conn net.Conn, task *chainTask) error {
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	defer conn.SetDeadline(time.Time{})
	if _, err := fmt.Fprintf(conn, "vpsmon-chain/1 %s %s\n", task.SessionID, task.Token); err != nil {
		return fmt.Errorf("chain handshake write: %w", err)
	}
	ack, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return fmt.Errorf("chain handshake ack: %w", err)
	}
	if strings.TrimSpace(ack) != "ok" {
		return fmt.Errorf("chain handshake rejected: %q", strings.TrimSpace(ack))
	}
	return nil
}
