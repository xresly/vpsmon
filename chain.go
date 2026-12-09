package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------- traffic chain ("流量链") ----------
//
// Several vpsmon nodes form a ring and pass a generated data stream
// around it for a fixed duration at a fixed rate, so every node on
// the ring spends both download and upload traffic. The panel (see
// chainserver.go) creates a session and hands each member its task
// inside the ordinary /api/report response — no new inbound channel
// to the server is needed. This file is the client-side engine.
//
// Data flows one way around the ring in chainStreams parallel TCP
// streams. members[0] is the initiator: at start_at it dials the
// next hop, generates data at the session rate for duration_sec and
// closes; every other node accepts streams from the previous hop,
// forwards them onward (rate limited per stream) and the initiator
// discards what comes back from the last hop. A node therefore
// receives rate*duration bytes and sends rate*duration bytes.

const chainStreams = 4

// chainChunkSize is the streaming buffer: also the burst tolerance
// of the pacing limiter (at most one chunk ahead of schedule).
const chainChunkSize = 64 * 1024

const (
	chainMaxRateMbps     = 1000.0
	chainMaxDurationSec  = 86400
	chainDialRetryWindow = 60 * time.Second
	// chainGraceSec is how long after the nominal end a session may
	// still be draining before the engine gives up on it.
	chainGraceSec = 120
)

// chainTask is one node's assignment, delivered by the server inside
// the /api/report response under the key "chain".
type chainTask struct {
	SessionID   string  `json:"session_id"`
	Token       string  `json:"token"`
	RateMbps    float64 `json:"rate_mbps"`
	DurationSec int     `json:"duration_sec"`
	StartAt     string  `json:"start_at"` // RFC3339
	IsInitiator bool    `json:"is_initiator"`
	NextAddr    string  `json:"next_addr"` // dial address of the next ring member
}

// chainStatus is the node's chain state as carried in every Report.
type chainStatus struct {
	SessionID string  `json:"session_id"`
	State     string  `json:"state"` // idle|scheduled|running|done|failed|stopped
	RXG       float64 `json:"rx_g"`
	TXG       float64 `json:"tx_g"`
	Error     string  `json:"error,omitempty"`
}

// reportResponse is what the server answers to /api/report. It used
// to be just {"ok":true} and the client ignored the body; the chain
// command channel rides on it now.
type reportResponse struct {
	OK        bool       `json:"ok"`
	Chain     *chainTask `json:"chain,omitempty"`
	ChainStop string     `json:"chain_stop,omitempty"`
}

// chainRateBytes converts a session rate in Mbps (decimal, as users
// type it) to bytes per second.
func chainRateBytes(rateMbps float64) float64 { return rateMbps * 1e6 / 8 }

// chainSessionTotalBytes is the combined up+down traffic one ring
// node spends in a session: it receives rate*duration bytes and
// sends the same amount again. The /chain page shows exactly this
// figure (in G) before the user confirms.
func chainSessionTotalBytes(rateMbps float64, durationSec int) float64 {
	return 2 * chainRateBytes(rateMbps) * float64(durationSec)
}

func validateChainTask(t *chainTask) error {
	if t.SessionID == "" || t.Token == "" {
		return fmt.Errorf("chain task missing session_id/token")
	}
	if t.RateMbps <= 0 || t.RateMbps > chainMaxRateMbps {
		return fmt.Errorf("chain rate %v Mbps out of range (0, %v]", t.RateMbps, chainMaxRateMbps)
	}
	if t.DurationSec <= 0 || t.DurationSec > chainMaxDurationSec {
		return fmt.Errorf("chain duration %ds out of range (0, %d]", t.DurationSec, chainMaxDurationSec)
	}
	if _, err := time.Parse(time.RFC3339, t.StartAt); err != nil {
		return fmt.Errorf("chain start_at %q: %w", t.StartAt, err)
	}
	if t.NextAddr == "" {
		return fmt.Errorf("chain task has no next_addr")
	}
	return nil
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

// chainManager runs at most one chain session at a time. It is
// shared between the agent (which feeds it tasks from report
// responses and reads its snapshot for reports) and lives across
// agent restarts, so a settings save does not kill a running ring.
type chainManager struct {
	mu         sync.Mutex
	listenPort int
	task       *chainTask
	state      string
	errText    string
	stopped    bool
	cancel     context.CancelFunc

	rx atomic.Uint64
	tx atomic.Uint64
}

func newChainManager() *chainManager {
	return &chainManager{state: "idle"}
}

func (m *chainManager) setListenPort(p int) {
	m.mu.Lock()
	m.listenPort = p
	m.mu.Unlock()
}

func (m *chainManager) snapshot() chainStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := chainStatus{
		State: m.state,
		RXG:   float64(m.rx.Load()) / bytesPerG,
		TXG:   float64(m.tx.Load()) / bytesPerG,
		Error: m.errText,
	}
	if m.task != nil {
		st.SessionID = m.task.SessionID
	}
	return st
}

