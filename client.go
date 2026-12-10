package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ---------- report payload (shared with the server side) ----------

type TrafficReport struct {
	QuotaG          float64 `json:"quota_g"`
	CycleUsedG      float64 `json:"cycle_used_g"` // seed + counted this cycle, combined per traffic_mode
	CycleRXG        float64 `json:"cycle_rx_g"`   // counted only (no seed)
	CycleTXG        float64 `json:"cycle_tx_g"`
	RemainingG      float64 `json:"remaining_g"`
	Last5mG         float64 `json:"last5m_g"`
	Last5mRXG       float64 `json:"last5m_rx_g"`
	Last5mTXG       float64 `json:"last5m_tx_g"`
	Last5mWindowSec int     `json:"last5m_window_sec"`
	TodayG          float64 `json:"today_g"` // counted since local midnight, combined per traffic_mode
	TodayRXG        float64 `json:"today_rx_g"`
	TodayTXG        float64 `json:"today_tx_g"`
	TotalG          float64 `json:"total_g"` // lifetime counted, combined
	NextReset       string  `json:"next_reset"`
	Expiry          string  `json:"expiry"`
	DaysLeft        *int    `json:"days_left,omitempty"`
}

type Report struct {
	Node       string        `json:"node"`
	Hostname   string        `json:"hostname"`
	Version    string        `json:"version"`
	Time       string        `json:"time"`
	UptimeSec  float64       `json:"uptime_sec"`
	Kernel     string        `json:"kernel"`
	OS         string        `json:"os"`
	CPUPct     float64       `json:"cpu_pct"`
	CPUPct5m   float64       `json:"cpu_pct_5m"`
	Load1      float64       `json:"load1"`
	MemTotalG  float64       `json:"mem_total_g"`
	MemUsedG   float64       `json:"mem_used_g"`
	MemPct     float64       `json:"mem_pct"`
	DiskTotalG float64       `json:"disk_total_g"`
	DiskUsedG  float64       `json:"disk_used_g"`
	DiskPct    float64       `json:"disk_pct"`
	Traffic    TrafficReport `json:"traffic"`
	// Traffic chain additions (see chain.go): the address the
	// previous ring hop should dial, and this node's per-session
	// chain statuses (a node may be in several sessions at once).
	ChainAddr string        `json:"chain_addr,omitempty"`
	Chain     []chainStatus `json:"chain"`
}

// ---------- persistent accounting state ----------

type minuteSample struct {
	T      time.Time `json:"t"`
	LifeRX uint64    `json:"life_rx"`
	LifeTX uint64    `json:"life_tx"`
}

type agentState struct {
	BootID string   `json:"boot_id"`
	Ifaces []string `json:"ifaces"`
	// IfaceRaw holds the last-seen raw counters per counted
	// interface, so each interface's delta is computed against its
	// own baseline: an interface that appears later starts from
	// its then-current counters (no spike), a missing one keeps
	// its baseline, and a reset one contributes 0 for that sample.
	// Deliberately no omitempty: a state file written by this
	// version always carries the field (possibly {}), which is how
	// sample() tells it apart from a pre-multi-interface state
	// file that only has the summed LastRawRX/TX to migrate from.
	IfaceRaw     map[string]netCounters `json:"iface_raw"`
	LastRawRX    uint64                 `json:"last_raw_rx"` // summed raw counters, kept for state-file compatibility
	LastRawTX    uint64                 `json:"last_raw_tx"`
	LifeRX       uint64                 `json:"life_rx"`
	LifeTX       uint64                 `json:"life_tx"`
	SeedBytes    float64                `json:"seed_bytes"` // initial used for the current cycle
	NextReset    string                 `json:"next_reset"` // effective next reset moment (dtLayout)
	CfgNextReset string                 `json:"cfg_next_reset"`
	CycleStartRX uint64                 `json:"cycle_start_rx"`
	CycleStartTX uint64                 `json:"cycle_start_tx"`
	DayKey       string                 `json:"day_key"`      // local date ("2006-01-02") the day baseline belongs to
	DayStartRX   uint64                 `json:"day_start_rx"` // LifeRX at the first sample of DayKey
	DayStartTX   uint64                 `json:"day_start_tx"` // LifeTX at the first sample of DayKey

	// ResetAdvanced is set by sample() when a rollover pushed
	// NextReset forward; the runner persists it to the config.
	ResetAdvanced bool           `json:"-"`
	Samples       []minuteSample `json:"samples"`
	LastCPUTotal  uint64         `json:"last_cpu_total"`
	LastCPUIdle   uint64         `json:"last_cpu_idle"`
	CPUPcts       []float64      `json:"cpu_pcts"`
}

