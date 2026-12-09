package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// ---------- traffic chain: server side ----------
//
// The server holds at most one chain session. It is created from
// the /chain page (rate + duration, confirmed after the page shows
// the computed totals), persisted next to server-nodes.json and
// restored on boot. Members learn their task from the /api/report
// response (see chain.go); there is no separate control connection.
//
// Session phase is derived from the clock, never stored:
//   now < start_at                       -> scheduled
//   start_at <= now < start+dur+grace    -> running
//   later                                -> done
// A user-stopped session stays "stopped" and members are told to
// abort via chain_stop for a short window after the stop.

type chainSessionState struct {
	ID          string            `json:"id"`
	Token       string            `json:"token"`
	RateMbps    float64           `json:"rate_mbps"`
	DurationSec int               `json:"duration_sec"`
	StartAt     time.Time         `json:"start_at"`
	Members     []string          `json:"members"`
	Addrs       map[string]string `json:"addrs"` // member -> dial address, snapshotted at start
	CreatedAt   time.Time         `json:"created_at"`
	Stopped     bool              `json:"stopped"`
	StoppedAt   time.Time         `json:"stopped_at,omitempty"`
}

func (s *chainSessionState) phase(now time.Time) string {
	if s.Stopped {
		return "stopped"
	}
	if now.Before(s.StartAt) {
		return "scheduled"
	}
	end := s.StartAt.Add(time.Duration(s.DurationSec+chainGraceSec) * time.Second)
	if now.Before(end) {
		return "running"
	}
	return "done"
}

func (s *chainSessionState) isMember(node string) (int, bool) {
	for i, m := range s.Members {
		if m == node {
			return i, true
		}
	}
	return -1, false
}

// loadChainSession restores the persisted session at boot.
func (a *App) loadChainSession() {
	if a.chainFile == "" {
		return
	}
	b, err := os.ReadFile(a.chainFile)
	if err != nil {
		return
	}
	var s chainSessionState
	if json.Unmarshal(b, &s) != nil || s.ID == "" {
		return
	}
	a.chainSess = &s
	log.Printf("vpsmon: restored chain session %s (phase %s)", s.ID, s.phase(time.Now()))
}

// saveChainSessionLocked persists the current session; the caller
// must hold a.chainMu.
func (a *App) saveChainSessionLocked() {
	if a.chainFile == "" || a.chainSess == nil {
		return
	}
	b, err := json.Marshal(a.chainSess)
	if err != nil {
		return
	}
	tmp := a.chainFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		_ = os.Rename(tmp, a.chainFile)
	}
}