// handleTask accepts a task from a report response. The server
// re-sends the same task with every report while the session is
// live, so duplicates of the current session are ignored; a new
// session only replaces an idle or finished one.
func (m *chainManager) handleTask(t *chainTask) {
	m.mu.Lock()
	if m.task != nil && m.task.SessionID == t.SessionID {
		m.mu.Unlock()
		return // duplicate delivery of the current/last session
	}
	if m.state == "scheduled" || m.state == "running" {
		m.mu.Unlock()
		return // busy with another session; never preempt a live ring
	}
	port := m.listenPort
	m.task = t
	m.state = "scheduled"
	m.errText = ""
	m.stopped = false
	m.rx.Store(0)
	m.tx.Store(0)
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.mu.Unlock()
	go m.runSession(ctx, t, port)
}

// stop aborts the named session if it is the current one.
func (m *chainManager) stop(sessionID string) {
	m.mu.Lock()
	if m.task == nil || m.task.SessionID != sessionID {
		m.mu.Unlock()
		return
	}
	if m.state == "scheduled" || m.state == "running" {
		m.state = "stopped"
		m.stopped = true
	}
	cancel := m.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// finish records the terminal state of a session, unless a stop
// already claimed it.
func (m *chainManager) finish(state, errText string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		m.state = "stopped"
		return
	}
	m.state = state
	m.errText = errText
}

func (m *chainManager) setRunning() {
	m.mu.Lock()
	if m.state == "scheduled" {
		m.state = "running"
	}
	m.mu.Unlock()
}

// runSession executes one session: open the listener right away
// (state scheduled), at start_at the initiator starts generating,
// relays forward what arrives, and the session ends when all
// inbound streams have drained.
func (m *chainManager) runSession(ctx context.Context, task *chainTask, listenPort int) {
	if err := validateChainTask(task); err != nil {
		m.finish("failed", err.Error())
		return
	}
	if listenPort <= 0 || listenPort > 65535 {
		m.finish("failed", fmt.Sprintf("invalid chain listen port %d", listenPort))
		return
	}
	startAt, _ := time.Parse(time.RFC3339, task.StartAt)
	deadline := startAt.Add(time.Duration(task.DurationSec+chainGraceSec) * time.Second)
	sctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", listenPort))
	if err != nil {
		m.finish("failed", "chain listen: "+err.Error())
		return
	}
	defer ln.Close()
	go func() { // unblock Accept when the session ends
		<-sctx.Done()
		ln.Close()
	}()

	sess := &chainConnSet{}
	var inboundWG sync.WaitGroup
	inboundDone := make(chan struct{})
	var inboundCount atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			inboundWG.Add(1)
			go func(c net.Conn) {
				defer inboundWG.Done()
				// Only streams that pass the handshake count toward
				// completion: the listen port is reachable from the
				// internet, and random scanners must not be able to
				// "complete" a session that never carried data.
				if m.handleInbound(sctx, task, c, sess) {
					if inboundCount.Add(1) == chainStreams {
						close(inboundDone)
					}
				}
			}(conn)
		}
	}()

	if task.IsInitiator {
		go m.runInitiator(sctx, task, startAt, sess)
	} else {
		// A relay has nothing to do until data arrives, but flip to
		// running at start_at so the panel shows the phase.
		go func() {
			if d := time.Until(startAt); d > 0 {
				select {
				case <-time.After(d):
					m.setRunning()
				case <-sctx.Done():
				}
			} else {
				m.setRunning()
			}
		}()
	}

	select {
	case <-inboundDone:
		inboundWG.Wait()
		if errText := sess.getErr(); errText != "" {
			m.finish("failed", errText)
		} else {
			m.finish("done", "")
		}
	case <-sctx.Done():
		if ctx.Err() != nil { // parent cancelled: stop() already set the state
			m.finish("stopped", "")
		} else {
			m.finish("failed", "chain session timed out before all streams completed")
		}
	}
}

