package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseInterfaceSetting(t *testing.T) {
	cases := []struct {
		in    string
		names []string
		auto  bool
		err   bool
	}{
		{"eth0,eth1", []string{"eth0", "eth1"}, false, false},
		{" eth0 , eth1 ", []string{"eth0", "eth1"}, false, false},
		{"eth0,,eth1,", []string{"eth0", "eth1"}, false, false},
		{"eth0", []string{"eth0"}, false, false},
		{"enp0s3.100", []string{"enp0s3.100"}, false, false},
		{"auto", nil, true, false},
		{" auto ", nil, true, false},
		{"", nil, true, false},
		{",", nil, false, true},
		{" , , ", nil, false, true},
		{"auto,eth0", nil, false, true},
		{"eth0,eth0", nil, false, true},
		{"lo,lo", nil, false, true},
		{"eth 0", nil, false, true},
		{"eth0/eth1", nil, false, true},
		{"eth0:1", nil, false, true},
		{"-eth0", nil, false, true},
		{"averylonginterfacename", nil, false, true},
	}
	for _, c := range cases {
		names, auto, err := parseInterfaceSetting(c.in)
		if c.err {
			if err == nil {
				t.Errorf("parseInterfaceSetting(%q): want error, got names=%v auto=%v", c.in, names, auto)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseInterfaceSetting(%q): unexpected error %v", c.in, err)
			continue
		}
		if auto != c.auto {
			t.Errorf("parseInterfaceSetting(%q): auto=%v, want %v", c.in, auto, c.auto)
		}
		if strings.Join(names, ",") != strings.Join(c.names, ",") {
			t.Errorf("parseInterfaceSetting(%q): names=%v, want %v", c.in, names, c.names)
		}
	}
}

func TestParseNetDev(t *testing.T) {
	dev := parseNetDev(strings.NewReader(`Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 1000 10 0 0 0 0 0 0 1000 10 0 0 0 0 0 0
  eth0: 2000 20 0 0 0 0 0 0 3000 30 0 0 0 0 0 0
  eth1: 4000 40 0 0 0 0 0 0 5000 50 0 0 0 0 0 0
`))
	if dev["eth0"] != (netCounters{RX: 2000, TX: 3000}) || dev["eth1"] != (netCounters{RX: 4000, TX: 5000}) {
		t.Errorf("parseNetDev = %v", dev)
	}
	// An explicit list is returned as configured even when an
	// interface is absent from the snapshot.
	cfg := &ClientConfig{Interface: "eth0,eth9"}
	if got := pickInterfaces(cfg, dev); strings.Join(got, ",") != "eth0,eth9" {
		t.Errorf("pickInterfaces explicit with missing = %v", got)
	}
}

// samplerState builds a state with per-interface baselines already
// established, as after the first sample of a running agent.
func samplerState(baselines map[string]netCounters) *agentState {
	return &agentState{
		BootID:   "boot-1",
		IfaceRaw: baselines,
		DayKey:   time.Now().Format("2006-01-02"),
	}
}

func TestSampleTwoInterfacesSum(t *testing.T) {
	cfg := &ClientConfig{Interface: "eth0,eth1", SampleIntervalSec: 15}
	st := samplerState(map[string]netCounters{
		"eth0": {RX: 1000, TX: 2000},
		"eth1": {RX: 5000, TX: 6000},
	})
	now := time.Now()
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 1600, TX: 2600},
		"eth1": {RX: 5900, TX: 6900},
	}, "boot-1")
	if st.LifeRX != 1500 || st.LifeTX != 1500 {
		t.Fatalf("life = rx %d tx %d, want 1500/1500", st.LifeRX, st.LifeTX)
	}
	if st.LastRawRX != 7500 || st.LastRawTX != 9500 {
		t.Fatalf("last raw sum = %d/%d, want 7500/9500", st.LastRawRX, st.LastRawTX)
	}
}

