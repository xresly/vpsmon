package main

import (
	"fmt"
	"math"
	"net"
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

	ports := make([]int, nodes)
	mgrs := make([]*chainManager, nodes)
	for i := range mgrs {
		ports[i] = freeTCPPort(t)
		mgrs[i] = newChainManager()
		mgrs[i].setListenPort(ports[i])
	}
	start := time.Now().Add(1 * time.Second)
	for i := range mgrs {
		next := fmt.Sprintf("127.0.0.1:%d", ports[(i+1)%nodes])
		mgrs[i].handleTask(&chainTask{
			SessionID:   "test-session",
			Token:       "test-token",
			RateMbps:    rateMbps,
			DurationSec: durSec,
			StartAt:     start.Format(time.RFC3339),
			IsInitiator: i == 0,
			NextAddr:    next,
		})
	}

	deadline := time.Now().Add(90 * time.Second)
	for {
		allDone := true
		for _, m := range mgrs {
			st := m.snapshot()
			if st.State == "failed" {
				t.Fatalf("a node failed: %s", st.Error)
			}
			if st.State != "done" {
				allDone = false
			}
		}
		if allDone {
			break
		}
		if time.Now().After(deadline) {
			for i, m := range mgrs {
				st := m.snapshot()
				t.Logf("node%d state=%s rx=%.1f MB tx=%.1f MB err=%s", i, st.State,
					st.RXG*bytesPerG/1e6, st.TXG*bytesPerG/1e6, st.Error)
			}
			t.Fatal("ring did not finish in time")
		}
		time.Sleep(200 * time.Millisecond)
	}

	for i, m := range mgrs {
		st := m.snapshot()
		rx := st.RXG * bytesPerG
		tx := st.TXG * bytesPerG
		t.Logf("node%d rx=%.2f MB tx=%.2f MB (want ~%.0f MB each)", i, rx/1e6, tx/1e6, wantBytes/1e6)
		if rx < wantBytes*0.7 || rx > wantBytes*1.3 {
			t.Errorf("node%d rx %.0f bytes, want within 30%% of %.0f", i, rx, wantBytes)
		}
		if tx < wantBytes*0.7 || tx > wantBytes*1.3 {
			t.Errorf("node%d tx %.0f bytes, want within 30%% of %.0f", i, tx, wantBytes)
		}
	}
	// The initiator sends what it generates and receives the same
	// stream back around the ring, so its rx and tx must match.
	st0 := mgrs[0].snapshot()
	rx0, tx0 := st0.RXG*bytesPerG, st0.TXG*bytesPerG
	if math.Abs(rx0-tx0) > wantBytes*0.3 {
		t.Errorf("initiator rx %.0f vs tx %.0f differ by more than 30%% of %.0f", rx0, tx0, wantBytes)
	}
}