// chainConnSet tracks the onward connections a relay opens, so a
// teardown closes everything (kept minimal: conns close themselves
// at EOF; the set exists for future hard-abort needs). It also
// records the first hard error any leg hit, so a session whose
// streams all ended early because a dial failed is reported as
// failed rather than done.
type chainConnSet struct {
	mu    sync.Mutex
	conns []net.Conn
	err   string
}

func (s *chainConnSet) add(c net.Conn) {
	s.mu.Lock()
	s.conns = append(s.conns, c)
	s.mu.Unlock()
}

func (s *chainConnSet) setErr(err error) {
	s.mu.Lock()
	if s.err == "" {
		s.err = err.Error()
	}
	s.mu.Unlock()
}

func (s *chainConnSet) getErr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// runInitiator generates the stream: at start_at it dials the next
// hop chainStreams times and writes generated data at the session
// rate (split evenly across streams) for duration_sec.
func (m *chainManager) runInitiator(ctx context.Context, task *chainTask, startAt time.Time, sess *chainConnSet) {
	if d := time.Until(startAt); d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return
		}
	}
	m.setRunning()
	perStream := chainRateBytes(task.RateMbps) / chainStreams
	end := time.Now().Add(time.Duration(task.DurationSec) * time.Second)
	var wg sync.WaitGroup
	for i := 0; i < chainStreams; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := dialChain(ctx, task)
			if err != nil {
				sess.setErr(err)
				return
			}
			defer conn.Close()
			buf := make([]byte, chainChunkSize)
			_, _ = rand.Read(buf)
			p := &pacer{rate: perStream}
			for time.Now().Before(end) {
				select {
				case <-ctx.Done():
					return
				default:
				}
				n, err := conn.Write(buf)
				if n > 0 {
					m.tx.Add(uint64(n))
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

// handleInbound serves one accepted stream. It validates the
// handshake, then either discards (initiator: this is the ring
// coming back) or forwards onward with pacing (relay). It reports
// whether the stream was a genuine ring stream (handshake valid).
func (m *chainManager) handleInbound(ctx context.Context, task *chainTask, conn net.Conn, sess *chainConnSet) bool {
	defer conn.Close()
	br := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(chainDialRetryWindow))
	line, err := br.ReadString('\n')
	if err != nil || !validHandshake(line, task) {
		return false
	}
	if _, err := conn.Write([]byte("ok\n")); err != nil {
		return true
	}
	_ = conn.SetReadDeadline(time.Time{})

	if task.IsInitiator {
		// Discard and count until the last hop closes.
		n, _ := io.CopyBuffer(io.Discard, br, make([]byte, chainChunkSize))
		m.rx.Add(uint64(n))
		return true
	}

	// Relay: open the onward leg, then forward with pacing.
	onward, err := dialChain(ctx, task)
	if err != nil {
		sess.setErr(err)
		return true
	}
	defer onward.Close()
	sess.add(onward)
	perStream := chainRateBytes(task.RateMbps) / chainStreams
	p := &pacer{rate: perStream}
	buf := make([]byte, chainChunkSize)
	for {
		n, rerr := br.Read(buf)
		if n > 0 {
			m.rx.Add(uint64(n))
			off := 0
			for off < n {
				wn, werr := onward.Write(buf[off:n])
				if wn > 0 {
					off += wn
					m.tx.Add(uint64(wn))
					p.pace(wn)
				}
				if werr != nil {
					return true
				}
			}
		}
		if rerr != nil {
			return true // EOF or error: close onward (deferred) so the next hop sees EOF
		}
		select {
		case <-ctx.Done():
			return true
		default:
		}
	}
}

// dialChain dials the next hop and performs the sender side of the
// handshake, retrying the dial for up to chainDialRetryWindow (the
// next hop's listener opens when it receives the task, which can be
// a report interval after this node got its own).
func dialChain(ctx context.Context, task *chainTask) (net.Conn, error) {
	deadline := time.Now().Add(chainDialRetryWindow)
	var lastErr error
	for {
		d := net.Dialer{Timeout: 5 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", task.NextAddr)
		if err == nil {
			if err := chainHandshake(conn, task); err != nil {
				conn.Close()
				return nil, err // a bad handshake will not fix itself by retrying
			}
			return conn, nil
		}
		lastErr = err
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

func validHandshake(line string, task *chainTask) bool {
	f := strings.Fields(line)
	return len(f) == 3 && f[0] == "vpsmon-chain/1" && f[1] == task.SessionID && f[2] == task.Token
}
