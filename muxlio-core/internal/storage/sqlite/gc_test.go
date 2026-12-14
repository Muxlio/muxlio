package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/state"
)

func TestGCReachabilityAndDurableExpiration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "coordinator.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	local, err := artifacts.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(100 * time.Hour)
	policy := state.Retention{EventHistory: time.Hour, StdoutStderr: 2 * time.Hour, Artifacts: 3 * time.Hour, Caches: 4 * time.Hour}
	blobs := map[string]string{}
	put := func(name string) string {
		t.Helper()
		b, err := local.Put([]byte(name), "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		blobs[name] = b.Digest
		return b.Digest
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"active", "paused", "pinned", "deadline", "parent", "grandparent", "fork", "expired", "retained"} {
		digest := put(id)
		must(s.CreateRun(&state.Run{ID: id, Input: map[string]any{"file": map[string]any{"digest": digest}}}))
		if id != "active" && id != "fork" {
			must(s.SetRunState(id, "succeeded"))
		}
	}
	must(s.SetRunState("paused", "paused"))
	must(s.PinRetention("run", "pinned", true))
	deadline := now.Add(time.Hour)
	must(s.SetRunRetention("deadline", "", &deadline))
	must(s.SetRunRetention("parent", "grandparent", nil))
	// Setting a deadline later must preserve the existing parent dependency.
	must(s.SetRunRetention("parent", "", nil))
	must(s.SetRunRetention("fork", "parent", nil))
	must(s.SetRunRetention("retained", "", &deadline))
	// Retained final outputs and activation inputs protect nested references.
	output := put("output")
	must(s.SetRunOutput("retained", map[string]any{"nested": []any{map[string]any{"digest": output}}}))
	activation := put("activation")
	input, _ := json.Marshal(map[string]any{"ref": "cas://" + activation})
	// Escaped JSON strings must be decoded before discovering references.
	input = []byte(strings.ReplaceAll(string(input), "sha256:", `\u0073ha256:`))
	must(s.CreateActivation(&state.Activation{ID: "scope", RunID: "active", NodeID: "node", State: "running", Inputs: input}))
	snapshot := put("snapshot")
	must(s.AppendEvent("retained", state.EventArtifactSnapshot, "attempt", map[string]any{"snapshot": map[string]any{"digest": snapshot}}))
	orphan := put("orphan")
	pinnedArtifact := put("direct-pin")
	must(s.PinRetention("artifact", pinnedArtifact, true))
	// A pinned plan protects both artifacts and references to other plans.
	planArtifact := put("plan-artifact")
	planA := "sha256:" + strings.Repeat("a", 64)
	planB := "sha256:" + strings.Repeat("b", 64)
	must(s.SaveWorkflowVersion(planA, []byte(fmt.Sprintf(`{"child":"%s"}`, planB))))
	must(s.SaveWorkflowVersion(planB, []byte(fmt.Sprintf(`{"file":{"digest":"%s"}}`, planArtifact))))
	must(s.PinRetention("plan", planA, true))
	must(s.SaveWorkflowVersion("unused", []byte(`{}`)))
	// Reference shared with an expired run remains live through an active scope.
	must(s.CreateActivation(&state.Activation{ID: "shared", RunID: "active", NodeID: "shared", State: "running", Outputs: map[string]any{"digest": blobs["expired"]}}))
	must(s.SetActivationOutputs("shared", map[string]any{"digest": blobs["expired"]}))
	must(s.AppendLogChunk(state.LogChunk{RunID: "expired", ActivationID: "old", Stream: "stdout", Seq: 1, Data: []byte("log"), Timestamp: time.Now()}))
	before, err := s.GetEvents("expired", 0, 0)
	must(err)
	preview, err := s.CollectGarbage(local, policy, now, "")
	must(err)
	if len(preview.Artifacts) != 1 || preview.Artifacts[0].Digest != orphan || preview.Events["expired"] == 0 || preview.Logs["expired"] != 1 || len(preview.Plans) != 1 || preview.Plans[0] != "unused" {
		t.Fatalf("preview: %+v", preview)
	}
	if !local.Has(orphan) {
		t.Fatal("dry run removed bytes")
	}
	if _, err := s.CollectGarbage(local, policy, now, "wrong"); err == nil {
		t.Fatal("unreviewed cleanup accepted")
	}
	applied, err := s.CollectGarbage(local, policy, now, preview.Token)
	must(err)
	if !applied.Applied {
		t.Fatal("not applied")
	}
	for name, digest := range blobs {
		if name != "orphan" && !local.Has(digest) {
			t.Errorf("reachable %s removed", name)
		}
	}
	_, _, err = local.GetStream(context.Background(), orphan)
	if !errors.Is(err, artifacts.ErrExpired) {
		t.Fatalf("expired error: %v", err)
	}
	_, _, err = local.GetStream(context.Background(), "sha256:"+strings.Repeat("0", 64))
	if !errors.Is(err, artifacts.ErrNotFound) {
		t.Fatalf("missing error: %v", err)
	}
	must(s.Close())
	s, err = Open(dbPath)
	must(err)
	run, err := s.GetRun("pinned")
	must(err)
	if !run.Pinned {
		t.Fatal("pin lost on restart")
	}
	run, err = s.GetRun("deadline")
	must(err)
	if run.RetainedUntil == nil || !run.RetainedUntil.Equal(deadline) {
		t.Fatal("deadline lost")
	}
	must(s.AppendEvent("expired", "after-gc", "", nil))
	after, err := s.GetEvents("expired", 0, 0)
	must(err)
	if len(after) != 1 || after[0].Seq <= before[len(before)-1].Seq {
		t.Fatalf("event sequence reused: %+v", after)
	}
	must(s.PinRetention("plan", planA, false))
	second, err := s.CollectGarbage(local, policy, now, "")
	must(err)
	if len(second.Plans) != 2 {
		t.Fatalf("unpin failed: %+v", second)
	}
	// Invalidate a reviewed plan by making an orphan reachable before apply.
	newOrphan := put("new-orphan")
	preview, err = s.CollectGarbage(local, policy, now, "")
	must(err)
	must(s.SetRunOutput("active", map[string]any{"digest": newOrphan}))
	if _, err := s.CollectGarbage(local, policy, now, preview.Token); err == nil {
		t.Fatal("stale preview accepted")
	}
	if !local.Has(newOrphan) {
		t.Fatal("newly reachable artifact removed")
	}
}

