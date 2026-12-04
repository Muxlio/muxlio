package sqlite

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestSelectAgentAnySkipsExecutorDuringQuotaCooldown(t *testing.T) {
	s := openTemp(t)
	selectionRun(t, s)
	selectionWorker(t, s, "w1", 2, "agent/a", "agent/b")
	selectionDispatch(t, s, "first", workers.ExecuteRequest{Executor: "agent/a"})
	first, generation := admissionClaim(t, s, "w1")
	if first == nil || first.Executor != "agent/a" {
		t.Fatalf("expected initial claim against agent/a: %+v", first)
	}
	raw, err := json.Marshal(workers.ExecuteResult{
		Error: "quota", Availability: &contract.Availability{Reason: contract.AvailabilityQuotaExhausted, Message: "quota"},
	})
	if err != nil {
		t.Fatal(err)
	}
	a := state.Assignment{RunID: first.RunID, ActivationID: first.ActivationID, AssignmentID: first.AssignmentID,
		AttemptID: first.AttemptID, WorkerID: "w1", Generation: generation}
	if accepted, err := s.CompleteWorkerAssignment(a, "failed", time.Now(), raw); err != nil || !accepted {
		t.Fatalf("quota completion accepted=%v err=%v", accepted, err)
	}
	block, err := s.GetExecutorUnavailability(state.ExecutorBinding{WorkerID: "w1", Executor: "agent/a"})
	if err != nil || block == nil || block.Reason != contract.AvailabilityQuotaExhausted || block.RetryAt == nil || block.RetryAt.Sub(block.UpdatedAt) != workers.DefaultQuotaRetryAfter {
		t.Fatalf("expected default quota cooldown on agent/a: %+v, err=%v", block, err)
	}
	selectionDispatch(t, s, "next", workers.ExecuteRequest{
		Executor: "agent/any", AgentSelection: &workers.AgentSelectionPreferences{PreviousExecutors: []string{"agent/b"}},
	})
	d, _ := admissionClaim(t, s, "w1")
	if d == nil {
		t.Fatal("expected claim against available agent/b")
	}
	if d.Executor != "agent/b" {
		t.Fatalf("selected %q, want agent/b (skip unavailable agent/a)", d.Executor)
	}
}

