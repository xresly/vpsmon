package main

import (
	"encoding/json"
	"fmt"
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
// at once, and a node may belong to several of them. A session is
// a RECURRING scheduled task: it runs inside a daily time window
// (start time to end time, 24h clock, panel server local time) on
// the selected weekdays, every week, until it is stopped. The
// window may cross midnight (end before start), in which case it
// belongs to the weekday it starts on. Pause is a manual override
// on top of the schedule. Sessions are persisted next to
// server-nodes.json and restored on boot. Members learn their
// tasks from the /api/report response (see chain.go); there is no
// separate control connection.
//
// A stopped session is deleted immediately and never displayed;
// a short-lived tombstone (kept in memory only) tells clients to
// drop their run for it.
//
// The configured member list decides the session's topology, by
// one rule applied to every session alike: if the last entry
// repeats the first, the path is a ring (the last distinct node
// dials back to the first); otherwise it is a one-way line (the
// first node generates, the last node only receives). The mode is
// always derived from the stored list, never stored separately,
// so it cannot disagree with the list. Sessions created before
// topologies existed have no trailing repeat in their lists, so
// they run as lines until their list is edited.

type chainSessionState struct {
	ID        string            `json:"id"`
	Token     string            `json:"token"`
	RateMbps  float64           `json:"rate_mbps"`
	StartMin  int               `json:"start_min"` // window start, minutes since midnight (local)
	EndMin    int               `json:"end_min"`   // window end, minutes since midnight; < StartMin = crosses midnight
	Weekdays  []int             `json:"weekdays"`  // ISO weekdays, sorted: 1=Mon .. 7=Sun
	Members   []string          `json:"members"`   // as configured; a ring repeats the first entry at the end
	Addrs     map[string]string `json:"addrs"`     // member -> dial address, snapshotted at start
	CreatedAt time.Time         `json:"created_at"`

	// ManualPaused is the operator's pause override: while set,
	// the session does not run even inside its windows.
	ManualPaused bool `json:"manual_paused"`
}

// mode derives the session's topology from its stored member
// list: "ring" when the last entry repeats the first (which
// requires at least three entries), otherwise "line".
func (s *chainSessionState) mode() string {
	if len(s.Members) >= 3 && s.Members[len(s.Members)-1] == s.Members[0] {
		return "ring"
	}
	return "line"
}

// uniqueMembers returns the distinct members in order: the
// configured list minus the trailing repeat that marks a ring.
func (s *chainSessionState) uniqueMembers() []string {
	if s.mode() == "ring" {
		return s.Members[:len(s.Members)-1]
	}
	return s.Members
}

// chainTopology validates a configured member list and derives
// its topology and distinct member set. The only legal duplicate
// is the last entry repeating the first (a ring); any other
// duplicate, or fewer than two distinct nodes, is rejected.
func chainTopology(list []string) (mode string, unique []string, errText string) {
	if len(list) < 2 {
		return "", nil, "至少需要 2 个成员"
	}
	mode = "line"
	core := list
	if len(list) >= 3 && list[len(list)-1] == list[0] {
		mode = "ring"
		core = list[:len(list)-1]
	}
	seen := map[string]bool{}
	for _, m := range core {
		if seen[m] {
			return "", nil, "成员「" + m + "」在名单中重复出现：只有最后一个成员可以与第一个相同（表示环形），其余成员不能重复"
		}
		seen[m] = true
	}
	if len(core) < 2 {
		return "", nil, "至少需要 2 个不同的成员"
	}
	return mode, core, ""
}

// chainPathText renders a session path with arrows and its
// topology, e.g. "a → b → c → a（环形）" or "a → b → c（单向，c 只接收）".
func chainPathText(mode string, configured []string) string {
	p := strings.Join(configured, " → ")
	if mode == "ring" {
		return p + "（环形）"
	}
	return p + "（单向，" + configured[len(configured)-1] + " 只接收）"
}

// chainRoleLabel names a member's role by its position in the
// distinct member list.
func chainRoleLabel(mode string, idx, n int) string {
	if idx == 0 {
		return "发起方"
	}
	if mode == "line" && idx == n-1 {
		return "末端（只接收）"
	}
	return "中继"
}

// chainWindowLenMin is the length of a start-to-end window in
// minutes. Start != end is enforced at creation, so the result is
// always in (0, 24h): an end at or before the start means the
// window crosses midnight.
func chainWindowLenMin(startMin, endMin int) int {
	d := endMin - startMin
	if d <= 0 {
		d += 24 * 60
	}
	return d
}

func (s *chainSessionState) windowLenMin() int { return chainWindowLenMin(s.StartMin, s.EndMin) }

func (s *chainSessionState) overnight() bool { return s.EndMin < s.StartMin }

// isoWeekday converts a time to the ISO weekday number used by
// the session's weekday list: 1=Monday .. 7=Sunday.
func isoWeekday(t time.Time) int {
	d := int(t.Weekday())
	if d == 0 {
		return 7
	}
	return d
}

func (s *chainSessionState) weekdaySelected(iso int) bool {
	for _, d := range s.Weekdays {
		if d == iso {
			return true
		}
	}
	return false
}

// windowAt returns the window [start, end) containing now, if any.
// A window is anchored on its start day: it begins at StartMin on
// a selected weekday and ends at EndMin the same day, or the next
// day for an overnight window. So "now" can be inside today's
// window, or inside yesterday's overnight window.
func (s *chainSessionState) windowAt(now time.Time) (start, end time.Time, ok bool) {
	loc := now.Location()
	y, mo, d := now.Date()
	today := time.Date(y, mo, d, 0, 0, 0, 0, loc)
	for _, anchor := range []time.Time{today, today.AddDate(0, 0, -1)} {
		if !s.weekdaySelected(isoWeekday(anchor)) {
			continue
		}
		st := anchor.Add(time.Duration(s.StartMin) * time.Minute)
		en := st.Add(time.Duration(s.windowLenMin()) * time.Minute)
		if !now.Before(st) && now.Before(en) {
			return st, en, true
		}
	}
	return time.Time{}, time.Time{}, false
}

// nextStart returns the next window start strictly after now,
// searching forward up to 8 days (a non-empty weekday set always
// yields one within a week).
func (s *chainSessionState) nextStart(now time.Time) time.Time {
	loc := now.Location()
	y, mo, d := now.Date()
	today := time.Date(y, mo, d, 0, 0, 0, 0, loc)
	for i := 0; i < 8; i++ {
		day := today.AddDate(0, 0, i)
		if !s.weekdaySelected(isoWeekday(day)) {
			continue
		}
		if st := day.Add(time.Duration(s.StartMin) * time.Minute); st.After(now) {
			return st
		}
	}
	return time.Time{}
}

// phase derives the display/control phase at now:
//
//	manual pause override          -> paused
//	inside a window                -> running
//	otherwise                      -> waiting
func (s *chainSessionState) phase(now time.Time) string {
	if s.ManualPaused {
		return "paused"
	}
	if _, _, ok := s.windowAt(now); ok {
		return "running"
	}
	return "waiting"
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

// loadChainSessions restores the persisted session set at boot.
// Entries that fail the schedule sanity checks are skipped — that
// is also how a file in a pre-1.8 format (which has no window or
// weekday fields) fails soft to an empty set. Recurring sessions
// need no boot adjustment: they simply evaluate against the
// schedule, and a persisted manual pause stays in force.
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
	for _, s := range f.Sessions {
		if s == nil || s.ID == "" || s.RateMbps <= 0 ||
			s.StartMin == s.EndMin || len(s.Weekdays) == 0 || len(s.Members) < 2 {
			continue
		}
		if _, _, terr := chainTopology(s.Members); terr != "" {
			continue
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

// pauseChainSession sets the manual pause override.
func (a *App) pauseChainSession(id string) {
	a.chainMu.Lock()
	defer a.chainMu.Unlock()
	if s, ok := a.chainSessions[id]; ok && !s.ManualPaused {
		s.ManualPaused = true
		a.saveChainSessionsLocked()
	}
}

// resumeChainSession clears the manual pause override; the
// schedule takes over again from the next window (or at once, if
// pressed inside a window).
func (a *App) resumeChainSession(id string) {
	a.chainMu.Lock()
	defer a.chainMu.Unlock()
	if s, ok := a.chainSessions[id]; ok && s.ManualPaused {
		s.ManualPaused = false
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
// window. Every live session always sends a task, so clients keep
// the session (and its cumulative counters) across windows:
// desired=running with the window end as deadline inside a
// window, desired=paused while waiting or manually paused.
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
		// isMember finds the first occurrence, whose index in
		// the configured list equals the index in the distinct
		// list (a ring's repeat sits at the very end).
		uniq := s.uniqueMembers()
		task := &chainTask{
			SessionID:   s.ID,
			Token:       s.Token,
			RateMbps:    s.RateMbps,
			Mode:        s.mode(),
			IsInitiator: idx == 0,
		}
		if task.Mode == "line" {
			if idx == len(uniq)-1 {
				// The end of the line: receives and discards,
				// no next hop.
				task.IsSink = true
			} else {
				task.NextAddr = s.Addrs[uniq[idx+1]]
			}
		} else {
			task.NextAddr = s.Addrs[uniq[(idx+1)%len(uniq)]]
		}
		if s.ManualPaused {
			task.Desired = "paused"
			task.StartAt = s.nextStart(now).Format(time.RFC3339)
		} else if st, en, ok := s.windowAt(now); ok {
			task.Desired = "running"
			task.StartAt = st.Format(time.RFC3339)
			task.DeadlineUnix = en.Unix()
		} else {
			task.Desired = "paused"
			task.StartAt = s.nextStart(now).Format(time.RFC3339)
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
	Role      string  // 发起方 | 中继 | 末端（只接收）
	ExpectWin float64 // expected traffic in one window, G (by role)
}

// annotateChainRows fills each row's role and per-window expected
// traffic from its position in the distinct member list.
func annotateChainRows(rows []chainMemberRow, mode string, rateMbps float64, winSec int) {
	for i := range rows {
		rows[i].Role = chainRoleLabel(mode, i, len(rows))
		rows[i].ExpectWin = chainNodeWindowBytes(rateMbps, winSec, mode, i, len(rows)) / bytesPerG
	}
}

// chainPathTotals sums the per-node window expectations over the
// distinct members: the whole path's traffic in one window.
func chainPathWindowBytes(rateMbps float64, winSec int, mode string, n int) float64 {
	total := 0.0
	for i := 0; i < n; i++ {
		total += chainNodeWindowBytes(rateMbps, winSec, mode, i, n)
	}
	return total
}

type chainSessionView struct {
	Sess        *chainSessionState
	Phase       string // running|waiting|paused
	PhaseLabel  string
	WindowText  string
	WeekdayText string
	Mode        string // ring | line
	PathText    string
	PerWindowG  float64 // per node, per window (up+down; a relay's figure in line mode)
	PerWeekG    float64 // per node, per week (per window x selected weekdays)
	EndWinG     float64 // one direction in one window (a line end node's figure)
	TotalWinG   float64 // whole path, per window
	TotalWeekG  float64 // whole path, per week
	Rows        []chainMemberRow
}

type chainWeekdayOpt struct {
	Val     int
	Label   string
	Checked bool
}

type chainPageData struct {
	Order string // textarea content: saved chain_order or node names

	// create form echo / defaults
	FormStart    string
	FormEnd      string
	FormWeekdays []int
	WeekdayOpts  []chainWeekdayOpt

	// prepare step
	Prepared        bool
	PrepRate        float64
	PrepStart       string // "HH:MM"
	PrepEnd         string // "HH:MM"
	PrepWeekdays    []int
	PrepWindowText  string
	PrepWeekdayText string
	PrepMode        string // ring | line
	PrepPathText    string
	PrepPerWindowG  float64
	PrepPerWeekG    float64
	PrepEndWinG     float64 // one direction in one window (a line end node's figure)
	PrepRingWinG    float64 // whole path, per window
	PrepRingWeekG   float64 // whole path, per week
	PrepMembers     string  // raw member text, echoed into the confirm form
	PrepRows        []chainMemberRow
	PrepHasWarn     bool
	PrepError       string

	MemberCount int
	DefaultRate float64

	// live sessions
	Sessions []chainSessionView
}

// weekdayLabel is the Chinese weekday name for an ISO weekday.
func weekdayLabel(iso int) string {
	return []string{"", "一", "二", "三", "四", "五", "六", "日"}[iso]
}

// weekdaySummary renders the repeat selection: 每天 for a full
// week, else the selected days joined in order.
func weekdaySummary(weekdays []int) string {
	if len(weekdays) >= 7 {
		return "每天"
	}
	parts := make([]string, 0, len(weekdays))
	for _, d := range weekdays {
		parts = append(parts, "周"+weekdayLabel(d))
	}
	return strings.Join(parts, "、")
}

// windowSummary renders a window as "HH:MM–HH:MM", marking
// overnight windows.
func windowSummary(startMin, endMin int) string {
	s := fmt.Sprintf("%02d:%02d–%02d:%02d", startMin/60, startMin%60, endMin/60, endMin%60)
	if endMin < startMin {
		s += "（跨夜）"
	}
	return s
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

// parseChainMemberList splits the member text into the ordered
// list exactly as configured — duplicates are KEPT, because the
// list itself carries the topology (a trailing repeat of the
// first entry means a ring) and chainTopology decides which
// duplicates are legal.
func parseChainMemberList(text string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(text, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ','
	}) {
		if name := strings.TrimSpace(part); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// parseHHMM parses an "HH:MM" time (as sent by <input type=time>)
// into minutes since midnight.
func parseHHMM(s string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return 0, false
	}
	h, errH := strconv.Atoi(parts[0])
	m, errM := strconv.Atoi(parts[1])
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

func fmtMin(min int) string { return fmt.Sprintf("%02d:%02d", min/60, min%60) }

// parseWeekdays reads the weekday checkbox values (ISO 1..7) from
// a form, deduped and sorted.
func parseWeekdays(r *http.Request) []int {
	seen := map[int]bool{}
	var out []int
	for _, v := range r.Form["weekday"] {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err == nil && n >= 1 && n <= 7 && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Ints(out)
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
// sessions; within one session the member list is taken as
// configured and validated by chainTopology (the only legal
// duplicate is the last entry repeating the first).
func chainFormValues(r *http.Request) (rate float64, startMin, endMin int, weekdays []int, members []string, errText string) {
	rate, _ = strconv.ParseFloat(strings.TrimSpace(r.FormValue("rate_mbps")), 64)
	var okS, okE bool
	startMin, okS = parseHHMM(r.FormValue("start_time"))
	endMin, okE = parseHHMM(r.FormValue("end_time"))
	weekdays = parseWeekdays(r)
	members = parseChainMemberList(r.FormValue("members"))
	switch {
	case rate <= 0 || rate > chainMaxRateMbps:
		errText = "速率必须在 (0, 1000] Mbps 之间"
	case !okS || !okE:
		errText = "开始/结束时间格式不正确（应为 24 小时制的 HH:MM）"
	case startMin == endMin:
		errText = "开始时间不能等于结束时间"
	case len(weekdays) == 0:
		errText = "至少选择一个星期"
	case len(members) < 2:
		errText = "至少需要 2 个成员"
	default:
		if _, _, terr := chainTopology(members); terr != "" {
			errText = terr
		}
	}
	return rate, startMin, endMin, weekdays, members, errText
}

func (a *App) chainPrepare(w http.ResponseWriter, r *http.Request, s *session) {
	rate, startMin, endMin, weekdays, members, errText := chainFormValues(r)
	d := chainPageData{
		Prepared:     true,
		PrepRate:     rate,
		PrepStart:    fmtMin(startMin),
		PrepEnd:      fmtMin(endMin),
		PrepWeekdays: weekdays,
		PrepMembers:  r.FormValue("members"),
		PrepError:    errText,
		FormStart:    fmtMin(startMin),
		FormEnd:      fmtMin(endMin),
		FormWeekdays: weekdays,
	}
	if errText == "" {
		mode, unique, _ := chainTopology(members)
		winSec := chainWindowLenMin(startMin, endMin) * 60
		d.PrepWindowText = windowSummary(startMin, endMin)
		d.PrepWeekdayText = weekdaySummary(weekdays)
		d.PrepMode = mode
		d.PrepPathText = chainPathText(mode, members)
		d.PrepPerWindowG = chainSessionTotalBytes(rate, winSec) / bytesPerG
		d.PrepPerWeekG = d.PrepPerWindowG * float64(len(weekdays))
		d.PrepEndWinG = chainRateBytes(rate) * float64(winSec) / bytesPerG
		d.PrepRingWinG = chainPathWindowBytes(rate, winSec, mode, len(unique)) / bytesPerG
		d.PrepRingWeekG = d.PrepRingWinG * float64(len(weekdays))
		d.PrepRows = a.resolveChainRows(unique, nil)
		annotateChainRows(d.PrepRows, mode, rate, winSec)
		for _, row := range d.PrepRows {
			if row.Warn != "" {
				d.PrepHasWarn = true
			}
		}
	}
	a.renderChainPage(w, s, d)
}

func (a *App) chainStart(w http.ResponseWriter, r *http.Request, s *session) {
	rate, startMin, endMin, weekdays, members, errText := chainFormValues(r)
	if errText != "" {
		d := chainPageData{
			Prepared:     true,
			PrepRate:     rate,
			PrepStart:    fmtMin(startMin),
			PrepEnd:      fmtMin(endMin),
			PrepWeekdays: weekdays,
			PrepMembers:  r.FormValue("members"),
			PrepError:    errText,
			FormStart:    fmtMin(startMin),
			FormEnd:      fmtMin(endMin),
			FormWeekdays: weekdays,
		}
		a.renderChainPage(w, s, d)
		return
	}
	// Snapshot the dial addresses from the latest reports; a member
	// without one gets an empty address and its task will fail on
	// the previous hop — the confirmation page warned about this.
	// The session stores the member list as configured (a ring
	// keeps its trailing repeat); the topology is derived from it.
	_, unique, _ := chainTopology(members)
	addrs := map[string]string{}
	for _, row := range a.resolveChainRows(unique, nil) {
		addrs[row.Name] = row.Addr
	}
	now := time.Now()
	sess := &chainSessionState{
		ID:        randomTokenHex(8),
		Token:     randomTokenHex(16),
		RateMbps:  rate,
		StartMin:  startMin,
		EndMin:    endMin,
		Weekdays:  weekdays,
		Members:   members,
		Addrs:     addrs,
		CreatedAt: now,
	}
	// Starting adds a NEW session; existing ones keep running. The
	// schedule takes over from here: if now is inside a window the
	// members pick the task up on their next report (~15 s).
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
	if d.FormStart == "" {
		d.FormStart = "01:00"
	}
	if d.FormEnd == "" {
		d.FormEnd = "05:00"
	}
	if len(d.FormWeekdays) == 0 {
		d.FormWeekdays = []int{1, 2, 3, 4, 5, 6, 7}
	}
	d.WeekdayOpts = make([]chainWeekdayOpt, 0, 7)
	for iso := 1; iso <= 7; iso++ {
		opt := chainWeekdayOpt{Val: iso, Label: weekdayLabel(iso)}
		for _, sel := range d.FormWeekdays {
			if sel == iso {
				opt.Checked = true
			}
		}
		d.WeekdayOpts = append(d.WeekdayOpts, opt)
	}
	now := time.Now()
	for _, sess := range a.sortedChainSessions() {
		v := chainSessionView{
			Sess:        sess,
			Phase:       sess.phase(now),
			WindowText:  windowSummary(sess.StartMin, sess.EndMin),
			WeekdayText: weekdaySummary(sess.Weekdays),
			Mode:        sess.mode(),
		}
		v.PathText = chainPathText(v.Mode, sess.Members)
		winSec := sess.windowLenMin() * 60
		v.PerWindowG = chainSessionTotalBytes(sess.RateMbps, winSec) / bytesPerG
		v.PerWeekG = v.PerWindowG * float64(len(sess.Weekdays))
		v.EndWinG = chainRateBytes(sess.RateMbps) * float64(winSec) / bytesPerG
		uniq := sess.uniqueMembers()
		v.TotalWinG = chainPathWindowBytes(sess.RateMbps, winSec, v.Mode, len(uniq)) / bytesPerG
		v.TotalWeekG = v.TotalWinG * float64(len(sess.Weekdays))
		switch v.Phase {
		case "running":
			_, en, _ := sess.windowAt(now)
			v.PhaseLabel = "运行中（至 " + en.Format("15:04") + "）"
			if en.Day() != now.Day() {
				v.PhaseLabel = "运行中（至次日 " + en.Format("15:04") + "）"
			}
		case "waiting":
			ns := sess.nextStart(now)
			v.PhaseLabel = "等待中（下次：周" + weekdayLabel(isoWeekday(ns)) + " " + ns.Format("15:04") + "）"
		case "paused":
			v.PhaseLabel = "已暂停（手动）"
		}
		v.Rows = a.resolveChainRows(uniq, sess)
		annotateChainRows(v.Rows, v.Mode, sess.RateMbps, winSec)
		d.Sessions = append(d.Sessions, v)
	}
	renderChain(w, s, d)
}
