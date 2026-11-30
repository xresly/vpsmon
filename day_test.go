package main

import (
	"testing"
	"time"
)

func TestTodayTraffic(t *testing.T) {
	g := uint64(bytesPerG)
	st := &agentState{
		LifeRX:     10 * g,
		LifeTX:     2 * g,
		DayStartRX: 4 * g,
		DayStartTX: 1 * g,
	}
	cfg := &ClientConfig{NodeName: "t", TrafficMode: "both", QuotaG: 100}
	rep := st.buildReport(cfg, time.Now())
	if rep.Traffic.TodayRXG != 6 || rep.Traffic.TodayTXG != 1 || rep.Traffic.TodayG != 7 {
		t.Fatalf("today = rx %v tx %v combined %v, want 6/1/7",
			rep.Traffic.TodayRXG, rep.Traffic.TodayTXG, rep.Traffic.TodayG)
	}
	// traffic_mode is honoured for the combined figure
	cfg.TrafficMode = "out"
	rep = st.buildReport(cfg, time.Now())
	if rep.Traffic.TodayG != 1 {
		t.Fatalf("today (out) = %v, want 1", rep.Traffic.TodayG)
	}
}

func TestDayRolloverBaseline(t *testing.T) {
	// a state whose day baseline belongs to yesterday must re-baseline
	// at the first sample of today: today then counts from now.
	g := uint64(bytesPerG)
	st := &agentState{
		LifeRX:     10 * g,
		LifeTX:     2 * g,
		DayKey:     "2000-01-01",
		DayStartRX: 0,
		DayStartTX: 0,
		Ifaces:     nil,
	}
	// sample() reads this machine's real counters, so only the
	// rollover bookkeeping is asserted: DayKey becomes today and the
	// baseline equals the post-sample lifetime counters.
	st.sample(&ClientConfig{SampleIntervalSec: 30}, time.Now())
	if st.DayKey != time.Now().Format("2006-01-02") {
		t.Fatalf("day key = %q, want today", st.DayKey)
	}
	if st.DayStartRX != st.LifeRX || st.DayStartTX != st.LifeTX {
		t.Fatalf("baseline not reset to lifetime counters")
	}
}