func TestAvailabilityTrialUsesCoordinatorLeaseAndCompletion(t *testing.T) {
	for _, tc := range []struct {
		name         string
		terminal     string
		availability bool
		started      bool
		newerBlock   bool
		operator     bool
	}{
		{name: "succeeded", terminal: "succeeded", started: true},
		{name: "operator trial", terminal: "succeeded", started: true, operator: true},
		{name: "operator trial confirms quota", terminal: "failed", started: true, operator: true, availability: true},
		{name: "failed", terminal: "failed", started: true},
		{name: "renewed quota", terminal: "failed", availability: true, started: true},
		{name: "no launch evidence", terminal: "succeeded"},
		{name: "newer block", terminal: "succeeded", started: true, newerBlock: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTemp(t)
			selectionRun(t, s)
			selectionWorker(t, s, "remote", 3, "agent/test")
			binding := state.ExecutorBinding{WorkerID: "remote", Executor: "agent/test"}
			now := time.Now()
			future := now.Add(time.Hour)
			report := contract.Availability{Reason: contract.AvailabilityQuotaExhausted, RetryAt: &future}
			if err := s.MarkExecutorUnavailable(binding, report, now); err != nil {
				t.Fatal(err)
			}
			selectionDispatch(t, s, "trial", workers.ExecuteRequest{Executor: "agent/test"})
			selectionDispatch(t, s, "next", workers.ExecuteRequest{Executor: "agent/test"})
			if d, _ := admissionClaim(t, s, "remote"); d != nil {
				t.Fatalf("claimed before cooldown: %+v", d)
			}
			if tc.operator {
				queued, err := s.RequestExecutorQuotaTrial(binding, now)
				if err != nil || !queued {
					t.Fatalf("quota trial request failed: %v %v", queued, err)
				}
			} else {
				s.mu.Lock()
				_, err := s.db.Exec(`UPDATE executor_unavailability SET retry_at=? WHERE worker_id=? AND executor=?`,
					rfc3339(now.Add(-time.Minute)), binding.WorkerID, binding.Executor)
				s.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
			}
			trial, generation := admissionClaim(t, s, "remote")
			if trial == nil || trial.AttemptID != "trial" {
				t.Fatalf("expected a trial assignment: %+v", trial)
			}
			if d, _ := admissionClaim(t, s, "remote"); d != nil {
				t.Fatalf("claimed a second assignment during recovery: %+v", d)
			}
			if tc.newerBlock {
				report.RetryAt = &future
				if err := s.MarkExecutorUnavailable(binding, report, now.Add(time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			result := workers.ExecuteResult{}
			if tc.started {
				started := time.Now()
				result.WorkerStartedAt = &started
			}
			if tc.availability {
				report.RetryAt = nil
				result.Availability = &report
			}
			raw, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			a := state.Assignment{RunID: trial.RunID, ActivationID: trial.ActivationID, AssignmentID: trial.AssignmentID,
				AttemptID: trial.AttemptID, WorkerID: "remote", Generation: generation}
			if accepted, err := s.CompleteWorkerAssignment(a, tc.terminal, time.Now(), raw); err != nil || !accepted {
				t.Fatalf("completion accepted=%v err=%v", accepted, err)
			}
			block, err := s.GetExecutorUnavailability(binding)
			if err != nil {
				t.Fatal(err)
			}
			next, _ := admissionClaim(t, s, "remote")
			if tc.terminal == "succeeded" && tc.started && !tc.newerBlock {
				if block != nil || next == nil || next.AttemptID != "next" {
					t.Fatalf("successful assignment should unblock the executor: %+v %+v", block, next)
				}
			} else if block == nil || block.RetryAt == nil || !block.RetryAt.After(now) || next != nil {
				t.Fatalf("expected cooldown and no claim: %+v %+v", block, next)
			}
		})
	}
}

func TestPlacementCooldownTrialAdmitsExactlyOneWaitingAssignment(t *testing.T) {
	s := openTemp(t)
	selectionRun(t, s)
	selectionWorker(t, s, "w1", 4, "agent/a")
	now := time.Now()
	future := now.Add(time.Hour)
	binding := state.ExecutorBinding{WorkerID: "w1", Executor: "agent/a"}
	if err := s.MarkExecutorUnavailable(binding, contract.Availability{
		Reason: contract.AvailabilityQuotaExhausted, Message: "quota", RetryAt: &future,
	}, now); err != nil {
		t.Fatal(err)
	}
	// Two durable waiting dispatches for the same blocked executor.
	selectionDispatch(t, s, "wait-1", workers.ExecuteRequest{Executor: "agent/a"})
	selectionDispatch(t, s, "wait-2", workers.ExecuteRequest{Executor: "agent/a"})
	if d, _ := admissionClaim(t, s, "w1"); d != nil {
		t.Fatalf("nothing may be admitted during the cooldown: %+v", d)
	}
	// Cooldown elapses: exactly one assignment probes recovery.
	s.mu.Lock()
	_, err := s.db.Exec(`UPDATE executor_unavailability SET retry_at=? WHERE worker_id=? AND executor=?`,
		rfc3339(now.Add(-time.Minute)), binding.WorkerID, binding.Executor)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	trial, generation := admissionClaim(t, s, "w1")
	if trial == nil || trial.AttemptID != "wait-1" {
		t.Fatalf("expected a single recovery trial: %+v", trial)
	}
	if other, _ := admissionClaim(t, s, "w1"); other != nil {
		t.Fatalf("concurrent claims must stay fenced while the trial runs: %+v", other)
	}
	// The trial fails and reports renewed quota: both dispatches keep waiting
	// on the pushed cooldown instead of thrashing the binding.
	started := time.Now()
	result := workers.ExecuteResult{WorkerStartedAt: &started, Error: "quota",
		Availability: &contract.Availability{Reason: contract.AvailabilityQuotaExhausted, Message: "quota"}}
	raw, mErr := json.Marshal(result)
	if mErr != nil {
		t.Fatal(mErr)
	}
	if accepted, err := s.CompleteWorkerAssignment(state.Assignment{RunID: trial.RunID, ActivationID: trial.ActivationID,
		AssignmentID: trial.AssignmentID, AttemptID: trial.AttemptID, WorkerID: "w1", Generation: generation},
		"failed", time.Now(), raw); err != nil || !accepted {
		t.Fatalf("completion accepted=%v err=%v", accepted, err)
	}
	if d, _ := admissionClaim(t, s, "w1"); d != nil {
		t.Fatalf("renewed quota must keep waiting dispatches blocked: %+v", d)
	}
	block, err := s.GetExecutorUnavailability(binding)
	if err != nil {
		t.Fatal(err)
	}
	if block == nil || block.RetryAt == nil || !block.RetryAt.After(now) {
		t.Fatalf("failed trial must push the cooldown forward: %+v", block)
	}
	// Operator repair clears the block; the remaining waiting dispatch runs.
	if err := s.ClearExecutorUnavailable(binding); err != nil {
		t.Fatal(err)
	}
	next, _ := admissionClaim(t, s, "w1")
	if next == nil || next.AttemptID != "wait-2" {
		t.Fatalf("the second waiting dispatch must be admitted after repair: %+v", next)
	}
}