func combined(rx, tx uint64, mode string) uint64 {
	switch mode {
	case "out":
		return tx
	case "in":
		return rx
	case "max":
		if rx > tx {
			return rx
		}
		return tx
	default: // both
		return rx + tx
	}
}

// advanceReset moves a reset moment forward in 30-day steps until
// it is strictly in the future of now. rolled reports whether the
// moment had been reached at all (i.e. a cycle rollover is due).
func advanceReset(t, now time.Time) (time.Time, bool) {
	rolled := false
	for !now.Before(t) {
		t = t.AddDate(0, 0, 30)
		rolled = true
	}
	return t, rolled
}

func (a *agentState) save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func loadState(path string) (*agentState, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s agentState
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// sample takes one measurement: updates lifetime counters, cycle
// rollover, CPU history and the per-minute sample ring.
func (a *agentState) sample(cfg *ClientConfig, now time.Time) {
	a.sampleFrom(cfg, now, readNetDev(), readBootID())
}

// sampleFrom is sample with the /proc inputs injected, for tests.
//
// Traffic accounting is per interface: the counted set is the
// configured interface list (or the auto-resolved set), and each
// interface's delta is computed against its own stored baseline
// (IfaceRaw), then summed into the lifetime counters. The lifetime
// / cycle / day totals themselves are interface-agnostic, so
// widening the counted set (e.g. "auto" -> "eth0,eth1" on a dual-NIC
// box) continues from the stored totals with no jump: interfaces
// already counted keep counting from their baseline, newly added
// ones are baselined at their current counters and only contribute
// from the next sample on.
func (a *agentState) sampleFrom(cfg *ClientConfig, now time.Time, dev map[string]netCounters, boot string) {
	ifaces := pickInterfaces(cfg, dev)

	if a.IfaceRaw == nil {
		// State file from before per-interface baselines: it only
		// has the summed LastRawRX/TX. If exactly one interface was
		// counted, that sum is that interface's baseline and
		// counting continues seamlessly (including for a config
		// that now lists it among several). If several were summed
		// (auto fallback) the sum cannot be split, so every
		// interface re-baselines at its current counters and this
		// one sample counts 0 — no spike, at most one interval lost.
		a.IfaceRaw = map[string]netCounters{}
		if len(a.Ifaces) == 1 {
			a.IfaceRaw[a.Ifaces[0]] = netCounters{RX: a.LastRawRX, TX: a.LastRawTX}
		}
	}

	bootChanged := boot != "" && a.BootID != "" && boot != a.BootID

	// Drop baselines of interfaces no longer counted, so one that
	// is removed and later re-added starts from a fresh baseline
	// instead of diffing against a stale one.
	counted := make(map[string]bool, len(ifaces))
	for _, name := range ifaces {
		counted[name] = true
	}
	for name := range a.IfaceRaw {
		if !counted[name] {
			delete(a.IfaceRaw, name)
		}
	}

	var rawSum netCounters
	for _, name := range ifaces {
		cur, ok := dev[name]
		if !ok {
			// Configured but absent from /proc/net/dev: counts as
			// unchanged this sample; its baseline is kept so its
			// return diffs against where it left off. Across a
			// reboot the old baseline is meaningless, so drop it
			// and let the return be a fresh first sighting.
			if bootChanged {
				delete(a.IfaceRaw, name)
			}
			continue
		}
		rawSum.RX += cur.RX
		rawSum.TX += cur.TX
		if prev, seen := a.IfaceRaw[name]; seen {
			if bootChanged {
				// Rebooted: counters restarted at zero, the whole
				// current value is the delta since boot.
				a.LifeRX += cur.RX
				a.LifeTX += cur.TX
			} else {
				// A counter going backwards (interface recreated,
				// wrap) contributes 0 for that direction this
				// sample; the baseline below still updates.
				if cur.RX >= prev.RX {
					a.LifeRX += cur.RX - prev.RX
				}
				if cur.TX >= prev.TX {
					a.LifeTX += cur.TX - prev.TX
				}
			}
		}
		// First sighting of an interface: baseline only, so its
		// cumulative-since-boot counters never land as a spike.
		a.IfaceRaw[name] = cur
	}
	a.Ifaces = ifaces
	a.LastRawRX, a.LastRawTX = rawSum.RX, rawSum.TX
	if boot != "" {
		a.BootID = boot
	}

	// Day accounting: baseline the lifetime counters at the first
	// sample of each local day; "today" is the delta since then.
	// (The at-most-one-sample-interval straddling midnight is
	// attributed to the previous day.)
	if dk := now.Format("2006-01-02"); a.DayKey != dk {
		a.DayKey = dk
		a.DayStartRX = a.LifeRX
		a.DayStartTX = a.LifeTX
	}

	// Reset schedule: traffic runs in fixed 30-day cycles. The
	// config's next_reset is the authoritative schedule — adopt it
	// whenever it changes (settings edit, first run). Once the
	// moment passes, the cycle rolls over and the next reset is
	// exactly 30 days later, however long the agent was down.
	if cfg.NextReset != a.CfgNextReset {
		a.CfgNextReset = cfg.NextReset
		a.NextReset = cfg.NextReset
	}
	if a.NextReset != "" {
		if t, ok := parseDateTime(a.NextReset); ok {
			if nt, rolled := advanceReset(t, now); rolled {
				a.SeedBytes = 0
				a.CycleStartRX = a.LifeRX
				a.CycleStartTX = a.LifeTX
				a.NextReset = nt.Format(dtLayout)
				a.ResetAdvanced = true
			}
		}
	}

	// CPU percentage since the previous sample
	if total, idle, ok := readCPUTimes(); ok {
		if a.LastCPUTotal > 0 && total > a.LastCPUTotal {
			dt := float64(total - a.LastCPUTotal)
			di := float64(idle - a.LastCPUIdle)
			pct := (1 - di/dt) * 100
			if pct < 0 {
				pct = 0
			}
			if pct > 100 {
				pct = 100
			}
			a.CPUPcts = append(a.CPUPcts, pct)
			// keep roughly the last 5 minutes of samples, whatever the
			// configured sample interval is (at least 5 entries).
			keep := 5
			if cfg.SampleIntervalSec > 0 && 300/cfg.SampleIntervalSec > keep {
				keep = 300 / cfg.SampleIntervalSec
			}
			if len(a.CPUPcts) > keep {
				a.CPUPcts = a.CPUPcts[len(a.CPUPcts)-keep:]
			}
		}
		a.LastCPUTotal, a.LastCPUIdle = total, idle
	}

	a.Samples = append(a.Samples, minuteSample{T: now, LifeRX: a.LifeRX, LifeTX: a.LifeTX})
	// keep roughly the last 15 minutes of samples, whatever the
	// configured sample interval is (at least 15 entries), so the
	// past-5-minutes window always has a baseline to diff against.
	keepS := 15
	if cfg.SampleIntervalSec > 0 && 900/cfg.SampleIntervalSec > keepS {
		keepS = 900 / cfg.SampleIntervalSec
	}
	if len(a.Samples) > keepS {
		a.Samples = a.Samples[len(a.Samples)-keepS:]
	}
}

func (a *agentState) buildReport(cfg *ClientConfig, now time.Time) Report {
	mode := cfg.TrafficMode
	cycleRX := a.LifeRX - a.CycleStartRX
	cycleTX := a.LifeTX - a.CycleStartTX
	cycleUsedB := a.SeedBytes + float64(combined(cycleRX, cycleTX, mode))

	// traffic in the last ~5 minutes, from the sample ring
	var dRX, dTX uint64
	windowSec := 0
	if len(a.Samples) > 0 {
		target := now.Add(-5 * time.Minute)
		base := a.Samples[0]
		for _, s := range a.Samples {
			if s.T.Before(target) {
				base = s
			} else {
				break
			}
		}
		dRX = a.LifeRX - base.LifeRX
		dTX = a.LifeTX - base.LifeTX
		windowSec = int(now.Sub(base.T).Seconds())
	}

	rep := Report{
		Node:      cfg.NodeName,
		Hostname:  readHostname(),
		Version:   version,
		Time:      now.Format(time.RFC3339),
		UptimeSec: readUptimeSec(),
		Kernel:    readKernel(),
		OS:        readOSName(),
		Load1:     readLoad1(),
	}
	if n := len(a.CPUPcts); n > 0 {
		rep.CPUPct = a.CPUPcts[n-1]
		var sum float64
		for _, p := range a.CPUPcts {
			sum += p
		}
		rep.CPUPct5m = sum / float64(n)
	}
	if tot, avail, ok := readMem(); ok {
		rep.MemTotalG = float64(tot) / bytesPerG
		rep.MemUsedG = float64(tot-avail) / bytesPerG
		if tot > 0 {
			rep.MemPct = float64(tot-avail) / float64(tot) * 100
		}
	}
	if tot, used, ok := diskUsage("/"); ok {
		rep.DiskTotalG = float64(tot) / bytesPerG
		rep.DiskUsedG = float64(used) / bytesPerG
		if tot > 0 {
			rep.DiskPct = float64(used) / float64(tot) * 100
		}
	}
	todayRX := a.LifeRX - a.DayStartRX
	todayTX := a.LifeTX - a.DayStartTX
	nextReset := a.NextReset
	tr := TrafficReport{
		QuotaG:          cfg.QuotaG,
		CycleUsedG:      cycleUsedB / bytesPerG,
		CycleRXG:        float64(cycleRX) / bytesPerG,
		CycleTXG:        float64(cycleTX) / bytesPerG,
		TodayG:          float64(combined(todayRX, todayTX, mode)) / bytesPerG,
		TodayRXG:        float64(todayRX) / bytesPerG,
		TodayTXG:        float64(todayTX) / bytesPerG,
		Last5mG:         float64(combined(dRX, dTX, mode)) / bytesPerG,
		Last5mRXG:       float64(dRX) / bytesPerG,
		Last5mTXG:       float64(dTX) / bytesPerG,
		Last5mWindowSec: windowSec,
		TotalG:          float64(combined(a.LifeRX, a.LifeTX, mode)) / bytesPerG,
		NextReset:       nextReset,
		Expiry:          cfg.Expiry,
	}
	tr.RemainingG = tr.QuotaG - tr.CycleUsedG
	if tr.RemainingG < 0 {
		tr.RemainingG = 0
	}
	if exp, ok := parseDateTime(cfg.Expiry); ok {
		// whole calendar days from today to the expiry date; the
		// exact expiry moment travels in the Expiry field itself.
		expDay := time.Date(exp.Year(), exp.Month(), exp.Day(), 0, 0, 0, 0, now.Location())
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		d := int(expDay.Sub(today).Hours() / 24)
		tr.DaysLeft = &d
	}
	rep.Traffic = tr
	return rep
}

// sendReport posts one report and returns the response body: the
// server's reply doubles as the traffic-chain command channel (see
// chain.go), so the caller parses it for an optional chain task.
func sendReport(cfg *ClientConfig, rep Report) ([]byte, error) {
	b, err := json.Marshal(rep)
	if err != nil {
		return nil, err
	}
	url := cfg.ServerURL + "/api/report"
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("server returned %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64*1024))
}

// ---------- agent lifecycle (start/stop under the daemon) ----------

type agentStatus struct {
	mu           sync.RWMutex
	Running      bool
	gen          uint64 // generation of the agent that currently owns Running
	LastReportAt time.Time
	LastError    string
	LastReport   *Report
}

func (s *agentStatus) setReport(rep Report, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := rep
	s.LastReport = &cp
	s.LastReportAt = time.Now()
	if err != nil {
		s.LastError = err.Error()
	} else {
		s.LastError = ""
	}
}

func (s *agentStatus) snapshot() (running bool, lastAt time.Time, lastErr string, last *Report) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Running, s.LastReportAt, s.LastError, s.LastReport
}

// startGen marks the status running on behalf of agent generation g.
func (s *agentStatus) startGen(g uint64) {
	s.mu.Lock()
	s.gen = g
	s.Running = true
	s.mu.Unlock()
}

// stopGen marks the status stopped, but only if generation g is still
// the current one. When the agent is restarted, the old agent's exit
// runs after the new agent has already started; without this guard the
// old agent's deferred stop would clobber the new agent's running flag
// and the status would stick on "not running" while reports keep
// flowing.
func (s *agentStatus) stopGen(g uint64) {
	s.mu.Lock()
	if s.gen == g {
		s.Running = false
	}
	s.mu.Unlock()
}

// runAgent runs the client agent until ctx is cancelled. selfSink, when
// non-nil, receives every built report so the local WebUI can show this
// node even when it reports to a remote server. onAdvance, when non-nil,
// is called with the new next-reset moment after a cycle rollover so
// the caller can persist it back to the config.
func runAgent(ctx context.Context, cfg ClientConfig, stateFile string, status *agentStatus, gen uint64, selfSink func(Report), onAdvance func(string), chainMgr *chainManager) {
	status.startGen(gen)
	defer status.stopGen(gen)

	now := time.Now()
	state, err := loadState(stateFile)
	if err != nil {
		// first run: seed the current cycle with the configured
		// already-used figure; it is stored in the state file so
		// later config edits never apply it twice.
		state = &agentState{
			BootID:    readBootID(),
			SeedBytes: cfg.InitialUsedG * bytesPerG,
			IfaceRaw:  map[string]netCounters{},
		}
		dev := readNetDev()
		ifaces := pickInterfaces(&cfg, dev)
		state.Ifaces = ifaces
		for _, name := range ifaces {
			if cur, ok := dev[name]; ok {
				state.IfaceRaw[name] = cur
				state.LastRawRX += cur.RX
				state.LastRawTX += cur.TX
			}
		}
		if total, idle, ok := readCPUTimes(); ok {
			state.LastCPUTotal, state.LastCPUIdle = total, idle
		}
		log.Printf("vpsmon: agent first run for node %q, seeding cycle with %.2f G already used", cfg.NodeName, cfg.InitialUsedG)
	}
	state.sample(&cfg, now)
	if state.ResetAdvanced {
		state.ResetAdvanced = false
		if onAdvance != nil {
			onAdvance(state.NextReset)
		}
	}
	if err := state.save(stateFile); err != nil {
		log.Printf("vpsmon: saving state: %v", err)
	}
	report := func(t time.Time) {
		rep := state.buildReport(&cfg, t)
		if chainMgr != nil && cfg.ChainEnabled {
			chainMgr.setListenPort(cfg.ChainListenPort)
			rep.ChainAddr = cfg.chainAddr()
			rep.Chain = chainMgr.snapshot()
		}
		body, err := sendReport(&cfg, rep)
		status.setReport(rep, err)
		if selfSink != nil {
			selfSink(rep)
		}
		if err != nil {
			log.Printf("vpsmon: report failed: %v", err)
			return
		}
		// The report response is the chain command channel: it may
		// carry tasks for several sessions plus stop notices for
		// deleted ones.
		if chainMgr != nil && cfg.ChainEnabled && len(body) > 0 {
			var rr reportResponse
			if jerr := json.Unmarshal(body, &rr); jerr == nil {
				if len(rr.ChainStops) > 0 {
					chainMgr.handleStops(rr.ChainStops)
				}
				if len(rr.ChainTasks) > 0 {
					chainMgr.handleTasks(rr.ChainTasks)
				}
			}
		}
	}
	report(time.Now())

	sampleTicker := time.NewTicker(time.Duration(cfg.SampleIntervalSec) * time.Second)
	reportTicker := time.NewTicker(time.Duration(cfg.ReportIntervalSec) * time.Second)
	defer sampleTicker.Stop()
	defer reportTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			// one last sample so the state file is current
			state.sample(&cfg, time.Now())
			_ = state.save(stateFile)
			return
		case t := <-sampleTicker.C:
			state.sample(&cfg, t)
			if state.ResetAdvanced {
				state.ResetAdvanced = false
				if onAdvance != nil {
					onAdvance(state.NextReset)
				}
			}
			if err := state.save(stateFile); err != nil {
				log.Printf("vpsmon: saving state: %v", err)
			}
		case t := <-reportTicker.C:
			report(t)
		}
	}
}
