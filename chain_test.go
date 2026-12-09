package main

import (
	"fmt"
	"math"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestChainSessionTotalBytes(t *testing.T) {
	// 40 Mbps for 5 s: one direction is 40e6/8*5 = 25 MB; up+down
	// combined must be exactly twice that.
	if got := chainSessionTotalBytes(40, 5); got != 50_000_000 {
		t.Errorf("chainSessionTotalBytes(40, 5) = %v, want 50000000", got)
	}
	if got := chainSessionTotalBytes(100, 60); got != 1_500_000_000 {
		t.Errorf("chainSessionTotalBytes(100, 60) = %v, want 1500000000", got)
	}
	if got := chainSessionTotalBytes(0, 60); got != 0 {
		t.Errorf("chainSessionTotalBytes(0, 60) = %v, want 0", got)
	}
	// Cross-check against the G figure the /chain page displays:
	// 10 Mbps for one hour is 9 G combined (2 * 1.25 MB/s * 3600 s).
	gotG := chainSessionTotalBytes(10, 3600) / bytesPerG
	if math.Abs(gotG-8.38) > 0.01 {
		t.Errorf("10 Mbps x 1h = %.4f G, want ~8.38 G", gotG)
	}
}

func TestValidateChainTask(t *testing.T) {
	good := &chainTask{
		SessionID: "s1", Token: "tok", RateMbps: 10, DurationSec: 60,
		StartAt: time.Now().Format(time.RFC3339), NextAddr: "127.0.0.1:2097",
		Desired: "running", DeadlineUnix: time.Now().Add(time.Minute).Unix(),
	}
	if err := validateChainTask(good); err != nil {
		t.Errorf("valid task rejected: %v", err)
	}
	bad := *good
	bad.RateMbps = 2000
	if err := validateChainTask(&bad); err == nil {
		t.Error("rate above cap accepted")
	}
	bad = *good
	bad.DurationSec = 90000
	if err := validateChainTask(&bad); err == nil {
		t.Error("duration above cap accepted")
	}
	bad = *good
	bad.NextAddr = ""
	if err := validateChainTask(&bad); err == nil {
		t.Error("empty next_addr accepted")
	}
	bad = *good
	bad.Desired = "sideways"
	if err := validateChainTask(&bad); err == nil {
		t.Error("unknown desired accepted")
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// findStatus returns one session's status from a manager snapshot.
func findStatus(m *chainManager, sessionID string) (chainStatus, bool) {
	for _, st := range m.snapshot() {
		if st.SessionID == sessionID {
			return st, true
		}
	}
	return chainStatus{}, false
}

// waitSessionState polls until every manager reports the session in
// the wanted state (or fails the test on timeout / failure state).
func waitSessionState(t *testing.T, mgrs []*chainManager, sessionID, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		all := true
		for _, m := range mgrs {
			st, ok := findStatus(m, sessionID)
			if !ok {
				all = false
				continue
			}
			if st.State == "failed" && want != "failed" {
				t.Fatalf("session %s failed: %s", sessionID, st.Error)
			}
			if st.State != want {
				all = false
			}
		}
		if all {
			return
		}
		if time.Now().After(deadline) {
			for i, m := range mgrs {
				st, _ := findStatus(m, sessionID)
				t.Logf("node%d session %s state=%s rx=%.2f MB tx=%.2f MB err=%s", i, sessionID,
					st.State, st.RXG*bytesPerG/1e6, st.TXG*bytesPerG/1e6, st.Error)
			}
			t.Fatalf("session %s did not reach state %q in time", sessionID, want)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func makeRingManagers(t *testing.T, n int) ([]*chainManager, []int) {
	t.Helper()
	ports := make([]int, n)
	mgrs := make([]*chainManager, n)
	for i := range mgrs {
		ports[i] = freeTCPPort(t)
		mgrs[i] = newChainManager()
		mgrs[i].setListenPort(ports[i])
	}
	return mgrs, ports
}

func ringTask(sessionID string, rateMbps float64, durSec int, start time.Time, initiator bool, nextPort int) *chainTask {
	return &chainTask{
		SessionID:    sessionID,
		Token:        "tok-" + sessionID,
		RateMbps:     rateMbps,
		DurationSec:  durSec,
		StartAt:      start.Format(time.RFC3339),
		IsInitiator:  initiator,
		NextAddr:     fmt.Sprintf("127.0.0.1:%d", nextPort),
		Desired:      "running",
		DeadlineUnix: start.Add(time.Duration(durSec) * time.Second).Unix(),
	}
}

func checkSessionTotals(t *testing.T, mgrs []*chainManager, sessionID string, wantBytes float64) {
	t.Helper()
	for i, m := range mgrs {
		st, ok := findStatus(m, sessionID)
		if !ok {
			t.Errorf("node%d: session %s missing from snapshot", i, sessionID)
			continue
		}
		rx := st.RXG * bytesPerG
		tx := st.TXG * bytesPerG
		t.Logf("node%d session %s rx=%.2f MB tx=%.2f MB (want ~%.1f MB each)", i, sessionID, rx/1e6, tx/1e6, wantBytes/1e6)
		if rx < wantBytes*0.7 || rx > wantBytes*1.3 {
			t.Errorf("node%d session %s rx %.0f bytes, want within 30%% of %.0f", i, sessionID, rx, wantBytes)
		}
		if tx < wantBytes*0.7 || tx > wantBytes*1.3 {
			t.Errorf("node%d session %s tx %.0f bytes, want within 30%% of %.0f", i, sessionID, tx, wantBytes)
		}
	}
}

// TestChainRingIntegration runs a real 3-node ring on localhost at
// the engine level: node0 initiates, node1 and node2 relay, node2's
// onward leg closes the ring back to node0. At 40 Mbps for 5 s every
// node must receive and send ~25 MB.
func TestChainRingIntegration(t *testing.T) {
	const (
		nodes    = 3
		rateMbps = 40.0
		durSec   = 5
	)
	wantBytes := chainRateBytes(rateMbps) * durSec // 25 MB per direction

	mgrs, ports := makeRingManagers(t, nodes)
	start := time.Now().Add(1 * time.Second)
	for i := range mgrs {
		mgrs[i].handleTasks([]*chainTask{
			ringTask("test-session", rateMbps, durSec, start, i == 0, ports[(i+1)%nodes]),
		})
	}

	waitSessionState(t, mgrs, "test-session", "done", 90*time.Second)
	checkSessionTotals(t, mgrs, "test-session", wantBytes)

	// The initiator sends what it generates and receives the same
	// stream back around the ring, so its rx and tx must match.
	st0, _ := findStatus(mgrs[0], "test-session")
	rx0, tx0 := st0.RXG*bytesPerG, st0.TXG*bytesPerG
	if math.Abs(rx0-tx0) > wantBytes*0.3 {
		t.Errorf("initiator rx %.0f vs tx %.0f differ by more than 30%% of %.0f", rx0, tx0, wantBytes)
	}
}

// TestChainTwoSessionsConcurrent runs TWO rings over the same
// three nodes and the same listen ports at once (sessions A and B
// at different rates). The shared listener must demultiplex the
// streams by session id, and each session must move its own
// rate*duration per direction.
func TestChainTwoSessionsConcurrent(t *testing.T) {
	const nodes = 3
	mgrs, ports := makeRingManagers(t, nodes)
	start := time.Now().Add(1 * time.Second)
	for i := range mgrs {
		mgrs[i].handleTasks([]*chainTask{
			ringTask("sess-a", 20, 6, start, i == 0, ports[(i+1)%nodes]),
			ringTask("sess-b", 30, 6, start, i == 0, ports[(i+1)%nodes]),
		})
	}

	waitSessionState(t, mgrs, "sess-a", "done", 90*time.Second)
	waitSessionState(t, mgrs, "sess-b", "done", 90*time.Second)
	checkSessionTotals(t, mgrs, "sess-a", chainRateBytes(20)*6) // 15 MB
	checkSessionTotals(t, mgrs, "sess-b", chainRateBytes(30)*6) // 22.5 MB
}

// TestChainPauseResume runs one ring with a pause in the middle.
// The duration counts active transmission only: 8 s at 20 Mbps must
// move ~20 MB per direction even though ~3 s of wall time in the
// middle is spent paused, during which the counters must (nearly)
// not move.
func TestChainPauseResume(t *testing.T) {
	const (
		nodes    = 3
		rateMbps = 20.0
		durSec   = 8
	)
	wantBytes := chainRateBytes(rateMbps) * durSec // 20 MB per direction

	mgrs, ports := makeRingManagers(t, nodes)
	start := time.Now().Add(1 * time.Second)
	send := func(mk func(i int) *chainTask) {
		for i := range mgrs {
			mgrs[i].handleTasks([]*chainTask{mk(i)})
		}
	}
	send(func(i int) *chainTask {
		return ringTask("sess-p", rateMbps, durSec, start, i == 0, ports[(i+1)%nodes])
	})

	// Let it run ~2 s of active time.
	waitSessionState(t, mgrs, "sess-p", "running", 30*time.Second)
	time.Sleep(2 * time.Second)

	// Pause everywhere, as the server would after folding the
	// interval: desired=paused, no deadline.
	send(func(i int) *chainTask {
		tk := ringTask("sess-p", rateMbps, durSec, start, i == 0, ports[(i+1)%nodes])
		tk.Desired = "paused"
		tk.DeadlineUnix = 0
		return tk
	})
	waitSessionState(t, mgrs, "sess-p", "paused", 30*time.Second)

	// While paused the counters must not move (beyond a trickle of
	// drain): compare two samples 1.5 s apart; the allowance is
	// 10% of one second's volume.
	oneSec := chainRateBytes(rateMbps)
	before := make([]float64, nodes)
	for i, m := range mgrs {
		st, _ := findStatus(m, "sess-p")
		before[i] = (st.RXG + st.TXG) * bytesPerG
	}
	time.Sleep(1500 * time.Millisecond)
	for i, m := range mgrs {
		st, _ := findStatus(m, "sess-p")
		moved := (st.RXG+st.TXG)*bytesPerG - before[i]
		t.Logf("node%d moved %.3f MB during pause (allowance %.3f MB)", i, moved/1e6, 0.1*oneSec/1e6)
		if moved > 0.1*oneSec {
			t.Errorf("node%d moved %.0f bytes while paused, want < %.0f", i, moved, 0.1*oneSec)
		}
	}
	// Total paused wall time so far is ~3.5 s; keep the overall
	// shape (resume after roughly 3 s paused). Resume with a fresh
	// deadline: now + the remaining active time (8 s minus the
	// ~2 s already run — approximated as 6 s; the 30% tolerance
	// absorbs the approximation).
	resumeAt := time.Now()
	send(func(i int) *chainTask {
		tk := ringTask("sess-p", rateMbps, durSec, start, i == 0, ports[(i+1)%nodes])
		tk.DeadlineUnix = resumeAt.Add(6 * time.Second).Unix()
		return tk
	})

	waitSessionState(t, mgrs, "sess-p", "done", 90*time.Second)
	checkSessionTotals(t, mgrs, "sess-p", wantBytes)
}

// TestChainSessionAccounting checks the server-side pause/resume
// bookkeeping: pausing folds the running interval into the
// accumulator, resuming sets a new deadline, the phase turns done
// exactly when the active elapsed reaches the duration, and
// stopping deletes the session and leaves a tombstone that shows
// up in chain_stops.
func TestChainSessionAccounting(t *testing.T) {
	t0 := time.Now().Add(-time.Minute) // start_at in the past: running since t0
	s := &chainSessionState{
		ID:           "acct",
		DurationSec:  100,
		StartAt:      t0,
		RunStartedAt: t0,
		Members:      []string{"n1", "n2"},
		Addrs:        map[string]string{"n1": "127.0.0.1:1", "n2": "127.0.0.1:2"},
	}
	if got := s.activeElapsed(t0.Add(30 * time.Second)); math.Abs(got-30) > 0.001 {
		t.Errorf("activeElapsed after 30 s = %v, want 30", got)
	}
	if ph := s.phase(t0.Add(30 * time.Second)); ph != "running" {
		t.Errorf("phase at 30 s = %q, want running", ph)
	}
	if dl := s.deadline(); !dl.Equal(t0.Add(100 * time.Second)) {
		t.Errorf("deadline = %v, want %v", dl, t0.Add(100*time.Second))
	}

	// Pause at t0+30: the interval folds into the accumulator and
	// time stops counting.
	s.pause(t0.Add(30 * time.Second))
	if !s.Paused || s.AccumulatedActiveSec != 30 {
		t.Errorf("after pause: paused=%v accumulated=%v, want true/30", s.Paused, s.AccumulatedActiveSec)
	}
	if got := s.activeElapsed(t0.Add(9999 * time.Second)); got != 30 {
		t.Errorf("activeElapsed while paused = %v, want 30", got)
	}
	if ph := s.phase(t0.Add(9999 * time.Second)); ph != "paused" {
		t.Errorf("phase while paused = %q, want paused", ph)
	}

	// Resume at t1: a new interval opens, deadline = t1 + 70 s.
	t1 := t0.Add(5000 * time.Second)
	s.resume(t1)
	if s.Paused {
		t.Fatal("session still paused after resume")
	}
	if dl := s.deadline(); !dl.Equal(t1.Add(70 * time.Second)) {
		t.Errorf("deadline after resume = %v, want %v", dl, t1.Add(70*time.Second))
	}
	if ph := s.phase(t1.Add(69 * time.Second)); ph != "running" {
		t.Errorf("phase 1 s before completion = %q, want running", ph)
	}
	if ph := s.phase(t1.Add(70 * time.Second)); ph != "done" {
		t.Errorf("phase at completion = %q, want done", ph)
	}

	// Stop: the session disappears from the set at once and the
	// tombstone is handed to members as a chain stop.
	app := &App{
		chainSessions:   map[string]*chainSessionState{"acct": s, "other": {ID: "other"}},
		chainTombstones: map[string]time.Time{},
		chainFile:       filepath.Join(t.TempDir(), "chain-session.json"),
	}
	app.stopChainSession("acct")
	if _, ok := app.chainSessions["acct"]; ok {
		t.Error("stopped session still in the set")
	}
	if _, ok := app.chainSessions["other"]; !ok {
		t.Error("unrelated session removed by stop")
	}
	resp := app.chainResponseFor("n1")
	found := false
	for _, id := range resp.ChainStops {
		if id == "acct" {
			found = true
		}
	}
	if !found {
		t.Errorf("chain_stops = %v, want it to contain %q", resp.ChainStops, "acct")
	}
}