func TestGCCategoryRetentionAndSnapshotRoots(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		events, logs, objects             time.Duration
		wantEvents, wantLogs, wantObjects bool
	}{
		{"independent", time.Hour, 200 * time.Hour, 200 * time.Hour, false, false, false},
		{"retained-history", 200 * time.Hour, time.Hour, time.Hour, false, true, false},
		{"snapshot-outlives-history", time.Hour, time.Hour, 200 * time.Hour, false, true, false},
		{"all-expired", time.Hour, time.Hour, time.Hour, true, true, true},
		{"disabled", 0, 0, 0, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTemp(t)
			local, err := artifacts.NewLocal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			b, err := local.Put([]byte("observed"), "")
			if err != nil {
				t.Fatal(err)
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(s.CreateRun(&state.Run{ID: "run"}))
			must(s.SetRunState("run", "failed"))
			must(s.AppendEvent("run", state.EventArtifactSnapshot, "attempt", map[string]any{"snapshot": map[string]any{"digest": b.Digest}}))
			must(s.CreateActivation(&state.Activation{ID: "act", RunID: "run", State: "failed"}))
			must(s.RecordExecutionAttempt(state.ExecutionAttempt{ID: "attempt", RunID: "run", ActivationID: "act", RetryNumber: 1, State: "failed"}))
			must(s.AppendLogChunk(state.LogChunk{RunID: "run", ActivationID: "act", AttemptID: "attempt", Stream: "stderr", Seq: 1, Data: []byte("err"), Timestamp: time.Now()}))
			must(s.RetryRun("run"))
			must(s.SetRunState("run", "failed"))
			policy := state.Retention{EventHistory: tc.events, StdoutStderr: tc.logs, Artifacts: tc.objects}
			preview, err := s.CollectGarbage(local, policy, time.Now().Add(100*time.Hour), "")
			must(err)
			_, err = s.CollectGarbage(local, policy, time.Now().Add(100*time.Hour), preview.Token)
			must(err)
			events, err := s.GetEvents("run", 0, 0)
			must(err)
			snapshots := 0
			for _, e := range events {
				if e.Type == state.EventArtifactSnapshot {
					snapshots++
				}
			}
			if (snapshots == 0) != tc.wantEvents {
				t.Errorf("snapshot count %d", snapshots)
			}
			logs, err := s.GetAttemptLogPage("run", "act", "attempt", false, 0, 1)
			must(err)
			if (len(logs) == 0) != tc.wantLogs {
				t.Errorf("logs %d", len(logs))
			}
			if (!local.Has(b.Digest)) != tc.wantObjects {
				t.Errorf("artifact presence %v", local.Has(b.Digest))
			}
		})
	}
}

