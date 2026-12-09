package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------- traffic chain: server side ----------
//
// The server holds a SET of chain sessions; any number may be live
// at once, and a node may belong to several of them. Sessions are
// created from the /chain page (rate + duration, confirmed after
// the page shows the computed totals), persisted next to
// server-nodes.json and restored on boot. Members learn their
// tasks from the /api/report response (see chain.go); there is no
// separate control connection.
//
// Duration counts ACTIVE transmission time only. Each session
// tracks accumulated_active_sec plus, while running, the moment
// the current interval began (run_started_at); the interval's
// deadline handed to clients is run_started_at + (duration -
// accumulated). Pausing folds the interval into the accumulator.
// A stopped session is deleted immediately and never displayed;
// a short-lived tombstone (kept in memory only) tells clients to
// drop their run for it.

type chainSessionState struct {
	ID          string            `json:"id"`
	Token       string            `json:"token"`
	RateMbps    float64           `json:"rate_mbps"`
	DurationSec int               `json:"duration_sec"`
	StartAt     time.Time         `json:"start_at"`
	Members     []string          `json:"members"`
	Addrs       map[string]string `json:"addrs"` // member -> dial address, snapshotted at start
	CreatedAt   time.Time         `json:"created_at"`

	// Pause/resume accounting. RunStartedAt is the start of the
	// current running interval (for a fresh session it equals
	// StartAt); it is zero while paused.
	AccumulatedActiveSec float64   `json:"accumulated_active_sec"`
	RunStartedAt         time.Time `json:"run_started_at,omitempty"`
	Paused               bool      `json:"paused"`
}

// activeElapsed is the session's accumulated active transmission
// time in seconds as of now.
func (s *chainSessionState) activeElapsed(now time.Time) float64 {
	acc := s.AccumulatedActiveSec
	if !s.Paused && !s.RunStartedAt.IsZero() && now.After(s.RunStartedAt) {
		acc += now.Sub(s.RunStartedAt).Seconds()
	}
	return acc
}

// deadline is the end of the current running interval: the moment
// the accumulated active time reaches the configured duration. It
// is only meaningful while the session is running.
func (s *chainSessionState) deadline() time.Time {
	return s.RunStartedAt.Add(time.Duration((float64(s.DurationSec) - s.AccumulatedActiveSec) * float64(time.Second)))
}

// phase derives the display/control phase from the clock:
//
//	now < start_at (and never ran)     -> scheduled
//	active elapsed >= duration         -> done
//	paused flag                        -> paused
//	otherwise                          -> running
func (s *chainSessionState) phase(now time.Time) string {
	if now.Before(s.StartAt) && s.AccumulatedActiveSec == 0 && !s.Paused {
		return "scheduled"
	}
	if s.activeElapsed(now) >= float64(s.DurationSec) {
		return "done"
	}
	if s.Paused {
		return "paused"
	}
	return "running"
}

// pause folds the current running interval into the accumulator.
// Only a running session can pause.
func (s *chainSessionState) pause(now time.Time) {
	if s.Paused {
		return
	}
	if !s.RunStartedAt.IsZero() && now.After(s.RunStartedAt) {
		s.AccumulatedActiveSec += now.Sub(s.RunStartedAt).Seconds()
	}
	if s.AccumulatedActiveSec > float64(s.DurationSec) {
		s.AccumulatedActiveSec = float64(s.DurationSec)
	}
	s.RunStartedAt = time.Time{}
	s.Paused = true
}

// resume opens a new running interval starting now.
func (s *chainSessionState) resume(now time.Time) {
	if !s.Paused {
		return
	}
	s.RunStartedAt = now
	s.Paused = false
}

func (s *chainSessionState) isMember(node string) (int, bool) {
	for i, m := range s.Members {
		if m == node {
			return i, true
		}
	}
	return -1, false
}

// ---------- persistence ----------

type chainSessionsFile struct {
	Sessions []*chainSessionState `json:"sessions"`
}

