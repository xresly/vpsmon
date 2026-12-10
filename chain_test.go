package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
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
	start := time.Now()
	good := &chainTask{
		SessionID: "s1", Token: "tok", RateMbps: 10,
		StartAt: start.Format(time.RFC3339), NextAddr: "127.0.0.1:2097",
		Desired: "running", DeadlineUnix: start.Add(time.Minute).Unix(),
	}
	if err := validateChainTask(good); err != nil {
		t.Errorf("valid task rejected: %v", err)
	}
	// A paused (waiting) task needs no deadline.
	paused := *good
	paused.Desired = "paused"
	paused.DeadlineUnix = 0
	if err := validateChainTask(&paused); err != nil {
		t.Errorf("valid paused task rejected: %v", err)
	}
	bad := *good
	bad.RateMbps = 2000
	if err := validateChainTask(&bad); err == nil {
		t.Error("rate above cap accepted")
	}
	bad = *good
	bad.DeadlineUnix = start.Add(90000 * time.Second).Unix()
	if err := validateChainTask(&bad); err == nil {
		t.Error("segment longer than a day accepted")
	}
	bad = *good
	bad.DeadlineUnix = 0
	if err := validateChainTask(&bad); err == nil {
		t.Error("running task without deadline accepted")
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
	// Line mode: the sink legitimately has no next hop.
	sink := *good
	sink.Mode = "line"
	sink.IsSink = true
	sink.NextAddr = ""
	if err := validateChainTask(&sink); err != nil {
		t.Errorf("valid line sink task rejected: %v", err)
	}
	// A line initiator still needs its next hop.
	bad = sink
	bad.IsSink = false
	bad.IsInitiator = true
	if err := validateChainTask(&bad); err == nil {
		t.Error("line initiator without next_addr accepted")
	}
	// A sink only exists at the end of a line.
	bad = sink
	bad.Mode = "ring"
	if err := validateChainTask(&bad); err == nil {
		t.Error("sink in ring mode accepted")
	}
	// No node is both ends of the path.
	bad = sink
	bad.IsInitiator = true
	if err := validateChainTask(&bad); err == nil {
		t.Error("initiator+sink task accepted")
	}
	bad = *good
	bad.Mode = "circle"
	if err := validateChainTask(&bad); err == nil {
		t.Error("unknown mode accepted")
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

// ringTask builds the task the server would send for one window
// segment starting at start and ending durSec later.
func ringTask(sessionID string, rateMbps float64, durSec int, start time.Time, initiator bool, nextPort int) *chainTask {
	return &chainTask{
		SessionID:    sessionID,
		Token:        "tok-" + sessionID,
		RateMbps:     rateMbps,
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

// TestChainPauseResume runs one ring whose segment is suspended
// mid-window and resumed with a later deadline (the engine-level
// mechanism behind both the manual pause override and the gap
// between two windows). The counters must (nearly) not move while
// suspended, and the segment total is governed by the deadlines,
// not the wall clock.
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

	// Suspend everywhere: desired=paused, no deadline.
	send(func(i int) *chainTask {
		tk := ringTask("sess-p", rateMbps, durSec, start, i == 0, ports[(i+1)%nodes])
		tk.Desired = "paused"
		tk.DeadlineUnix = 0
		return tk
	})
	waitSessionState(t, mgrs, "sess-p", "paused", 30*time.Second)

	// While suspended the counters must not move (beyond a trickle
	// of drain): compare two samples 1.5 s apart; the allowance is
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
	// Resume with a fresh deadline: now + the remaining active
	// time (8 s minus the ~2 s already run — approximated as 6 s;
	// the 30% tolerance absorbs the approximation).
	resumeAt := time.Now()
	send(func(i int) *chainTask {
		tk := ringTask("sess-p", rateMbps, durSec, start, i == 0, ports[(i+1)%nodes])
		tk.DeadlineUnix = resumeAt.Add(6 * time.Second).Unix()
		return tk
	})

	waitSessionState(t, mgrs, "sess-p", "done", 90*time.Second)
	checkSessionTotals(t, mgrs, "sess-p", wantBytes)
}

// TestChainWindowRevival drives one session through two windows
// with a waiting gap between them, the way the server does for a
// recurring schedule: window 1 runs to completion, paused tasks
// follow (the run must revive from done into waiting, counters
// frozen), then window 2's task revives it again and the totals
// accumulate across both windows.
func TestChainWindowRevival(t *testing.T) {
	const (
		nodes    = 3
		rateMbps = 20.0
		winSec   = 3
	)
	winBytes := chainRateBytes(rateMbps) * winSec // 7.5 MB per direction per window

	mgrs, ports := makeRingManagers(t, nodes)
	send := func(mk func(i int) *chainTask) {
		for i := range mgrs {
			mgrs[i].handleTasks([]*chainTask{mk(i)})
		}
	}
	totals := func() []float64 {
		out := make([]float64, nodes)
		for i, m := range mgrs {
			st, _ := findStatus(m, "sess-w")
			out[i] = (st.RXG + st.TXG) * bytesPerG
		}
		return out
	}

	// Window 1.
	w1 := time.Now()
	send(func(i int) *chainTask {
		return ringTask("sess-w", rateMbps, winSec, w1, i == 0, ports[(i+1)%nodes])
	})
	waitSessionState(t, mgrs, "sess-w", "done", 60*time.Second)
	checkSessionTotals(t, mgrs, "sess-w", winBytes)
	afterW1 := totals()

	// Between windows the server sends desired=paused: the done
	// runs must revive into waiting (not disappear, not fail).
	send(func(i int) *chainTask {
		tk := ringTask("sess-w", rateMbps, winSec, w1, i == 0, ports[(i+1)%nodes])
		tk.Desired = "paused"
		tk.DeadlineUnix = 0
		return tk
	})
	waitSessionState(t, mgrs, "sess-w", "waiting", 30*time.Second)

	// Counters stay frozen during the gap.
	gapBefore := totals()
	time.Sleep(2 * time.Second)
	gapAfter := totals()
	for i := range mgrs {
		moved := gapAfter[i] - gapBefore[i]
		t.Logf("node%d moved %.3f MB during the waiting gap", i, moved/1e6)
		if moved > 0.1*chainRateBytes(rateMbps) {
			t.Errorf("node%d moved %.0f bytes while waiting, want < %.0f", i, moved, 0.1*chainRateBytes(rateMbps))
		}
	}

	// Window 2: same session, fresh window — the runs revive and
	// the totals accumulate to two windows' worth.
	w2 := time.Now()
	send(func(i int) *chainTask {
		return ringTask("sess-w", rateMbps, winSec, w2, i == 0, ports[(i+1)%nodes])
	})
	waitSessionState(t, mgrs, "sess-w", "running", 30*time.Second)
	waitSessionState(t, mgrs, "sess-w", "done", 60*time.Second)
	checkSessionTotals(t, mgrs, "sess-w", 2*winBytes)
	final := totals()
	for i := range mgrs {
		if final[i] < afterW1[i]*1.4 {
			t.Errorf("node%d total %.2f MB after window 2, want clearly more than window 1 alone (%.2f MB)", i, final[i]/1e6, afterW1[i]/1e6)
		}
	}
}

// TestChainScheduleMath checks the server's weekly window math in
// a fixed zone: same-day and overnight windows, weekday subsets,
// next-start search, the manual pause override, and the per-window
// total for an overnight window.
func TestChainScheduleMath(t *testing.T) {
	loc := time.FixedZone("TST", 9*60*60)
	at := func(y int, mo time.Month, d, h, mi int) time.Time {
		return time.Date(y, mo, d, h, mi, 0, 0, loc)
	}
	// 2026-12-07 is a Monday; 12-08 Tue, 12-11 Fri, 12-14 Mon.
	all := []int{1, 2, 3, 4, 5, 6, 7}

	// (a) Same-day window 09:00-17:00, every day.
	s := &chainSessionState{StartMin: 9 * 60, EndMin: 17 * 60, Weekdays: all}
	if st, en, ok := s.windowAt(at(2026, 12, 7, 10, 0)); !ok || !st.Equal(at(2026, 12, 7, 9, 0)) || !en.Equal(at(2026, 12, 7, 17, 0)) {
		t.Errorf("Mon 10:00 window = %v..%v ok=%v, want Mon 09:00..17:00", st, en, ok)
	}
	if ph := s.phase(at(2026, 12, 7, 10, 0)); ph != "running" {
		t.Errorf("phase Mon 10:00 = %q, want running", ph)
	}
	if _, _, ok := s.windowAt(at(2026, 12, 7, 18, 0)); ok {
		t.Error("Mon 18:00 reported inside the 09:00-17:00 window")
	}
	if ph := s.phase(at(2026, 12, 7, 18, 0)); ph != "waiting" {
		t.Errorf("phase Mon 18:00 = %q, want waiting", ph)
	}
	if ns := s.nextStart(at(2026, 12, 7, 18, 0)); !ns.Equal(at(2026, 12, 8, 9, 0)) {
		t.Errorf("nextStart Mon 18:00 = %v, want Tue 09:00", ns)
	}
	if ns := s.nextStart(at(2026, 12, 7, 8, 0)); !ns.Equal(at(2026, 12, 7, 9, 0)) {
		t.Errorf("nextStart Mon 08:00 = %v, want Mon 09:00", ns)
	}
	// Window start itself is inside; the end itself is not.
	if _, _, ok := s.windowAt(at(2026, 12, 7, 9, 0)); !ok {
		t.Error("Mon 09:00 (window start) not inside window")
	}
	if _, _, ok := s.windowAt(at(2026, 12, 7, 17, 0)); ok {
		t.Error("Mon 17:00 (window end) reported inside window")
	}

	// (b) Overnight window Mondays 23:00-02:00.
	o := &chainSessionState{StartMin: 23 * 60, EndMin: 2 * 60, Weekdays: []int{1}}
	if got := o.windowLenMin(); got != 180 {
		t.Errorf("overnight windowLenMin = %d, want 180", got)
	}
	if st, en, ok := o.windowAt(at(2026, 12, 8, 1, 0)); !ok || !st.Equal(at(2026, 12, 7, 23, 0)) || !en.Equal(at(2026, 12, 8, 2, 0)) {
		t.Errorf("Tue 01:00 window = %v..%v ok=%v, want Mon 23:00..Tue 02:00", st, en, ok)
	}
	if ph := o.phase(at(2026, 12, 8, 1, 0)); ph != "running" {
		t.Errorf("phase Tue 01:00 = %q, want running", ph)
	}
	if _, _, ok := o.windowAt(at(2026, 12, 8, 23, 30)); ok {
		t.Error("Tue 23:30 reported inside the Monday overnight window")
	}
	if _, en, ok := o.windowAt(at(2026, 12, 7, 23, 30)); !ok || !en.Equal(at(2026, 12, 8, 2, 0)) {
		t.Errorf("Mon 23:30 window end = %v ok=%v, want Tue 02:00", en, ok)
	}
	if ns := o.nextStart(at(2026, 12, 7, 22, 0)); !ns.Equal(at(2026, 12, 7, 23, 0)) {
		t.Errorf("nextStart Mon 22:00 = %v, want Mon 23:00", ns)
	}

	// (c) Weekday subset: Mondays only, 09:00-10:00. From Friday
	// noon the next start is the coming Monday.
	sub := &chainSessionState{StartMin: 9 * 60, EndMin: 10 * 60, Weekdays: []int{1}}
	if ns := sub.nextStart(at(2026, 12, 11, 12, 0)); !ns.Equal(at(2026, 12, 14, 9, 0)) {
		t.Errorf("nextStart Fri 12:00 (Mon only) = %v, want Mon 2026-12-14 09:00", ns)
	}
	if _, _, ok := sub.windowAt(at(2026, 12, 9, 9, 30)); ok {
		t.Error("Wed 09:30 reported inside a Monday-only window")
	}

	// (d) The manual pause override wins over an in-window moment,
	// both in the phase and in the dispatched task.
	p := &chainSessionState{
		ID: "p", RateMbps: 10, StartMin: 0, EndMin: 23*60 + 59, Weekdays: all,
		Members: []string{"n1", "n2"},
		Addrs:   map[string]string{"n1": "127.0.0.1:1", "n2": "127.0.0.1:2"},
	}
	p.ManualPaused = true
	if ph := p.phase(at(2026, 12, 7, 10, 0)); ph != "paused" {
		t.Errorf("phase with manual pause in-window = %q, want paused", ph)
	}
	app := &App{
		chainSessions:   map[string]*chainSessionState{"p": p},
		chainTombstones: map[string]time.Time{},
	}
	resp := app.chainResponseFor("n1")
	if len(resp.ChainTasks) != 1 || resp.ChainTasks[0].Desired != "paused" {
		t.Errorf("tasks with manual pause = %+v, want one paused task", resp.ChainTasks)
	}
	p.ManualPaused = false
	resp = app.chainResponseFor("n1")
	if len(resp.ChainTasks) != 1 {
		t.Fatalf("tasks after resume = %+v, want one task", resp.ChainTasks)
	}
	// (e) Per-window total for the 3 h overnight window at 10 Mbps.
	if got := chainSessionTotalBytes(10, o.windowLenMin()*60); got != 27_000_000_000 {
		t.Errorf("10 Mbps x 3h window total = %v bytes, want 27000000000", got)
	}
}

// TestChainStopDeletesSession: stopping removes the session from
// the set at once and the tombstone is handed to members as a
// chain stop.
func TestChainStopDeletesSession(t *testing.T) {
	s := &chainSessionState{
		ID: "stopme", RateMbps: 10, StartMin: 60, EndMin: 120, Weekdays: []int{1, 2, 3, 4, 5, 6, 7},
		Members: []string{"n1", "n2"},
		Addrs:   map[string]string{"n1": "127.0.0.1:1", "n2": "127.0.0.1:2"},
	}
	app := &App{
		chainSessions:   map[string]*chainSessionState{"stopme": s, "other": {ID: "other"}},
		chainTombstones: map[string]time.Time{},
		chainFile:       filepath.Join(t.TempDir(), "chain-session.json"),
	}
	app.stopChainSession("stopme")
	if _, ok := app.chainSessions["stopme"]; ok {
		t.Error("stopped session still in the set")
	}
	if _, ok := app.chainSessions["other"]; !ok {
		t.Error("unrelated session removed by stop")
	}
	resp := app.chainResponseFor("n1")
	found := false
	for _, id := range resp.ChainStops {
		if id == "stopme" {
			found = true
		}
	}
	if !found {
		t.Errorf("chain_stops = %v, want it to contain %q", resp.ChainStops, "stopme")
	}
	// The persisted set no longer contains the stopped session.
	app2 := &App{
		chainSessions:   map[string]*chainSessionState{},
		chainTombstones: map[string]time.Time{},
		chainFile:       app.chainFile,
	}
	app2.loadChainSessions()
	if _, ok := app2.chainSessions["stopme"]; ok {
		t.Error("stopped session restored from disk")
	}
}

// waitRunState polls one manager until the session reaches the
// wanted state (or fails the test on timeout).
func waitRunState(t *testing.T, m *chainManager, sessionID, want string, timeout time.Duration) chainStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		st, ok := findStatus(m, sessionID)
		if ok && st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %s state = %q (err %q), want %q within %v", sessionID, st.State, st.Error, want, timeout)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestChainFailedSegmentRecoverySameWindow mirrors the production
// failure of 2026-12-10: a window opens while the initiator's next
// hop is unreachable (there: host firewalls silently dropping the
// chain port). The generators exhaust their dial retries and the
// run fails; the server keeps dispatching the same window's task,
// and once the obstruction clears, the revived run must generate
// again FOR THE SAME DEADLINE — before the fix, the spawn guard
// (deadline must be after spawnDeadline) pinned it at zero bytes
// for the rest of the window.
func TestChainFailedSegmentRecoverySameWindow(t *testing.T) {
	oldRetry := chainDialRetryWindow
	chainDialRetryWindow = 3 * time.Second
	defer func() { chainDialRetryWindow = oldRetry }()

	const (
		nodes    = 2
		rateMbps = 40.0
		winSec   = 30
	)
	mgrs, ports := makeRingManagers(t, nodes)
	dead := freeTCPPort(t) // nothing listens here: every dial is refused
	start := time.Now().Add(1 * time.Second)

	// Phase 1: the initiator's next hop is the dead port.
	mgrs[0].handleTasks([]*chainTask{ringTask("sess-f", rateMbps, winSec, start, true, dead)})
	mgrs[1].handleTasks([]*chainTask{ringTask("sess-f", rateMbps, winSec, start, false, ports[0])})
	st := waitRunState(t, mgrs[0], "sess-f", "failed", 25*time.Second)
	t.Logf("phase 1: initiator failed as expected: %s", st.Error)

	// Phase 2: the obstruction clears — the server re-dispatches
	// the SAME window (same start, same deadline); only the
	// initiator's next_addr now reaches the live relay.
	mgrs[0].handleTasks([]*chainTask{ringTask("sess-f", rateMbps, winSec, start, true, ports[1])})
	mgrs[1].handleTasks([]*chainTask{ringTask("sess-f", rateMbps, winSec, start, false, ports[0])})

	deadline := time.Now().Add(20 * time.Second)
	for {
		stI, _ := findStatus(mgrs[0], "sess-f")
		stR, _ := findStatus(mgrs[1], "sess-f")
		if stI.TXG*bytesPerG > 0 && stR.RXG*bytesPerG > 0 {
			t.Logf("phase 2: initiator state=%s tx=%.2f MB rx=%.2f MB; relay rx=%.2f MB tx=%.2f MB",
				stI.State, stI.TXG*bytesPerG/1e6, stI.RXG*bytesPerG/1e6,
				stR.RXG*bytesPerG/1e6, stR.TXG*bytesPerG/1e6)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("revived run moved no traffic within the same window: initiator %+v, relay %+v", stI, stR)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestChainDoneNotRespawnedSameDeadline guards the other side of
// the spawn marker: a segment that ran to completion ("done") must
// not generate again when the server re-delivers the same window's
// task — only failed segments may retry a window.
func TestChainDoneNotRespawnedSameDeadline(t *testing.T) {
	const (
		nodes    = 2
		rateMbps = 40.0
		winSec   = 3
	)
	mgrs, ports := makeRingManagers(t, nodes)
	start := time.Now().Add(1 * time.Second)
	send := func() {
		for i := range mgrs {
			mgrs[i].handleTasks([]*chainTask{
				ringTask("sess-d", rateMbps, winSec, start, i == 0, ports[(i+1)%nodes]),
			})
		}
	}
	send()
	waitSessionState(t, mgrs, "sess-d", "done", 60*time.Second)

	before := make([]chainStatus, nodes)
	for i, m := range mgrs {
		before[i], _ = findStatus(m, "sess-d")
	}
	// Re-deliver the identical (now past-deadline) task.
	send()
	time.Sleep(2500 * time.Millisecond)
	for i, m := range mgrs {
		st, _ := findStatus(m, "sess-d")
		if st.State != "done" {
			t.Errorf("node%d state = %q after same-window re-delivery, want done", i, st.State)
		}
		if st.TXG != before[i].TXG || st.RXG != before[i].RXG {
			t.Errorf("node%d counters moved after done: rx %.0f -> %.0f, tx %.0f -> %.0f bytes",
				i, before[i].RXG*bytesPerG, st.RXG*bytesPerG, before[i].TXG*bytesPerG, st.TXG*bytesPerG)
		}
	}
}

// TestChainRelayFailedRevivalAccepts checks the relay side of a
// mid-window failure: a relay whose onward leg failed (setFail via
// serveInbound in production; induced directly here) rejects
// handshakes while failed, and after a same-window revival task it
// accepts streams again. Relays hold no generator state, so
// revival through applyTask is all they need.
func TestChainRelayFailedRevivalAccepts(t *testing.T) {
	oldRetry := chainDialRetryWindow
	chainDialRetryWindow = 1500 * time.Millisecond
	defer func() { chainDialRetryWindow = oldRetry }()

	mgrs, ports := makeRingManagers(t, 2)
	start := time.Now().Add(1 * time.Second)
	const winSec = 60
	relayTask := func() *chainTask {
		return ringTask("sess-rf", 10, winSec, start, false, ports[0])
	}
	mgrs[1].handleTasks([]*chainTask{relayTask()})
	waitRunState(t, mgrs[1], "sess-rf", "running", 15*time.Second)

	// Fail the relay the way a dead onward hop does.
	mgrs[1].mu.Lock()
	run := mgrs[1].runs["sess-rf"]
	mgrs[1].mu.Unlock()
	if run == nil {
		t.Fatal("relay run missing")
	}
	run.setFail(fmt.Errorf("dial next hop: connection refused (test-induced)"))
	waitRunState(t, mgrs[1], "sess-rf", "failed", 15*time.Second)

	probe := &chainTask{
		SessionID: "sess-rf", Token: "tok-sess-rf",
		NextAddr: fmt.Sprintf("127.0.0.1:%d", ports[1]),
	}
	if conn, err := dialChain(context.Background(), probe); err == nil {
		conn.Close()
		t.Fatal("handshake accepted while the relay run was failed")
	}

	// Revival with the same window's task: the relay must accept
	// streams again.
	mgrs[1].handleTasks([]*chainTask{relayTask()})
	waitRunState(t, mgrs[1], "sess-rf", "running", 15*time.Second)
	conn, err := dialChain(context.Background(), probe)
	if err != nil {
		t.Fatalf("handshake after revival: %v", err)
	}
	conn.Close()
}

// TestChainPauseResumeSameWindow covers the manual pause/resume
// path within one window: the operator pauses mid-window (the
// generators are cancelled without finishLocked running) and
// resumes while the window is still open, so the server
// re-dispatches the SAME window — same start, same deadline.
// Before the fix, the pause settle kept the segment's spawn
// marker, the spawn guard (deadline must be after spawnDeadline)
// rejected the same deadline, and the resumed session showed
// running but moved no traffic until the window ended.
func TestChainPauseResumeSameWindow(t *testing.T) {
	const (
		nodes    = 3
		rateMbps = 20.0
		winSec   = 30 // comfortably ahead: the whole test stays inside the window
	)
	mgrs, ports := makeRingManagers(t, nodes)
	start := time.Now().Add(1 * time.Second)
	send := func(mk func(i int) *chainTask) {
		for i := range mgrs {
			mgrs[i].handleTasks([]*chainTask{mk(i)})
		}
	}
	totals := func() [][2]float64 { // per node: {rx, tx} in bytes
		out := make([][2]float64, nodes)
		for i, m := range mgrs {
			st, _ := findStatus(m, "sess-pr")
			out[i] = [2]float64{st.RXG * bytesPerG, st.TXG * bytesPerG}
		}
		return out
	}
	logTotals := func(stage string, tt [][2]float64) {
		for i, v := range tt {
			t.Logf("%s: node%d rx=%.2f MB tx=%.2f MB", stage, i, v[0]/1e6, v[1]/1e6)
		}
	}

	// Window segment starts; let traffic flow ~2 s.
	send(func(i int) *chainTask {
		return ringTask("sess-pr", rateMbps, winSec, start, i == 0, ports[(i+1)%nodes])
	})
	waitSessionState(t, mgrs, "sess-pr", "running", 30*time.Second)
	time.Sleep(2 * time.Second)
	before := totals()
	logTotals("before pause", before)
	if before[0][1] <= 0 {
		t.Fatalf("initiator sent nothing before pause: tx=%.0f bytes", before[0][1])
	}
	for i := 1; i < nodes; i++ {
		if before[i][0] <= 0 {
			t.Fatalf("relay node%d received nothing before pause: rx=%.0f bytes", i, before[i][0])
		}
	}

	// Manual pause everywhere: desired=paused, no deadline.
	send(func(i int) *chainTask {
		tk := ringTask("sess-pr", rateMbps, winSec, start, i == 0, ports[(i+1)%nodes])
		tk.Desired = "paused"
		tk.DeadlineUnix = 0
		return tk
	})
	waitSessionState(t, mgrs, "sess-pr", "paused", 30*time.Second)

	// Once settled into paused, the counters must be frozen.
	frozen := totals()
	time.Sleep(1200 * time.Millisecond)
	still := totals()
	for i := range mgrs {
		moved := (still[i][0] + still[i][1]) - (frozen[i][0] + frozen[i][1])
		t.Logf("node%d moved %.0f bytes while paused", i, moved)
		if moved != 0 {
			t.Errorf("node%d counters moved %.0f bytes while paused, want frozen", i, moved)
		}
	}
	logTotals("frozen", frozen)

	// Resume with the SAME window: identical task (same start,
	// same deadline) but desired=running. Traffic must flow
	// again within a few seconds, still inside the window.
	send(func(i int) *chainTask {
		return ringTask("sess-pr", rateMbps, winSec, start, i == 0, ports[(i+1)%nodes])
	})
	waitSessionState(t, mgrs, "sess-pr", "running", 15*time.Second)
	deadline := time.Now().Add(6 * time.Second)
	for {
		after := totals()
		grew := true
		for i := range mgrs {
			if after[i][0]+after[i][1] <= frozen[i][0]+frozen[i][1] {
				grew = false
			}
		}
		if grew {
			logTotals("after resume", after)
			break
		}
		if time.Now().After(deadline) {
			logTotals("after resume (timed out)", after)
			t.Fatal("counters did not grow after same-window resume")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestChainInitiatorRXVisibleMidWindow checks that the initiator's
// rx counter grows while the segment is still mid-window (streams
// open, deadline far away): the stream coming back around the ring
// must be accounted chunk by chunk as it is read, not in one lump
// when the streams close at the deadline. Before the fix the panel
// showed the initiator at rx=0 for the whole window, so a closed
// ring was indistinguishable from a broken one.
func TestChainInitiatorRXVisibleMidWindow(t *testing.T) {
	const (
		nodes    = 2
		rateMbps = 40.0
		durSec   = 30 // long window: the assertions below run mid-segment
	)
	mgrs, ports := makeRingManagers(t, nodes)
	start := time.Now().Add(1 * time.Second)
	for i := range mgrs {
		mgrs[i].handleTasks([]*chainTask{
			ringTask("test-midwindow", rateMbps, durSec, start, i == 0, ports[(i+1)%nodes]),
		})
	}
	waitSessionState(t, mgrs, "test-midwindow", "running", 30*time.Second)

	// Poll while the segment is mid-window: the initiator must
	// already report received bytes from the returning stream.
	deadline := time.Now().Add(15 * time.Second)
	for {
		st, ok := findStatus(mgrs[0], "test-midwindow")
		if !ok {
			t.Fatal("initiator session missing from snapshot")
		}
		if st.State != "running" {
			t.Fatalf("segment left the running state before the mid-window check: %s (err=%s)", st.State, st.Error)
		}
		rx := st.RXG * bytesPerG
		if rx > 0 {
			t.Logf("initiator mid-window rx = %.2f MB (tx = %.2f MB)", rx/1e6, st.TXG*bytesPerG/1e6)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("initiator rx still 0 mid-window (tx %.2f MB)", st.TXG*bytesPerG/1e6)
		}
		time.Sleep(200 * time.Millisecond)
	}

	// Stop the session so the test does not sit out the window.
	for _, m := range mgrs {
		m.handleStops([]string{"test-midwindow"})
	}
}

// TestChainRingReformsAfterPeerRestart mirrors the second
// production failure of 2026-12-10: mid-window, a relay's vpsmon
// was restarted for an unrelated config change, severing its
// streams. The initiator's generators died on write errors and
// its returning streams EOF'd — and the run declared "done"
// almost an hour before the deadline, because the initiator's
// completion condition (unlike the relay's) had no deadline gate.
// The done marker then blocked regeneration, so the whole ring
// sat frozen for the rest of the window. Streams ending early
// must be an early-ended segment, not completion: the initiator
// may only finish "done" at the deadline, and within the window
// the ring must re-form and traffic must resume.
func TestChainRingReformsAfterPeerRestart(t *testing.T) {
	const (
		nodes    = 2
		rateMbps = 40.0
		winSec   = 24
	)
	mgrs, ports := makeRingManagers(t, nodes)
	start := time.Now().Add(1 * time.Second)
	for i := range mgrs {
		mgrs[i].handleTasks([]*chainTask{
			ringTask("sess-reform", rateMbps, winSec, start, i == 0, ports[(i+1)%nodes]),
		})
	}
	waitSessionState(t, mgrs, "sess-reform", "running", 30*time.Second)
	winDeadline := start.Add(winSec * time.Second)

	// Let real traffic flow.
	flowDeadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := findStatus(mgrs[0], "sess-reform")
		if st.TXG*bytesPerG > 1e6 {
			break
		}
		if time.Now().After(flowDeadline) {
			t.Fatalf("no traffic before the simulated restart: %+v", st)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Simulate the relay's vpsmon restarting: every one of its
	// streams is severed, while its run and the shared listener
	// stay up (from the initiator's side this is exactly what a
	// peer restart looks like).
	mgrs[1].mu.Lock()
	relayRun := mgrs[1].runs["sess-reform"]
	mgrs[1].mu.Unlock()
	if relayRun == nil {
		t.Fatal("relay run missing")
	}
	relayRun.closeConns()

	// Give the collapse a moment to settle (generators dying on
	// write errors, returning streams draining), then take the
	// baseline the re-formed ring must beat.
	time.Sleep(1500 * time.Millisecond)
	baseI, _ := findStatus(mgrs[0], "sess-reform")
	baseR, _ := findStatus(mgrs[1], "sess-reform")
	if baseI.State == "done" {
		t.Fatalf("initiator settled in done mid-window after the peer restart (tx=%.2f MB)", baseI.TXG*bytesPerG/1e6)
	}

	// The ring must re-form inside the same window: initiator tx
	// and relay rx resume growing, and the initiator must never
	// sit in "done" before the deadline.
	pollDeadline := time.Now().Add(12 * time.Second)
	for {
		stI, _ := findStatus(mgrs[0], "sess-reform")
		stR, _ := findStatus(mgrs[1], "sess-reform")
		if stI.State == "done" && time.Now().Before(winDeadline) {
			t.Fatal("initiator reached done before the deadline after the peer restart")
		}
		if stI.TXG*bytesPerG > baseI.TXG*bytesPerG+0.3e6 &&
			stR.RXG*bytesPerG > baseR.RXG*bytesPerG+0.3e6 {
			t.Logf("ring re-formed mid-window: initiator tx %.2f -> %.2f MB, relay rx %.2f -> %.2f MB",
				baseI.TXG*bytesPerG/1e6, stI.TXG*bytesPerG/1e6,
				baseR.RXG*bytesPerG/1e6, stR.RXG*bytesPerG/1e6)
			break
		}
		if time.Now().After(pollDeadline) {
			t.Fatalf("ring did not re-form within the window: initiator %+v, relay %+v (baselines: initiator tx %.2f MB, relay rx %.2f MB)",
				stI, stR, baseI.TXG*bytesPerG/1e6, baseR.RXG*bytesPerG/1e6)
		}
		time.Sleep(200 * time.Millisecond)
	}

	// After the deadline the segment completes normally, having
	// moved a substantial share of the full window's traffic
	// despite the mid-window collapse.
	waitSessionState(t, mgrs, "sess-reform", "done", 60*time.Second)
	stI, _ := findStatus(mgrs[0], "sess-reform")
	wantBytes := chainRateBytes(rateMbps) * winSec
	if got := stI.TXG * bytesPerG; got < wantBytes*0.5 {
		t.Errorf("initiator tx %.0f bytes after completion, want at least half the full-window %.0f", got, wantBytes)
	}
}

// TestChainTopology checks the member-list topology rule: the
// only legal duplicate is the last entry repeating the first
// (a ring); everything else with a duplicate, or fewer than two
// distinct nodes, is rejected.
func TestChainTopology(t *testing.T) {
	cases := []struct {
		list       []string
		wantMode   string
		wantUnique []string
		wantErr    bool
	}{
		{[]string{"A", "B", "C", "A"}, "ring", []string{"A", "B", "C"}, false},
		{[]string{"A", "B", "C"}, "line", []string{"A", "B", "C"}, false},
		{[]string{"A", "B"}, "line", []string{"A", "B"}, false},
		{[]string{"A", "B", "A"}, "ring", []string{"A", "B"}, false},
		{[]string{"A", "B", "B"}, "", nil, true},
		{[]string{"A", "B", "C", "B"}, "", nil, true},
		{[]string{"A", "B", "C", "A", "A"}, "", nil, true},
		{[]string{"A", "A"}, "", nil, true},
		{[]string{"A"}, "", nil, true},
		{nil, "", nil, true},
	}
	for _, c := range cases {
		mode, unique, errText := chainTopology(c.list)
		if c.wantErr {
			if errText == "" {
				t.Errorf("chainTopology(%v) accepted, want rejection", c.list)
			}
			continue
		}
		if errText != "" {
			t.Errorf("chainTopology(%v) rejected: %s", c.list, errText)
			continue
		}
		if mode != c.wantMode {
			t.Errorf("chainTopology(%v) mode = %q, want %q", c.list, mode, c.wantMode)
		}
		if len(unique) != len(c.wantUnique) {
			t.Errorf("chainTopology(%v) unique = %v, want %v", c.list, unique, c.wantUnique)
			continue
		}
		for i := range unique {
			if unique[i] != c.wantUnique[i] {
				t.Errorf("chainTopology(%v) unique = %v, want %v", c.list, unique, c.wantUnique)
				break
			}
		}
		// The session methods must agree with the free function.
		s := &chainSessionState{Members: c.list}
		if s.mode() != c.wantMode {
			t.Errorf("session mode for %v = %q, want %q", c.list, s.mode(), c.wantMode)
		}
		if got := s.uniqueMembers(); len(got) != len(c.wantUnique) {
			t.Errorf("session uniqueMembers for %v = %v, want %v", c.list, got, c.wantUnique)
		}
	}
	// Role-aware per-node window bytes: at 10 Mbps over 60 s one
	// direction is 75 MB; ring members and line relays spend 2x,
	// line ends spend 1x.
	one := chainRateBytes(10) * 60
	if got := chainNodeWindowBytes(10, 60, "ring", 0, 3); got != 2*one {
		t.Errorf("ring initiator window bytes = %v, want %v", got, 2*one)
	}
	if got := chainNodeWindowBytes(10, 60, "line", 0, 3); got != one {
		t.Errorf("line initiator window bytes = %v, want %v", got, one)
	}
	if got := chainNodeWindowBytes(10, 60, "line", 1, 3); got != 2*one {
		t.Errorf("line relay window bytes = %v, want %v", got, 2*one)
	}
	if got := chainNodeWindowBytes(10, 60, "line", 2, 3); got != one {
		t.Errorf("line sink window bytes = %v, want %v", got, one)
	}
	if got := chainPathWindowBytes(10, 60, "line", 3); got != 4*one {
		t.Errorf("line path total = %v, want %v", got, 4*one)
	}
	if got := chainPathWindowBytes(10, 60, "ring", 3); got != 6*one {
		t.Errorf("ring path total = %v, want %v", got, 6*one)
	}
}

// TestChainDispatchByTopology checks the tasks the server builds
// from a stored member list: a line gives the last member a sink
// task with no next hop and no wrap; a stored ring list (trailing
// repeat) wraps the last distinct node's next hop to the first.
func TestChainDispatchByTopology(t *testing.T) {
	addrs := map[string]string{"A": "addr-a", "B": "addr-b", "C": "addr-c"}
	mk := func(members []string) *App {
		s := &chainSessionState{
			ID: "t", Token: "tok", RateMbps: 10,
			StartMin: 0, EndMin: 23*60 + 59, Weekdays: []int{1, 2, 3, 4, 5, 6, 7},
			Members: members, Addrs: addrs,
		}
		return &App{
			chainSessions:   map[string]*chainSessionState{"t": s},
			chainTombstones: map[string]time.Time{},
		}
	}
	taskFor := func(app *App, node string) *chainTask {
		resp := app.chainResponseFor(node)
		if len(resp.ChainTasks) != 1 {
			t.Fatalf("tasks for %s = %d, want 1", node, len(resp.ChainTasks))
		}
		return resp.ChainTasks[0]
	}

	line := mk([]string{"A", "B", "C"})
	if tk := taskFor(line, "A"); tk.Mode != "line" || !tk.IsInitiator || tk.IsSink || tk.NextAddr != "addr-b" {
		t.Errorf("line A task = %+v, want line initiator -> addr-b", tk)
	}
	if tk := taskFor(line, "B"); tk.Mode != "line" || tk.IsInitiator || tk.IsSink || tk.NextAddr != "addr-c" {
		t.Errorf("line B task = %+v, want line relay -> addr-c", tk)
	}
	if tk := taskFor(line, "C"); tk.Mode != "line" || tk.IsInitiator || !tk.IsSink || tk.NextAddr != "" {
		t.Errorf("line C task = %+v, want line sink with no next hop", tk)
	}

	ring := mk([]string{"A", "B", "C", "A"})
	if tk := taskFor(ring, "A"); tk.Mode != "ring" || !tk.IsInitiator || tk.IsSink || tk.NextAddr != "addr-b" {
		t.Errorf("ring A task = %+v, want ring initiator -> addr-b", tk)
	}
	if tk := taskFor(ring, "C"); tk.Mode != "ring" || tk.IsInitiator || tk.IsSink || tk.NextAddr != "addr-a" {
		t.Errorf("ring C task = %+v, want ring relay wrapping -> addr-a", tk)
	}
}

// TestChainLegacySessionLoadsAsLine: session files written before
// topologies existed hold plain member lists (no trailing repeat).
// The topology rule applies to them unchanged — they load and run
// as LINE sessions, the last member becoming the sink — while a
// stored list that does repeat its first entry loads as a ring.
func TestChainLegacySessionLoadsAsLine(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "chain-session.json")
	// The pre-1.9 on-disk shape, byte for byte in spirit: no
	// topology field anywhere (there is none to omit — the mode
	// is derived from the list).
	payload := `{"sessions":[` +
		`{"id":"legacy1","token":"tok1","rate_mbps":10,"start_min":60,"end_min":180,` +
		`"weekdays":[1,2,3,4,5],"members":["acck-hkstd","56idc-finland","vps-upyun"],` +
		`"addrs":{"acck-hkstd":"10.0.0.1:48097","56idc-finland":"10.0.0.2:48097","vps-upyun":"10.0.0.3:11409"},` +
		`"created_at":"2026-12-10T00:33:18+09:00","manual_paused":false},` +
		`{"id":"storedring","token":"tok2","rate_mbps":10,"start_min":60,"end_min":180,` +
		`"weekdays":[1,2,3,4,5],"members":["n1","n2","n1"],` +
		`"addrs":{"n1":"10.0.1.1:48097","n2":"10.0.1.2:48097"},` +
		`"created_at":"2026-12-10T00:33:44+09:00","manual_paused":false}` +
		`]}`
	if err := os.WriteFile(file, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	app := &App{
		chainSessions:   map[string]*chainSessionState{},
		chainTombstones: map[string]time.Time{},
		chainFile:       file,
	}
	app.loadChainSessions()
	legacy, ok := app.chainSessions["legacy1"]
	if !ok {
		t.Fatal("legacy session not loaded")
	}
	if legacy.mode() != "line" {
		t.Errorf("legacy session mode = %q, want line (its list has no trailing repeat)", legacy.mode())
	}
	ring, ok := app.chainSessions["storedring"]
	if !ok {
		t.Fatal("stored ring session not loaded")
	}
	if ring.mode() != "ring" {
		t.Errorf("stored ring session mode = %q, want ring", ring.mode())
	}

	taskFor := func(node string) *chainTask {
		resp := app.chainResponseFor(node)
		for _, tk := range resp.ChainTasks {
			if tk.SessionID == "legacy1" {
				return tk
			}
		}
		t.Fatalf("no legacy task for %s", node)
		return nil
	}
	if tk := taskFor("acck-hkstd"); !tk.IsInitiator || tk.NextAddr != "10.0.0.2:48097" || tk.Mode != "line" {
		t.Errorf("legacy first task = %+v, want line initiator -> finland", tk)
	}
	if tk := taskFor("vps-upyun"); !tk.IsSink || tk.NextAddr != "" {
		t.Errorf("legacy last task = %+v, want sink with no next hop (no wrap to the first node)", tk)
	}
	// The persisted form is untouched by loading: reload the raw
	// file and confirm the member list is exactly as written.
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var f chainSessionsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Sessions) != 2 || len(f.Sessions[0].Members) != 3 {
		t.Errorf("persisted sessions changed on load: %+v", f.Sessions)
	}
}

// lineTask builds the task the server would send one node of a
// line session for one window segment.
func lineTask(sessionID string, rateMbps float64, durSec int, start time.Time, role string, nextPort int) *chainTask {
	tk := &chainTask{
		SessionID:    sessionID,
		Token:        "tok-" + sessionID,
		RateMbps:     rateMbps,
		StartAt:      start.Format(time.RFC3339),
		Mode:         "line",
		Desired:      "running",
		DeadlineUnix: start.Add(time.Duration(durSec) * time.Second).Unix(),
	}
	switch role {
	case "initiator":
		tk.IsInitiator = true
		tk.NextAddr = fmt.Sprintf("127.0.0.1:%d", nextPort)
	case "relay":
		tk.NextAddr = fmt.Sprintf("127.0.0.1:%d", nextPort)
	case "sink":
		tk.IsSink = true
	}
	return tk
}

// TestChainLineIntegration runs a real 3-node line on localhost:
// node0 generates, node1 relays, node2 sinks. At 20 Mbps for 4 s
// the initiator must send ~10 MB and receive exactly nothing, the
// relay moves ~10 MB each way, and the sink receives ~10 MB and
// sends exactly nothing.
func TestChainLineIntegration(t *testing.T) {
	const (
		nodes    = 3
		rateMbps = 20.0
		durSec   = 4
	)
	wantBytes := chainRateBytes(rateMbps) * durSec // 10 MB, one direction

	mgrs, ports := makeRingManagers(t, nodes)
	start := time.Now().Add(1 * time.Second)
	mgrs[0].handleTasks([]*chainTask{lineTask("test-line", rateMbps, durSec, start, "initiator", ports[1])})
	mgrs[1].handleTasks([]*chainTask{lineTask("test-line", rateMbps, durSec, start, "relay", ports[2])})
	mgrs[2].handleTasks([]*chainTask{lineTask("test-line", rateMbps, durSec, start, "sink", 0)})

	waitSessionState(t, mgrs, "test-line", "done", 90*time.Second)

	stI, _ := findStatus(mgrs[0], "test-line")
	stR, _ := findStatus(mgrs[1], "test-line")
	stS, _ := findStatus(mgrs[2], "test-line")
	t.Logf("initiator rx=%.2f MB tx=%.2f MB; relay rx=%.2f MB tx=%.2f MB; sink rx=%.2f MB tx=%.2f MB (want ~%.1f MB per active direction)",
		stI.RXG*bytesPerG/1e6, stI.TXG*bytesPerG/1e6,
		stR.RXG*bytesPerG/1e6, stR.TXG*bytesPerG/1e6,
		stS.RXG*bytesPerG/1e6, stS.TXG*bytesPerG/1e6, wantBytes/1e6)

	if stI.RXG != 0 {
		t.Errorf("line initiator rx = %v G, want exactly 0 (nothing flows back)", stI.RXG)
	}
	if stS.TXG != 0 {
		t.Errorf("line sink tx = %v G, want exactly 0 (a sink never sends)", stS.TXG)
	}
	for name, got := range map[string]float64{
		"initiator tx": stI.TXG * bytesPerG,
		"relay rx":     stR.RXG * bytesPerG,
		"relay tx":     stR.TXG * bytesPerG,
		"sink rx":      stS.RXG * bytesPerG,
	} {
		if got < wantBytes*0.7 || got > wantBytes*1.3 {
			t.Errorf("%s = %.0f bytes, want within 30%% of %.0f", name, got, wantBytes)
		}
	}
}