func TestGCRetentionRejectsInvalidMetadata(t *testing.T) {
	s := openTemp(t)
	local, err := artifacts.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if err := s.CreateRun(&state.Run{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetRunRetention("a", "b", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunRetention("b", "a", nil); err == nil {
		t.Fatal("accepted ancestor cycle")
	}
	if err := s.SetRunRetention("a", "missing", nil); err == nil {
		t.Fatal("accepted missing parent")
	}
	if _, err := s.CollectGarbage(local, state.Retention{Artifacts: -1}, time.Now(), ""); err == nil {
		t.Fatal("accepted negative policy")
	}
	if _, err := s.db.Exec(`UPDATE runs SET input_json='broken' WHERE id='a'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CollectGarbage(local, state.DefaultRetention(), time.Now(), ""); err == nil {
		t.Fatal("corrupt roots ignored")
	}
}

func TestGCPersistedAuxiliaryRoots(t *testing.T) {
	for _, source := range []string{"diagnostic", "input-schema", "schedule-input", "pending-delivery", "requeued-delivery", "deadletter-delivery"} {
		t.Run(source, func(t *testing.T) {
			s := openTemp(t)
			local, err := artifacts.NewLocal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			blob, err := local.Put([]byte(source), "")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.CreateRun(&state.Run{ID: "active"}); err != nil {
				t.Fatal(err)
			}
			raw := fmt.Sprintf(`{"file":"cas://%s"}`, blob.Digest)
			switch source {
			case "diagnostic":
				// Diagnostics without an attempt record can arrive before dispatch.
				err = s.RecordWorkerDiagnostic("attempt", []byte(raw))
			case "input-schema":
				_, err = s.db.Exec(`INSERT INTO input_requests(run_id,request_id,name,schema_json,created_at) VALUES('active','input','input',?,?)`, raw, rfc3339(time.Now()))
			case "schedule-input":
				_, err = s.db.Exec(`INSERT INTO schedules(id,definition_json,plan_json) VALUES('schedule',?,'{}')`, raw)
			default:
				status := strings.TrimSuffix(source, "-delivery")
				_, err = s.db.Exec(`INSERT INTO subscription_deliveries(id,subscription_id,state,due,record_json) VALUES('delivery','subscription',?,0,?)`, status, raw)
			}
			if err != nil {
				t.Fatal(err)
			}
			policy := state.Retention{Artifacts: time.Hour}
			now := time.Now().Add(100 * time.Hour)
			preview, err := s.CollectGarbage(local, policy, now, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(preview.Artifacts) != 0 {
				t.Fatalf("reachable artifact selected: %+v", preview)
			}
			if _, err := s.CollectGarbage(local, policy, now, preview.Token); err != nil {
				t.Fatal(err)
			}
			if !local.Has(blob.Digest) {
				t.Fatal("reachable content removed")
			}
		})
	}
}

func TestGCUnfinishedScopesProtectTerminalRunAndForkAncestors(t *testing.T) {
	for _, status := range []string{"running", "reconciliation", "active-assignment", "uncertain-assignment"} {
		t.Run(status, func(t *testing.T) {
			s := openTemp(t)
			local, err := artifacts.NewLocal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			blob, err := local.Put([]byte(status), "")
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"parent", "child"} {
				if err := s.CreateRun(&state.Run{ID: id, Input: map[string]any{"digest": blob.Digest}}); err != nil {
					t.Fatal(err)
				}
				if err := s.SetRunState(id, "cancelled"); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.SetRunRetention("child", "parent", nil); err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(status, "-assignment") {
				_, err = s.db.Exec(`INSERT INTO assignments(activation_id,run_id,worker_id,generation,lease_until,state) VALUES('act','child','worker',1,?,?)`, rfc3339(time.Now()), strings.TrimSuffix(status, "-assignment"))
			} else {
				attempt := state.ExecutionAttempt{ID: "attempt", RunID: "child", ActivationID: "act", State: "running", Executor: "test"}
				if status == "reconciliation" {
					attempt.State = "failed"
					attempt.AwaitReconciliationReason = "operator resolution required"
				}
				err = s.RecordExecutionAttempt(attempt)
			}
			if err != nil {
				t.Fatal(err)
			}
			report, err := s.CollectGarbage(local, state.Retention{EventHistory: time.Hour, StdoutStderr: time.Hour, Artifacts: time.Hour}, time.Now().Add(100*time.Hour), "")
			if err != nil {
				t.Fatal(err)
			}
			if len(report.Artifacts) != 0 || len(report.Events) != 0 {
				t.Fatalf("unfinished scope or ancestor selected: %+v", report)
			}
		})
	}
}

func TestGCUnreadSubscriptionEventsRetainArtifacts(t *testing.T) {
	s := openTemp(t)
	local, err := artifacts.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	blob, err := local.Put([]byte("unread event only"), "")
	must(err)
	must(s.CreateRun(&state.Run{ID: "run"}))
	must(s.SetRunState("run", "succeeded"))
	must(s.AppendEvent("run", "custom.artifact", "", map[string]any{"digest": blob.Digest}))
	events, err := s.GetEvents("run", 0, 0)
	must(err)
	last := events[len(events)-1].Seq
	for _, id := range []string{"fast", "slow", "disabled"} {
		_, err = s.db.Exec(`INSERT INTO subscriptions(id,definition_json,secret) VALUES(?,?,'')`, id, fmt.Sprintf(`{"enabled":%t}`, id != "disabled"))
		must(err)
	}
	must(s.SetCursor("fast:run", last))
	policy := state.Retention{EventHistory: time.Hour, StdoutStderr: time.Hour, Artifacts: time.Hour}
	now := time.Now().Add(100 * time.Hour)
	preview, err := s.CollectGarbage(local, policy, now, "")
	must(err)
	if len(preview.Events) != 0 || len(preview.Artifacts) != 0 {
		t.Fatalf("unread subscription backlog selected: %+v", preview)
	}
	_, err = s.CollectGarbage(local, policy, now, preview.Token)
	must(err)
	remaining, err := s.GetEvents("run", 0, 0)
	must(err)
	if len(remaining) != len(events) || !local.Has(blob.Digest) {
		t.Fatal("subscription backlog lost")
	}
	must(s.SetCursor("slow:run", last))
	preview, err = s.CollectGarbage(local, policy, now, "")
	must(err)
	if preview.Events["run"] != len(events) || len(preview.Artifacts) != 1 {
		t.Fatalf("consumed history not collectible: %+v", preview)
	}
}

func TestGCApprovalRejectsReplacedLogRows(t *testing.T) {
	s := openTemp(t)
	local, err := artifacts.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.CreateRun(&state.Run{ID: "run"}))
	must(s.SetRunState("run", "succeeded"))
	_, err = s.db.Exec(`INSERT INTO log_chunks(run_id,activation_id,stream,seq,data,timestamp) VALUES('run','act','stdout',1,'reviewed',?)`, rfc3339(time.Now()))
	must(err)
	policy := state.Retention{StdoutStderr: time.Hour}
	now := time.Now().Add(100 * time.Hour)
	preview, err := s.CollectGarbage(local, policy, now, "")
	must(err)
	_, err = s.db.Exec(`UPDATE log_chunks SET seq=2,data='unreviewed' WHERE run_id='run'`)
	must(err)
	if _, err := s.CollectGarbage(local, policy, now, preview.Token); err == nil {
		t.Fatal("stale approval deleted replacement logs")
	}
	logs, err := s.GetLogChunks("run", "")
	must(err)
	if len(logs) != 1 || logs[0].Seq != 2 {
		t.Fatal("replacement log lost")
	}
}

func TestIdleGCWaitsForNonTerminalAndUncertainWork(t *testing.T) {
	for _, blocker := range []string{"created-run", "paused-run", "waiting-run", "active-assignment", "uncertain-assignment", "running-attempt", "queued-attempt", "detached-attempt", "awaiting-reconciliation-attempt", "reconciliation-attempt"} {
		t.Run(blocker, func(t *testing.T) {
			s := openTemp(t)
			local, err := artifacts.NewLocal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			blob, err := local.Put([]byte("expired-"+blocker), "")
			must(err)
			must(s.CreateRun(&state.Run{ID: "expired", Input: map[string]any{"digest": blob.Digest}}))
			must(s.SetRunState("expired", "succeeded"))
			must(s.CreateRun(&state.Run{ID: "blocker"}))
			switch blocker {
			case "created-run":
				must(s.SetRunState("blocker", "created"))
			case "paused-run":
				must(s.SetRunState("blocker", "paused"))
			case "waiting-run":
				must(s.SetRunState("blocker", "waiting"))
			case "active-assignment", "uncertain-assignment":
				must(s.SetRunState("blocker", "succeeded"))
				_, err = s.db.Exec(`INSERT INTO assignments(activation_id,run_id,worker_id,generation,lease_until,state) VALUES('act','blocker','worker',1,?,?)`, rfc3339(time.Now()), strings.TrimSuffix(blocker, "-assignment"))
				must(err)
			case "running-attempt", "queued-attempt", "detached-attempt":
				must(s.SetRunState("blocker", "succeeded"))
				must(s.RecordExecutionAttempt(state.ExecutionAttempt{ID: "attempt", RunID: "blocker", ActivationID: "act", State: strings.TrimSuffix(blocker, "-attempt"), Executor: "test"}))
			case "awaiting-reconciliation-attempt":
				// The state alone is unfinished/uncertain work, even with no
				// recorded reconciliation reason.
				must(s.SetRunState("blocker", "succeeded"))
				must(s.RecordExecutionAttempt(state.ExecutionAttempt{ID: "attempt", RunID: "blocker", ActivationID: "act", State: "awaiting_reconciliation", Executor: "test"}))
			case "reconciliation-attempt":
				must(s.SetRunState("blocker", "succeeded"))
				must(s.RecordExecutionAttempt(state.ExecutionAttempt{ID: "attempt", RunID: "blocker", ActivationID: "act", State: "failed", Executor: "test", AwaitReconciliationReason: "operator resolution required"}))
			}
			policy := state.Retention{EventHistory: time.Hour, StdoutStderr: time.Hour, Artifacts: time.Hour, Caches: time.Hour}
			now := time.Now().Add(100 * time.Hour)
			report, err := s.CollectIdleGarbage(local, policy, now, "", "")
			if err != nil || report != nil {
				t.Fatalf("idle cleanup ran while %s was pending: %+v %v", blocker, report, err)
			}
			if !local.Has(blob.Digest) {
				t.Fatalf("busy idle cleanup removed expired artifact while %s was pending", blocker)
			}
			// Once the blocker reaches a terminal/resolved state the same
			// idle check proceeds and collects the expired artifact.
			switch blocker {
			case "created-run", "paused-run", "waiting-run":
				must(s.SetRunState("blocker", "succeeded"))
			case "active-assignment", "uncertain-assignment":
				_, err = s.db.Exec(`UPDATE assignments SET state='cancelled' WHERE run_id='blocker'`)
				must(err)
			case "running-attempt", "queued-attempt", "detached-attempt", "awaiting-reconciliation-attempt", "reconciliation-attempt":
				_, err = s.db.Exec(`UPDATE execution_attempts SET state='failed',await_reconciliation_reason='' WHERE run_id='blocker'`)
				must(err)
			}
			preview, err := s.CollectIdleGarbage(local, policy, now, "", "")
			must(err)
			if preview == nil {
				t.Fatalf("idle cleanup still blocked after %s resolved", blocker)
			}
			applied, err := s.CollectIdleGarbage(local, policy, now, preview.Token, "")
			must(err)
			if !applied.Applied || local.Has(blob.Digest) {
				t.Fatalf("idle cleanup after %s resolved did not collect expired artifact: %+v", blocker, applied)
			}
		})
	}
}

func TestIdleGCWithDormantForkOrCancelledQueue(t *testing.T) {
	for _, scope := range []string{
		"dormant fork", "cancelled queue", "cancelled before enqueue",
		"cancelled after queue expiry", "completed retry after cancellation", "completed retry after a worker claim",
	} {
		t.Run(scope, func(t *testing.T) {
			s := openTemp(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			local, err := artifacts.NewLocal(t.TempDir())
			must(err)
			putRun := func(id string) string {
				t.Helper()
				blob, err := local.Put([]byte(id), "")
				must(err)
				must(s.CreateRun(&state.Run{ID: id, Input: map[string]any{"digest": blob.Digest}}))
				return blob.Digest
			}

			expiredDigest := putRun("expired")
			must(s.SetRunState("expired", "succeeded"))
			protectedDigest := putRun("protected")
			attempt := state.ExecutionAttempt{
				ID: "attempt", RunID: "protected", ActivationID: "act",
				RetryNumber: 1, State: "queued", Effect: "pure", Executor: "test",
			}
			if scope == "dormant fork" {
				must(s.SetRunState("protected", "succeeded"))
				must(s.CreateRun(&state.Run{ID: "fork", Fork: &state.ForkProvenance{SourceRunID: "protected"}}))
			} else {
				must(s.SetRunState("protected", "running"))
				must(s.CreateActivation(&state.Activation{ID: "act", NodeID: "node", RunID: "protected", State: "running"}))
				must(s.RecordExecutionAttempt(attempt))
				if scope != "cancelled before enqueue" {
					request, err := json.Marshal(map[string]any{"executor": "test", "queueDeadline": time.Now().Add(-time.Minute)})
					must(err)
					must(s.EnqueueDispatch(state.Dispatch{AssignmentID: "dispatch", ActivationID: "act",
						RunID: "protected", AttemptID: "attempt", Executor: "test", Request: request}))
				}
				if scope == "cancelled after queue expiry" {
					expired, err := s.ExpireQueuedAttempt(attempt.ID, time.Now())
					must(err)
					if !expired {
						t.Fatal("queue expiry did not apply")
					}
				}
				if scope == "completed retry after a worker claim" {
					_, err := s.ClaimAssignment(state.Assignment{RunID: "protected", ActivationID: "act",
						AttemptID: "attempt", AssignmentID: "dispatch", WorkerID: "worker", LeaseUntil: time.Now().Add(time.Minute)})
					must(err)
				}
				changed, err := s.CancelRunWithWork("protected", []string{"running"})
				must(err)
				if !changed {
					t.Fatal("cancellation did not apply")
				}
				if strings.HasPrefix(scope, "completed retry") {
					must(s.RetryRun("protected"))
					replacement := attempt
					replacement.ID, replacement.RetryNumber, replacement.State = "replacement", 2, "succeeded"
					if scope == "completed retry after a worker claim" {
						generation, err := s.ClaimAssignment(state.Assignment{RunID: "protected", ActivationID: "act",
							AttemptID: replacement.ID, AssignmentID: "new-dispatch", WorkerID: "worker", LeaseUntil: time.Now().Add(time.Minute)})
						must(err)
						completed, err := s.CompleteAssignment("act", generation)
						must(err)
						if !completed {
							t.Fatal("replacement claim did not complete")
						}
					}
					must(s.RecordExecutionAttempt(replacement))
					must(s.SetActivationState("act", "succeeded"))
					must(s.SetRunState("protected", "succeeded"))
				}
			}

			policy := state.DefaultRetention()
			now := time.Now().Add(48 * time.Hour)
			preview, err := s.CollectIdleGarbage(local, policy, now, "", "")
			must(err)
			if scope == "completed retry after a worker claim" {
				if preview != nil {
					t.Fatal("previous worker claim must still block cleanup")
				}
				return
			}
			if preview == nil {
				t.Fatalf("%s blocked automatic cleanup", scope)
			}
			report, err := s.CollectIdleGarbage(local, policy, now, preview.Token, "")
			must(err)
			if report == nil || !report.Applied || local.Has(expiredDigest) || !local.Has(protectedDigest) {
				t.Fatalf("cleanup should collect unrelated data and retain protected data: %+v", report)
			}

			if scope == "dormant fork" {
				must(s.SetRunState("fork", "running"))
			} else {
				attempt.AwaitReconciliationReason = "operator resolution required"
				must(s.RecordExecutionAttempt(attempt))
			}
			report, err = s.CollectIdleGarbage(local, policy, now, "", "")
			must(err)
			if report != nil {
				t.Fatalf("automatic cleanup should wait for active or uncertain work: %+v", report)
			}
		})
	}
}

func TestIdleGCAfterCancelledWorkerReturns(t *testing.T) {
	for _, tc := range []struct {
		name        string
		returned    bool
		legacy      bool
		pending     bool
		wantCleanup bool
	}{
		{name: "confirmed return", returned: true, wantCleanup: true},
		{name: "legacy confirmed return", returned: true, legacy: true, wantCleanup: true},
		{name: "evidence only"},
		{name: "pending remote operation", returned: true, pending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "coordinator.db")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			s, err := Open(path)
			must(err)
			defer func() { s.Close() }()
			local, err := artifacts.NewLocal(t.TempDir())
			must(err)
			blob, err := local.Put([]byte("unrelated expired data"), "")
			must(err)
			must(s.CreateRun(&state.Run{ID: "expired", Input: map[string]any{"digest": blob.Digest}}))
			must(s.SetRunState("expired", "succeeded"))

			must(s.CreateRun(&state.Run{ID: "run"}))
			must(s.SetRunState("run", "running"))
			must(s.CreateActivation(&state.Activation{ID: "act", NodeID: "node", RunID: "run", State: "running"}))
			must(s.RecordExecutionAttempt(state.ExecutionAttempt{
				ID: "attempt", RunID: "run", ActivationID: "act", RetryNumber: 1,
				State: "queued", Effect: "pure", Executor: "test",
			}))
			must(s.EnqueueDispatch(state.Dispatch{AssignmentID: "dispatch", ActivationID: "act",
				RunID: "run", AttemptID: "attempt", Executor: "test", Request: []byte(`{"executor":"test","effect":"pure"}`)}))
			must(s.RegisterWorker(state.Worker{ID: "worker", Capacity: 1,
				Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}))
			dispatch, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
			must(err)
			if dispatch == nil {
				t.Fatal("dispatch was never claimed")
			}
			assignments, err := s.ListAssignments("run")
			must(err)
			if len(assignments) != 1 {
				t.Fatalf("assignments: %+v", assignments)
			}
			changed, err := s.CancelRunWithWork("run", []string{"running"})
			must(err)
			if !changed {
				t.Fatal("cancellation did not apply")
			}

			var payload []byte
			if tc.legacy || tc.pending || !tc.returned {
				evidence := map[string]any{"assignment": assignments[0], "executorReturned": tc.returned}
				if tc.pending {
					evidence["remoteTask"] = map[string]any{"id": "remote", "pending": true}
				}
				payload, err = json.Marshal(evidence)
				must(err)
			}
			must(s.RecordFencedWorkerCompletion(assignments[0], "cancelled", payload, tc.returned))
			if tc.legacy {
				// Older coordinators kept the acknowledgement and receipt
				// but could crash before writing the attempt's final state.
				_, err = s.db.Exec(`UPDATE execution_attempts SET state='running',finished_at=?,failure='' WHERE id='attempt'`, rfc3339(time.Time{}))
				must(err)
			}
			must(s.Close())
			s, err = Open(path)
			must(err)
			_, err = s.CancelRunWithWork("run", nil)
			must(err)

			attempts, err := s.ListExecutionAttempts("run", "act")
			must(err)
			if len(attempts) != 1 {
				t.Fatalf("attempts: %+v", attempts)
			}
			wantState := "running"
			if tc.wantCleanup && !tc.legacy {
				wantState = "cancelled"
			}
			if attempts[0].State != wantState || (attempts[0].AwaitReconciliationReason != "") != tc.pending {
				t.Fatalf("attempt after reopen: %+v", attempts[0])
			}
			result, err := s.WorkerResult("attempt")
			must(err)
			if result != nil {
				t.Fatal("fenced acknowledgement committed a worker result")
			}

			policy, now := state.DefaultRetention(), time.Now().Add(48*time.Hour)
			preview, err := s.CollectIdleGarbage(local, policy, now, "", "")
			must(err)
			if (preview != nil) != tc.wantCleanup {
				t.Fatalf("idle cleanup preview: %+v", preview)
			}
			if tc.wantCleanup {
				report, err := s.CollectIdleGarbage(local, policy, now, preview.Token, "")
				must(err)
				if report == nil || !report.Applied || local.Has(blob.Digest) {
					t.Fatalf("cleanup did not collect unrelated data: %+v", report)
				}
			}
		})
	}
}

func TestIdleGCRetainsPinnedRunPlanAndArtifact(t *testing.T) {
	s := openTemp(t)
	local, err := artifacts.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	put := func(name string) string {
		t.Helper()
		b, err := local.Put([]byte(name), "")
		must(err)
		return b.Digest
	}
	expiredBlob := put("expired")
	pinnedBlob := put("pinned-run")
	for _, tc := range []struct{ id, digest string }{{"expired", expiredBlob}, {"pinned", pinnedBlob}} {
		id := tc.id
		must(s.CreateRun(&state.Run{ID: id, Input: map[string]any{"digest": tc.digest}}))
		must(s.SetRunState(id, "succeeded"))
		must(s.AppendLogChunk(state.LogChunk{RunID: id, ActivationID: "old", Stream: "stdout", Seq: 1, Data: []byte("log"), Timestamp: time.Now()}))
	}
	must(s.PinRetention("run", "pinned", true))
	pinnedArtifact := put("pinned-artifact")
	must(s.PinRetention("artifact", pinnedArtifact, true))
	planArtifact := put("pinned-plan-artifact")
	planA := "sha256:" + strings.Repeat("a", 64)
	must(s.SaveWorkflowVersion(planA, []byte(fmt.Sprintf(`{"file":{"digest":"%s"}}`, planArtifact))))
	must(s.PinRetention("plan", planA, true))
	must(s.SaveWorkflowVersion("unused", []byte(`{}`)))

	policy := state.Retention{EventHistory: time.Hour, StdoutStderr: time.Hour, Artifacts: time.Hour, Caches: time.Hour}
	now := time.Now().Add(100 * time.Hour)
	preview, err := s.CollectIdleGarbage(local, policy, now, "", "")
	must(err)
	if preview == nil {
		t.Fatal("idle cleanup did not run on an idle runtime")
	}
	for _, candidate := range preview.Artifacts {
		switch candidate.Digest {
		case pinnedBlob, pinnedArtifact, planArtifact:
			t.Fatalf("idle cleanup selected pinned artifact %s", candidate.Digest)
		}
	}
	if preview.Events["pinned"] != 0 || preview.Logs["pinned"] != 0 {
		t.Fatalf("idle cleanup selected pinned run history: %+v", preview)
	}
	for _, plan := range preview.Plans {
		if plan == planA {
			t.Fatal("idle cleanup selected pinned plan")
		}
	}
	applied, err := s.CollectIdleGarbage(local, policy, now, preview.Token, "")
	must(err)
	if !applied.Applied {
		t.Fatal("idle cleanup did not apply")
	}
	if local.Has(expiredBlob) {
		t.Fatal("idle cleanup retained expired artifact")
	}
	for name, digest := range map[string]string{"pinned run": pinnedBlob, "pinned artifact": pinnedArtifact, "pinned plan artifact": planArtifact} {
		if !local.Has(digest) {
			t.Errorf("idle cleanup removed %s", name)
		}
	}
	events, err := s.GetEvents("pinned", 0, 0)
	must(err)
	if len(events) == 0 {
		t.Fatal("idle cleanup removed pinned run events")
	}
	events, err = s.GetEvents("expired", 0, 0)
	must(err)
	if len(events) != 0 {
		t.Fatalf("idle cleanup retained expired events: %+v", events)
	}
}

// Terminal failed/cancelled runs and finished, resolved, or cancelled attempts
// and assignments must not block the automatic check forever: once work is
// finished the runtime is idle again and expired data is collected.
func TestIdleGCProceedsForTerminalRunsAndAttempts(t *testing.T) {
	s := openTemp(t)
	local, err := artifacts.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	blob, err := local.Put([]byte("expired-terminal"), "")
	must(err)
	must(s.CreateRun(&state.Run{ID: "expired", Input: map[string]any{"digest": blob.Digest}}))
	must(s.SetRunState("expired", "succeeded"))

	must(s.CreateRun(&state.Run{ID: "failed-run"}))
	must(s.SetRunState("failed-run", "failed"))
	must(s.RecordExecutionAttempt(state.ExecutionAttempt{ID: "attempt-failed", RunID: "failed-run", ActivationID: "act-failed", State: "failed", Executor: "test"}))
	_, err = s.db.Exec(`UPDATE execution_attempts SET state='resolved',await_reconciliation_reason='' WHERE id='attempt-failed'`)
	must(err)
	_, err = s.db.Exec(`INSERT INTO assignments(activation_id,run_id,worker_id,generation,lease_until,state) VALUES('act-failed','failed-run','worker',1,?,'cancelled')`, rfc3339(time.Now()))
	must(err)

	must(s.CreateRun(&state.Run{ID: "cancelled-run"}))
	must(s.SetRunState("cancelled-run", "cancelled"))
	must(s.RecordExecutionAttempt(state.ExecutionAttempt{ID: "attempt-cancelled", RunID: "cancelled-run", ActivationID: "act-cancelled", State: "cancelled", Executor: "test"}))

	policy := state.Retention{EventHistory: time.Hour, StdoutStderr: time.Hour, Artifacts: time.Hour, Caches: time.Hour}
	now := time.Now().Add(100 * time.Hour)
	preview, err := s.CollectIdleGarbage(local, policy, now, "", "")
	must(err)
	if preview == nil {
		t.Fatal("idle cleanup blocked by terminal failed/cancelled work")
	}
	applied, err := s.CollectIdleGarbage(local, policy, now, preview.Token, "")
	must(err)
	if !applied.Applied || local.Has(blob.Digest) {
		t.Fatalf("idle cleanup did not collect expired artifact: %+v", applied)
	}
}