// loadChainSessions restores the persisted session set at boot. A
// file in the pre-1.7 single-session format simply yields an empty
// set. Sessions that were mid-transmission when the server stopped
// come back PAUSED: transmission must never restart uncontrolled
// after a panel restart (the partial interval since the last save
// is dropped from the accumulator).
func (a *App) loadChainSessions() {
	if a.chainFile == "" {
		return
	}
	b, err := os.ReadFile(a.chainFile)
	if err != nil {
		return
	}
	var f chainSessionsFile
	if json.Unmarshal(b, &f) != nil {
		return
	}
	now := time.Now()
	for _, s := range f.Sessions {
		if s == nil || s.ID == "" {
			continue
		}
		if s.phase(now) != "done" && !now.Before(s.StartAt) && !s.Paused {
			s.Paused = true
			s.RunStartedAt = time.Time{}
		}
		a.chainSessions[s.ID] = s
	}
	if len(a.chainSessions) > 0 {
		log.Printf("vpsmon: restored %d chain session(s)", len(a.chainSessions))
	}
}

// saveChainSessionsLocked persists the whole session set; the
// caller must hold a.chainMu.
func (a *App) saveChainSessionsLocked() {
	if a.chainFile == "" {
		return
	}
	f := chainSessionsFile{Sessions: make([]*chainSessionState, 0, len(a.chainSessions))}
	for _, s := range a.chainSessions {
		f.Sessions = append(f.Sessions, s)
	}
	sort.Slice(f.Sessions, func(i, j int) bool { return f.Sessions[i].CreatedAt.Before(f.Sessions[j].CreatedAt) })
	b, err := json.Marshal(f)
	if err != nil {
		return
	}
	tmp := a.chainFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		_ = os.Rename(tmp, a.chainFile)
	}
}

