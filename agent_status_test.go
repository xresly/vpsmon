package main

import "testing"

// Regression test: when the client agent is restarted (e.g. after a
// settings save), the old agent's deferred stop must not clear the new
// agent's running flag — otherwise the status page sticks on "not
// running" while the agent keeps reporting.
func TestAgentStatusGenerationGuard(t *testing.T) {
	s := &agentStatus{}
	s.startGen(1)
	if running, _, _, _ := s.snapshot(); !running {
		t.Fatal("gen 1 should be running")
	}
	// Restart: gen 2 starts before gen 1 has noticed its cancellation.
	s.startGen(2)
	s.stopGen(1) // stale agent exits late
	if running, _, _, _ := s.snapshot(); !running {
		t.Fatal("stale stopGen(1) cleared gen 2's running flag")
	}
	s.stopGen(2)
	if running, _, _, _ := s.snapshot(); running {
		t.Fatal("stopGen(2) should clear the running flag")
	}
}