func TestSampleInterfaceAppearsLaterNoSpike(t *testing.T) {
	cfg := &ClientConfig{Interface: "eth0,eth1", SampleIntervalSec: 15}
	st := samplerState(map[string]netCounters{"eth0": {RX: 1000, TX: 1000}})
	now := time.Now()
	// eth1 missing: only eth0 counts.
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 1100, TX: 1100},
	}, "boot-1")
	if st.LifeRX != 100 || st.LifeTX != 100 {
		t.Fatalf("after missing sample life = %d/%d, want 100/100", st.LifeRX, st.LifeTX)
	}
	// eth1 appears with huge cumulative counters: baseline only.
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 1200, TX: 1200},
		"eth1": {RX: 1_000_000_000, TX: 2_000_000_000},
	}, "boot-1")
	if st.LifeRX != 200 || st.LifeTX != 200 {
		t.Fatalf("appearance spiked: life = %d/%d, want 200/200", st.LifeRX, st.LifeTX)
	}
	// From then on eth1 deltas count normally.
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 1200, TX: 1200},
		"eth1": {RX: 1_000_000_050, TX: 2_000_000_070},
	}, "boot-1")
	if st.LifeRX != 250 || st.LifeTX != 270 {
		t.Fatalf("life = %d/%d, want 250/270", st.LifeRX, st.LifeTX)
	}
}

func TestSampleMissingKeepsBaseline(t *testing.T) {
	cfg := &ClientConfig{Interface: "eth0,eth1", SampleIntervalSec: 15}
	st := samplerState(map[string]netCounters{
		"eth0": {RX: 1000, TX: 1000},
		"eth1": {RX: 5000, TX: 5000},
	})
	now := time.Now()
	// All missing: nothing counts, baselines survive.
	st.sampleFrom(cfg, now, map[string]netCounters{}, "boot-1")
	if st.LifeRX != 0 || st.LifeTX != 0 {
		t.Fatalf("all-missing counted: %d/%d", st.LifeRX, st.LifeTX)
	}
	// eth1 still missing; eth0 diffs against its kept baseline.
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 1300, TX: 1400},
	}, "boot-1")
	// eth1 returns: diffs against where it left off.
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 1300, TX: 1400},
		"eth1": {RX: 5300, TX: 5600},
	}, "boot-1")
	if st.LifeRX != 600 || st.LifeTX != 1000 {
		t.Fatalf("life = %d/%d, want 600/1000", st.LifeRX, st.LifeTX)
	}
}

func TestSampleCounterResetPerInterface(t *testing.T) {
	cfg := &ClientConfig{Interface: "eth0,eth1", SampleIntervalSec: 15}
	st := samplerState(map[string]netCounters{
		"eth0": {RX: 10000, TX: 10000},
		"eth1": {RX: 5000, TX: 5000},
	})
	now := time.Now()
	// eth0 recreated: RX counter restarted (backwards), TX kept
	// counting. eth1 unaffected.
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 50, TX: 10300},
		"eth1": {RX: 5400, TX: 5600},
	}, "boot-1")
	if st.LifeRX != 400 || st.LifeTX != 900 {
		t.Fatalf("life = %d/%d, want 400/900 (reset direction counts 0)", st.LifeRX, st.LifeTX)
	}
	// Next sample diffs against the new eth0 baseline.
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 150, TX: 10300},
		"eth1": {RX: 5400, TX: 5600},
	}, "boot-1")
	if st.LifeRX != 500 || st.LifeTX != 900 {
		t.Fatalf("life = %d/%d, want 500/900", st.LifeRX, st.LifeTX)
	}
}

func TestSampleSingleInterfaceAndReboot(t *testing.T) {
	cfg := &ClientConfig{Interface: "eth0", SampleIntervalSec: 15}
	st := samplerState(map[string]netCounters{"eth0": {RX: 1000, TX: 2000}})
	now := time.Now()
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 1500, TX: 2800},
	}, "boot-1")
	if st.LifeRX != 500 || st.LifeTX != 800 {
		t.Fatalf("life = %d/%d, want 500/800", st.LifeRX, st.LifeTX)
	}
	// Reboot: counters restarted at zero, whole value is the delta.
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 300, TX: 400},
	}, "boot-2")
	if st.LifeRX != 800 || st.LifeTX != 1200 {
		t.Fatalf("after reboot life = %d/%d, want 800/1200", st.LifeRX, st.LifeTX)
	}
	if st.BootID != "boot-2" {
		t.Fatalf("boot id = %q", st.BootID)
	}
}

