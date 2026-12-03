package main

import "testing"

func TestStatsResponseAcceptsSessionFileFromStats(t *testing.T) {
	run := &rpcRun{
		observedSessionID: "sess-1",
		statsRequest:      baselineStatsID,
	}
	line := []byte(`{"type":"response","id":"muxlio-baseline-stats","command":"get_session_stats","success":true,"data":{"sessionId":"sess-1","sessionFile":"/var/pi/sess.jsonl","tokens":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}}}`)
	run.statsResponse(baselineStatsID, line)
	if run.baseline == nil {
		t.Fatal("baseline stats dropped when sessionFile was absent from prior get_state")
	}
	if run.observedSessionFile != "/var/pi/sess.jsonl" {
		t.Fatalf("observedSessionFile = %q", run.observedSessionFile)
	}
}

func TestStatsResponseRejectsConflictingSessionFile(t *testing.T) {
	run := &rpcRun{
		observedSessionID:   "sess-1",
		observedSessionFile: "/var/pi/one.jsonl",
		statsRequest:        finalStatsID,
	}
	line := []byte(`{"type":"response","id":"muxlio-final-stats","command":"get_session_stats","success":true,"data":{"sessionId":"sess-1","sessionFile":"/var/pi/two.jsonl","tokens":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"total":2}}}`)
	run.statsResponse(finalStatsID, line)
	if run.finalStats != nil {
		t.Fatal("conflicting sessionFile accepted")
	}
}

func TestPiStatsDeltaAllowsMissingBaselineSessionFile(t *testing.T) {
	before := decodePiStats(t, `{"input":100,"output":20,"cacheRead":10,"cacheWrite":5,"total":135}`)
	before.SessionFile = ""
	after := decodePiStats(t, `{"input":120,"output":30,"cacheRead":13,"cacheWrite":7,"total":170}`)
	after.SessionFile = "/tmp/session.jsonl"
	a := newPiAccounting("1.0.0", piParams{})
	a.reconcile(before, after, "session", false)
	snapshot := a.finish()
	checkPiTotal(t, snapshot, "35")
}

func TestStatsResponseRejectsSessionFileOutsideAuthorizedStorage(t *testing.T) {
	run := &rpcRun{
		observedSessionID: "sess-1",
		statsRequest:      baselineStatsID,
		sessionCtx: &piSessionContext{
			sessionsDir: "/var/pi/sessions",
		},
	}
	line := []byte(`{"type":"response","id":"muxlio-baseline-stats","command":"get_session_stats","success":true,"data":{"sessionId":"sess-1","sessionFile":"/etc/passwd","tokens":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}}}`)
	run.statsResponse(baselineStatsID, line)
	if run.baseline != nil {
		t.Fatal("unauthorized sessionFile accepted")
	}
	if run.observedSessionFile != "" {
		t.Fatalf("observedSessionFile = %q", run.observedSessionFile)
	}
}