// chainResponseFor builds the /api/report reply for one reporting
// node: the plain ok, plus its chain task while a session is live,
// or a stop notice shortly after the user stopped the session.
func (a *App) chainResponseFor(node string) reportResponse {
	resp := reportResponse{OK: true}
	now := time.Now()
	a.chainMu.Lock()
	defer a.chainMu.Unlock()
	s := a.chainSess
	if s == nil {
		return resp
	}
	idx, member := s.isMember(node)
	if !member {
		return resp
	}
	if s.Stopped {
		if now.Sub(s.StoppedAt) < 2*time.Minute {
			resp.ChainStop = s.ID
		}
		return resp
	}
	if s.phase(now) == "done" {
		return resp
	}
	next := s.Members[(idx+1)%len(s.Members)]
	resp.Chain = &chainTask{
		SessionID:   s.ID,
		Token:       s.Token,
		RateMbps:    s.RateMbps,
		DurationSec: s.DurationSec,
		StartAt:     s.StartAt.Format(time.RFC3339),
		IsInitiator: idx == 0,
		NextAddr:    s.Addrs[next],
	}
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

type chainPageData struct {
	Order string // textarea content: saved chain_order or node names

	// prepare step
	Prepared      bool
	PrepRate      float64
	PrepDurMin    float64
	PrepPerNodeG  float64
	PrepRingG     float64
	PrepMembers   string // raw member text, echoed into the confirm form
	PrepRows      []chainMemberRow
	PrepHasWarn   bool
	PrepError     string
	MemberCount   int
	DefaultRate   float64
	DefaultDurMin float64

	// live session
	HasSession   bool
	Sess         *chainSessionState
	Phase        string
	ElapsedSec   int
	RemainingSec int
	PerNodeG     float64
	RingG        float64
	Rows         []chainMemberRow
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

// resolveChainRows maps member names to their latest reports: dial
// address (for the confirmation view), online flag and warnings.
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
		row.State = e.Report.Chain.State
		row.RXG = e.Report.Chain.RXG
		row.TXG = e.Report.Chain.TXG
		if forSession != nil {
			// During a live session the dial address is the one
			// snapshotted at start, not whatever the node says now.
			row.Addr = forSession.Addrs[name]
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
	cfg := a.getCfg()
	if r.Method == http.MethodPost {
		if !a.checkCSRF(w, r) {
			return
		}
		switch r.FormValue("step") {
		case "prepare":
			a.chainPrepare(w, r, s)
		case "start":
			a.chainStart(w, r, s)
		case "stop":
			a.chainMu.Lock()
			if a.chainSess != nil && !a.chainSess.Stopped && a.chainSess.phase(time.Now()) != "done" {
				a.chainSess.Stopped = true
				a.chainSess.StoppedAt = time.Now()
				a.saveChainSessionLocked()
			}
			a.chainMu.Unlock()
			http.Redirect(w, r, "/chain", http.StatusSeeOther)
		default:
			http.Error(w, "unknown step", http.StatusBadRequest)
		}
		return
	}
	_ = cfg
	a.renderChainPage(w, s, chainPageData{})
}

// chainFormValues parses and validates the shared form fields of
// the prepare/start steps.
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
	sess := &chainSessionState{
		ID:          randomTokenHex(8),
		Token:       randomTokenHex(16),
		RateMbps:    rate,
		DurationSec: int(durMin * 60),
		// Clients poll via reports every ~15s; 30s of lead time gets
		// the task to every member before the ring starts.
		StartAt:   time.Now().Add(30 * time.Second),
		Members:   members,
		Addrs:     addrs,
		CreatedAt: time.Now(),
	}
	a.chainMu.Lock()
	a.chainSess = sess
	a.saveChainSessionLocked()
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
	a.chainMu.Lock()
	sess := a.chainSess
	a.chainMu.Unlock()
	if sess != nil {
		d.HasSession = true
		d.Sess = sess
		d.Phase = sess.phase(now)
		d.PerNodeG = chainSessionTotalBytes(sess.RateMbps, sess.DurationSec) / bytesPerG
		d.RingG = d.PerNodeG * float64(len(sess.Members))
		if now.After(sess.StartAt) {
			d.ElapsedSec = int(now.Sub(sess.StartAt).Seconds())
			rem := int(sess.StartAt.Add(time.Duration(sess.DurationSec) * time.Second).Sub(now).Seconds())
			if rem < 0 {
				rem = 0
			}
			d.RemainingSec = rem
		}
		d.Rows = a.resolveChainRows(sess.Members, sess)
		// Live rows show the chain state from the latest reports
		// rather than the address-resolution warnings.
		byName := map[string]*nodeEntry{}
		for _, e := range a.mergedNodes() {
			byName[e.Report.Node] = e
		}
		for i := range d.Rows {
			d.Rows[i].Warn = ""
			if e, ok := byName[d.Rows[i].Name]; ok && e.Report.Chain.SessionID == sess.ID {
				d.Rows[i].State = e.Report.Chain.State
				d.Rows[i].RXG = e.Report.Chain.RXG
				d.Rows[i].TXG = e.Report.Chain.TXG
			} else if ok {
				d.Rows[i].State = e.Report.Chain.State
			}
		}
	}
	renderChain(w, s, d)
}