// The acck upgrade path: a pre-1.9.1 state file (summed baseline for
// the single counted interface, no iface_raw) plus a config widened
// to "eth0,eth1" must continue from the stored totals with no jump —
// eth0 keeps counting from its baseline, eth1 is baselined at its
// current counters and only contributes from the next sample.
func TestSampleMigratesOldStateToMultiInterface(t *testing.T) {
	old := `{"boot_id":"boot-1","ifaces":["eth0"],"last_raw_rx":1000,"last_raw_tx":2000,` +
		`"life_rx":100000,"life_tx":200000,"seed_bytes":1073741824,` +
		`"cycle_start_rx":90000,"cycle_start_tx":190000,"day_key":"` +
		time.Now().Format("2006-01-02") + `","day_start_rx":99000,"day_start_tx":199000}`
	var st agentState
	if err := json.Unmarshal([]byte(old), &st); err != nil {
		t.Fatal(err)
	}
	if st.IfaceRaw != nil {
		t.Fatal("old state should have nil IfaceRaw")
	}
	cfg := &ClientConfig{Interface: "eth0,eth1", SampleIntervalSec: 15, TrafficMode: "both", QuotaG: 1000}
	now := time.Now()
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 1100, TX: 2200},
		"eth1": {RX: 15_000_000_000, TX: 16_000_000_000},
	}, "boot-1")
	if st.LifeRX != 100100 || st.LifeTX != 200200 {
		t.Fatalf("migration jumped: life = %d/%d, want 100100/200200", st.LifeRX, st.LifeTX)
	}
	rep := st.buildReport(cfg, now)
	wantUsed := (float64(bytesPerG) + 10000 + 10000 + 100 + 200) / bytesPerG
	if rep.Traffic.CycleUsedG != wantUsed {
		t.Fatalf("cycle used = %v, want %v (seed + counted, no jump)", rep.Traffic.CycleUsedG, wantUsed)
	}
	// Next sample: both interfaces count.
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 1200, TX: 2400},
		"eth1": {RX: 15_000_001_000, TX: 16_000_002_000},
	}, "boot-1")
	if st.LifeRX != 101200 || st.LifeTX != 202400 {
		t.Fatalf("life = %d/%d, want 101200/202400", st.LifeRX, st.LifeTX)
	}
	// The saved state now carries per-interface baselines.
	b, err := json.Marshal(&st)
	if err != nil {
		t.Fatal(err)
	}
	var round agentState
	if err := json.Unmarshal(b, &round); err != nil {
		t.Fatal(err)
	}
	if round.IfaceRaw["eth1"] != (netCounters{RX: 15_000_001_000, TX: 16_000_002_000}) {
		t.Fatalf("round-tripped baselines = %v", round.IfaceRaw)
	}
}

// An old state whose summed baseline covered several interfaces
// (auto fallback) cannot be split: the first sample re-baselines
// everything and counts 0 rather than spiking.
func TestSampleMigratesOldSummedState(t *testing.T) {
	st := &agentState{
		BootID:    "boot-1",
		Ifaces:    []string{"eth0", "eth1"},
		LastRawRX: 6000,
		LastRawTX: 8000,
		LifeRX:    50000,
		LifeTX:    60000,
		DayKey:    time.Now().Format("2006-01-02"),
	}
	cfg := &ClientConfig{Interface: "eth0,eth1", SampleIntervalSec: 15}
	now := time.Now()
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 1600, TX: 2600},
		"eth1": {RX: 5900, TX: 6900},
	}, "boot-1")
	if st.LifeRX != 50000 || st.LifeTX != 60000 {
		t.Fatalf("summed migration counted: %d/%d", st.LifeRX, st.LifeTX)
	}
	st.sampleFrom(cfg, now, map[string]netCounters{
		"eth0": {RX: 1700, TX: 2700},
		"eth1": {RX: 6000, TX: 7000},
	}, "boot-1")
	if st.LifeRX != 50200 || st.LifeTX != 60200 {
		t.Fatalf("life = %d/%d, want 50200/60200", st.LifeRX, st.LifeTX)
	}
}

func TestLoadAppConfigInterfaceValidation(t *testing.T) {
	dir := t.TempDir()
	write := func(iface string) string {
		p := filepath.Join(dir, "config.json")
		body := `{"version":1,"web":{"port":48096,"username":"admin","password":"x"},` +
			`"client":{"enabled":true,"interface":` + quoteJSON(iface) + `}}`
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg, err := loadAppConfig(write(" eth0 , eth1 "))
	if err != nil {
		t.Fatalf("multi-interface config rejected: %v", err)
	}
	if cfg.Client.Interface != "eth0,eth1" {
		t.Fatalf("interface not normalized: %q", cfg.Client.Interface)
	}
	if _, err := loadAppConfig(write("auto")); err != nil {
		t.Fatalf("auto rejected: %v", err)
	}
	for _, bad := range []string{",", "auto,eth0", "eth0,eth0", "eth 0"} {
		if _, err := loadAppConfig(write(bad)); err == nil {
			t.Errorf("interface %q: want load error", bad)
		}
	}
}

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