// sortedChainSessions returns the live sessions in creation order.
func (a *App) sortedChainSessions() []*chainSessionState {
	a.chainMu.Lock()
	defer a.chainMu.Unlock()
	out := make([]*chainSessionState, 0, len(a.chainSessions))
	for _, s := range a.chainSessions {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// ---------- session actions (used by the /chain handlers) ----------

func (a *App) pauseChainSession(id string) {
	a.chainMu.Lock()
	defer a.chainMu.Unlock()
	if s, ok := a.chainSessions[id]; ok && s.phase(time.Now()) == "running" {
		s.pause(time.Now())
		a.saveChainSessionsLocked()
	}
}

func (a *App) resumeChainSession(id string) {
	a.chainMu.Lock()
	defer a.chainMu.Unlock()
	if s, ok := a.chainSessions[id]; ok && s.Paused && s.phase(time.Now()) == "paused" {
		s.resume(time.Now())
		a.saveChainSessionsLocked()
	}
}

// stopChainSession deletes the session immediately (it is never
// displayed again) and records a tombstone so members drop their
// run for it on their next report.
func (a *App) stopChainSession(id string) {
	a.chainMu.Lock()
	defer a.chainMu.Unlock()
	if _, ok := a.chainSessions[id]; !ok {
		return
	}
	delete(a.chainSessions, id)
	a.chainTombstones[id] = time.Now()
	a.saveChainSessionsLocked()
}

// chainResponseFor builds the /api/report reply for one reporting
// node: the plain ok, one task per live session the node belongs
// to, and stop notices for sessions deleted within the tombstone
// window.
func (a *App) chainResponseFor(node string) reportResponse {
	resp := reportResponse{OK: true}
	now := time.Now()
	a.chainMu.Lock()
	defer a.chainMu.Unlock()
	for id, stoppedAt := range a.chainTombstones {
		if now.Sub(stoppedAt) < 2*time.Minute {
			resp.ChainStops = append(resp.ChainStops, id)
		} else {
			delete(a.chainTombstones, id)
		}
	}
	sort.Strings(resp.ChainStops)
	for _, s := range a.chainSessions {
		idx, member := s.isMember(node)
		if !member {
			continue
		}
		phase := s.phase(now)
		// Done sessions are only dispatched for a short grace so
		// members can finalize; after that they get nothing.
		if phase == "done" && s.activeElapsed(now) > float64(s.DurationSec)+60 {
			continue
		}
		next := s.Members[(idx+1)%len(s.Members)]
		task := &chainTask{
			SessionID:   s.ID,
			Token:       s.Token,
			RateMbps:    s.RateMbps,
			DurationSec: s.DurationSec,
			StartAt:     s.StartAt.Format(time.RFC3339),
			IsInitiator: idx == 0,
			NextAddr:    s.Addrs[next],
		}
		if phase == "paused" {
			task.Desired = "paused"
		} else {
			task.Desired = "running"
			task.DeadlineUnix = s.deadline().Unix()
		}
		resp.ChainTasks = append(resp.ChainTasks, task)
	}
	sort.Slice(resp.ChainTasks, func(i, j int) bool { return resp.ChainTasks[i].SessionID < resp.ChainTasks[j].SessionID })
	return resp
}

// ---------- /chain page ----------

type chainMemberRow struct {
	Name      string
	Addr      string
	State     string
	RXG       float64
	TXG       float64
	Online    bool
	HasReport bool
	Warn      string
}

type chainSessionView struct {
	Sess             *chainSessionState
	Phase            string
	ActiveElapsedSec int
	RemainingSec     int
	PerNodeG         float64
	RingG            float64
	Rows             []chainMemberRow
}

type chainPageData struct {
	Order string // textarea content: saved chain_order or node names

	// prepare step
	Prepared     bool
	PrepRate     float64
	PrepDurMin   float64
	PrepPerNodeG float64
	PrepRingG    float64
	PrepMembers  string // raw member text, echoed into the confirm form
	PrepRows     []chainMemberRow
	PrepHasWarn  bool
	PrepError    string

	MemberCount   int
	DefaultRate   float64
	DefaultDurMin float64

	// live sessions
	Sessions []chainSessionView
}

func parseChainMembers(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.FieldsFunc(text, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ','
	}) {
		name := strings.TrimSpace(part)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// chainStatusOf finds one session's status in a node's report.
func chainStatusOf(rep Report, sessionID string) (chainStatus, bool) {
	for _, st := range rep.Chain {
		if st.SessionID == sessionID {
			return st, true
		}
	}
	return chainStatus{}, false
}

// resolveChainRows maps member names to their latest reports: dial
// address (for the confirmation view), online flag and warnings.
// When forSession is set, the address shown is the one snapshotted
// at session start and the state/counters come from that session's
// entry in each report.
func (a *App) resolveChainRows(members []string, forSession *chainSessionState) []chainMemberRow {
	byName := map[string]*nodeEntry{}
	for _, e := range a.mergedNodes() {
		byName[e.Report.Node] = e
	}
	rows := make([]chainMemberRow, 0, len(members))
	for _, name := range members {
		row := chainMemberRow{Name: name}
		e, ok := byName[name]
		if !ok {
			row.Warn = "未知节点（从未汇报）"
			rows = append(rows, row)
			continue
		}
		row.HasReport = true
		row.Online = e.Online
		row.Addr = e.Report.ChainAddr
		if forSession != nil {
			row.Addr = forSession.Addrs[name]
			if st, found := chainStatusOf(e.Report, forSession.ID); found {
				row.State = st.State
				row.RXG = st.RXG
				row.TXG = st.TXG
			}
			rows = append(rows, row)
			continue
		}
		switch {
		case row.Addr == "":
			row.Warn = "该节点未上报 chain_addr（未启用流量链或未填公开地址）"
		case !e.Online:
			row.Warn = "节点当前离线"
		}
		rows = append(rows, row)
	}
	return rows
}

func (a *App) handleChain(w http.ResponseWriter, r *http.Request) {
	s := a.currentSession(r)
	if r.Method == http.MethodPost {
		if !a.checkCSRF(w, r) {
			return
		}
		switch r.FormValue("step") {
		case "prepare":
			a.chainPrepare(w, r, s)
		case "start":
			a.chainStart(w, r, s)
		case "pause":
			a.pauseChainSession(r.FormValue("session_id"))
			http.Redirect(w, r, "/chain", http.StatusSeeOther)
		case "resume":
			a.resumeChainSession(r.FormValue("session_id"))
			http.Redirect(w, r, "/chain", http.StatusSeeOther)
		case "stop":
			a.stopChainSession(r.FormValue("session_id"))
			http.Redirect(w, r, "/chain", http.StatusSeeOther)
		default:
			http.Error(w, "unknown step", http.StatusBadRequest)
		}
		return
	}
	a.renderChainPage(w, s, chainPageData{})
}

// chainFormValues parses and validates the shared form fields of
// the prepare/start steps. A node may take part in several
// sessions, but never twice in the same ring (parseChainMembers
// already dedups the list).
func chainFormValues(r *http.Request) (rate float64, durMin float64, members []string, errText string) {
	rate, _ = strconv.ParseFloat(strings.TrimSpace(r.FormValue("rate_mbps")), 64)
	durMin, _ = strconv.ParseFloat(strings.TrimSpace(r.FormValue("duration_min")), 64)
	members = parseChainMembers(r.FormValue("members"))
	switch {
	case rate <= 0 || rate > chainMaxRateMbps:
		errText = "速率必须在 (0, 1000] Mbps 之间"
	case durMin <= 0 || durMin*60 > chainMaxDurationSec:
		errText = "时长必须在 (0, 1440] 分钟之间"
	case len(members) < 2:
		errText = "环至少需要 2 个成员"
	}
	return rate, durMin, members, errText
}

func (a *App) chainPrepare(w http.ResponseWriter, r *http.Request, s *session) {
	rate, durMin, members, errText := chainFormValues(r)
	d := chainPageData{Prepared: true, PrepRate: rate, PrepDurMin: durMin, PrepMembers: r.FormValue("members"), PrepError: errText}
	if errText == "" {
		durSec := int(durMin * 60)
		d.PrepPerNodeG = chainSessionTotalBytes(rate, durSec) / bytesPerG
		d.PrepRingG = d.PrepPerNodeG * float64(len(members))
		d.PrepRows = a.resolveChainRows(members, nil)
		for _, row := range d.PrepRows {
			if row.Warn != "" {
				d.PrepHasWarn = true
			}
		}
	}
	a.renderChainPage(w, s, d)
}

func (a *App) chainStart(w http.ResponseWriter, r *http.Request, s *session) {
	rate, durMin, members, errText := chainFormValues(r)
	if errText != "" {
		a.renderChainPage(w, s, chainPageData{Prepared: true, PrepRate: rate, PrepDurMin: durMin, PrepMembers: r.FormValue("members"), PrepError: errText})
		return
	}
	// Snapshot the dial addresses from the latest reports; a member
	// without one gets an empty address and its task will fail on
	// the previous hop — the confirmation page warned about this.
	addrs := map[string]string{}
	for _, row := range a.resolveChainRows(members, nil) {
		addrs[row.Name] = row.Addr
	}
	now := time.Now()
	sess := &chainSessionState{
		ID:          randomTokenHex(8),
		Token:       randomTokenHex(16),
		RateMbps:    rate,
		DurationSec: int(durMin * 60),
		// Clients poll via reports every ~15s; 30s of lead time gets
		// the task to every member before the ring starts.
		StartAt:   now.Add(30 * time.Second),
		Members:   members,
		Addrs:     addrs,
		CreatedAt: now,
	}
	// The first running interval begins at start_at.
	sess.RunStartedAt = sess.StartAt
	// Starting adds a NEW session; existing ones keep running.
	a.chainMu.Lock()
	a.chainSessions[sess.ID] = sess
	a.saveChainSessionsLocked()
	a.chainMu.Unlock()

	// Persist the member order so the form defaults to it next time.
	cfg := a.getCfg()
	nc := *cfg
	nc.Server.ChainOrder = strings.Join(members, "\n")
	if err := a.updateCfg(&nc); err != nil {
		log.Printf("vpsmon: saving chain order: %v", err)
	}
	http.Redirect(w, r, "/chain", http.StatusSeeOther)
}

func (a *App) renderChainPage(w http.ResponseWriter, s *session, d chainPageData) {
	cfg := a.getCfg()
	d.Order = cfg.Server.ChainOrder
	if d.Order == "" {
		var names []string
		for _, e := range a.mergedNodes() {
			names = append(names, e.Report.Node)
		}
		d.Order = strings.Join(names, "\n")
	}
	d.MemberCount = len(parseChainMembers(d.Order))
	if d.DefaultRate == 0 {
		d.DefaultRate = 10
	}
	if d.DefaultDurMin == 0 {
		d.DefaultDurMin = 60
	}
	now := time.Now()
	for _, sess := range a.sortedChainSessions() {
		v := chainSessionView{
			Sess:  sess,
			Phase: sess.phase(now),
		}
		v.PerNodeG = chainSessionTotalBytes(sess.RateMbps, sess.DurationSec) / bytesPerG
		v.RingG = v.PerNodeG * float64(len(sess.Members))
		elapsed := int(sess.activeElapsed(now))
		if elapsed > sess.DurationSec {
			elapsed = sess.DurationSec
		}
		v.ActiveElapsedSec = elapsed
		v.RemainingSec = sess.DurationSec - elapsed
		v.Rows = a.resolveChainRows(sess.Members, sess)
		d.Sessions = append(d.Sessions, v)
	}
	renderChain(w, s, d)
}
