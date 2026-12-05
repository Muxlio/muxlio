package plan

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// unclaimedProver is implemented by stores that can prove a dispatch was never
// picked up by any worker, making it safe to replay.
type unclaimedProver interface {
	UnclaimedDispatch(activationID string) (bool, error)
}

type workerResultReader interface {
	WorkerResult(attemptID string) ([]byte, error)
}

type dispatchRequestReader interface {
	AssignmentRequest(attemptID string) ([]byte, error)
}

// checkActivationHistoryCompatibility rejects histories whose child invocations lack
// ownership, or IDs written with ambiguous delimiter joining. Ignoring these
// rows under the new identities could repeat effects.
// Recovery, retry and direct execution must all enforce this before changing work.
func checkActivationHistoryCompatibility(acts []state.Activation) error {
	for _, act := range acts {
		for i, part := range act.ScopePath {
			if strings.HasPrefix(part, "child:") && (i+1 == len(act.ScopePath) || !strings.HasPrefix(act.ScopePath[i+1], "invoke:")) {
				return fmt.Errorf("legacy child activation scopes have ambiguous invocation ownership; manual reconciliation required")
			}
		}
		if act.ID != identity.Activation(act.RunID, act.ScopePath, act.NodeID) {
			return fmt.Errorf("legacy activation identity uses ambiguous delimiters; manual reconciliation required")
		}
	}
	return nil
}

// RecoverRuns reconstructs engines from pinned plans and durable checkpoints.
// Dispatch recovery and epoch fencing happen in the coordinator store before
// engines re-enter the interpreter.
func RecoverRuns(store state.Store, executor workers.Executor) (map[string]*Engine, error) {
	runs, err := store.ListRuns()
	if err != nil {
		return nil, err
	}

	// Reconcile cancelled runs whose work was not fully fenced before a crash.
	// Recheck the state during fencing in case the run has since been retried.
	for _, run := range runs {
		if run.State == RunCancelled {
			if _, err := store.CancelRunWithWork(run.ID, nil); err != nil {
				return nil, err
			}
		}
	}

	engines := make(map[string]*Engine)
runsToRecover:
	for _, run := range runs {
		switch run.State {
		case RunSucceeded, RunFailed, RunCancelled:
			continue
		}
		// Fork creation is deliberately separate from execution. A restart
		// must not turn a dormant fork into an implicitly started run.
		if run.State == RunCreated && run.Fork != nil {
			continue
		}
		fail := func(reason string) error {
			if err := store.AppendEvent(run.ID, "run.recovery_blocked", run.ID, map[string]any{"reason": reason}); err != nil {
				return err
			}
			return store.SetRunError(run.ID, fmt.Errorf("muxlio: recovery requires manual reconciliation: %s", reason))
		}
		var p Plan
		if len(run.PlanJSON) == 0 {
			if err := fail("run has no pinned plan"); err != nil {
				return nil, err
			}
			continue
		}
		if err := json.Unmarshal(run.PlanJSON, &p); err != nil {
			if err := fail("pinned plan is invalid"); err != nil {
				return nil, err
			}
			continue
		}
		if err := p.VerifyDigest(); err != nil || p.Digest == "" || p.Digest != run.PlanDigest {
			if err := fail("pinned plan integrity check failed"); err != nil {
				return nil, err
			}
			continue
		}
		if errs := Validate(&p); hasErrors(errs) {
			if err := fail("pinned plan validation failed"); err != nil {
				return nil, err
			}
			continue
		}
		acts, err := store.ListActivations(run.ID)
		if err != nil {
			return nil, err
		}
		if err := checkActivationHistoryCompatibility(acts); err != nil {
			if err := fail(err.Error()); err != nil {
				return nil, err
			}
			continue
		}

		prover, _ := store.(unclaimedProver)
		resultReader, _ := store.(workerResultReader)
		requestReader, _ := store.(dispatchRequestReader)
		assignments, err := store.ListAssignments(run.ID)
		if err != nil {
			return nil, err
		}
		assignmentsByAct := make(map[string]state.Assignment, len(assignments))
		for _, as := range assignments {
			assignmentsByAct[as.ActivationID] = as
		}

		// Classify each activation individually using persisted evidence.
		// Never blanket-fail unrelated incomplete activations.
		preserved, requeued, uncertain := 0, 0, 0
		neverClaimed, committedResults, confirmedFailures, lostReplaySafe, detachedOperations := 0, 0, 0, 0, 0
		for _, act := range acts {
			if act.State == ActSucceeded {
				preserved++
				continue
			}
			// Timers, input waits and exhausted loop checkpoints retain their
			// activation state while the interpreter re-enters the wait.
			if act.State == ActWaiting {
				preserved++
				continue
			}
			if act.State == ActFailed || act.State == ActCancelled {
				confirmedFailures++
				continue
			}
			node := ActivationNode(&p, act)
			if node == nil {
				if err := fail(fmt.Sprintf("activation %q has no pinned node", act.ID)); err != nil {
					return nil, err
				}
				continue runsToRecover
			}
			if node.Kind != KindExecute {
				// Non-execute (pure/structural) node: always safe to replay.
				if err := store.SetActivationState(act.ID, ActQueued); err != nil {
					return nil, err
				}
				requeued++
				continue
			}

			attempts, err := store.ListExecutionAttempts(run.ID, act.ID)
			if err != nil {
				return nil, err
			}
			var latest *state.ExecutionAttempt
			for i := range attempts {
				if attempts[i].ID == identity.Attempt(act.ID, attempts[i].RetryNumber) && (latest == nil || attempts[i].RetryNumber > latest.RetryNumber) {
					latest = &attempts[i]
				}
			}

			if latest != nil && act.AttemptBase > 0 && latest.RetryNumber <= act.AttemptBase &&
				latest.State != "succeeded" && latest.AwaitReconciliationReason == "" {
				// Explicit retry already classified and retired this dispatch.
				requeued++
				continue
			}

			// 1. Committed result: attempt already succeeded or worker result is stored.
			hasCommittedResult := latest != nil && latest.State == "succeeded" && latest.Result != nil && latest.Result.ExecutionSucceeded
			if !hasCommittedResult && latest != nil && resultReader != nil {
				raw, err := resultReader.WorkerResult(latest.ID)
				if err != nil {
					return nil, err
				}
				hasCommittedResult = len(raw) > 0
			}
			if hasCommittedResult {
				committedResults++
				continue
			}

			// 2. Detached provider operation: resume polling using persisted remote task ref.
			if latest != nil && latest.State == "detached" {
				detachedOperations++
				continue
			}

			// 3. Never claimed: unclaimed dispatch or no assignment/attempt started.
			unclaimed := false
			if prover != nil {
				u, uErr := prover.UnclaimedDispatch(act.ID)
				if uErr != nil {
					return nil, uErr
				}
				unclaimed = u
			}
			assignment, hasAssignment := assignmentsByAct[act.ID]
			if unclaimed || (!hasAssignment && latest == nil) {
				if err := store.SetActivationState(act.ID, ActQueued); err != nil {
					return nil, err
				}
				neverClaimed++
				requeued++
				continue
			}

			// Classify a lost attempt using its admitted constraints when available.
			if latest != nil && latest.AwaitReconciliationReason == "" && state.ReplaySafeEffect(latest.Effect, latest.IdempotencyKey) {
				replaySafe := node.Session == nil && node.WorkspaceMode != "shared-write" && len(node.ConcurrencyKeys) == 0
				if requestReader != nil {
					raw, err := requestReader.AssignmentRequest(latest.ID)
					if err != nil {
						return nil, err
					}
					if len(raw) != 0 {
						var request workers.ExecuteRequest
						replaySafe = contract.DecodeJSON(raw, &request) == nil &&
							request.Session == nil && len(workers.ExclusiveDispatchKeys(request)) == 0
					}
				}
				if replaySafe {
					lostReplaySafe++
					continue
				}
			}
			if latest != nil && (latest.State == "failed" || latest.State == "cancelled" || latest.State == "resolved") && latest.AwaitReconciliationReason == "" {
				continue // The interpreter handles the recorded result and retry budget.
			}
			if latest != nil && assignment.State == "uncertain" && assignment.AttemptID == latest.ID &&
				latest.AwaitReconciliationReason == "" {
				latest.State = "awaiting_reconciliation"
				latest.AwaitReconciliationReason = state.UncertainRetryReason
				if err := store.RecordExecutionAttempt(*latest); err != nil {
					return nil, err
				}
			}
			uncertain++
		}

		if confirmedFailures > 0 && run.State != RunPaused {
			if err := fail("confirmed activation failure; retry required"); err != nil {
				return nil, err
			}
			continue
		}

		engines[run.ID] = NewEngineWithStore(&p, executor, store)
		if err := store.AppendEvent(run.ID, "run.recovered", run.ID, map[string]any{
			"preservedActivations": preserved,
			"requeuedActivations":  requeued,
			"uncertainExecutions":  uncertain,
			"neverClaimed":         neverClaimed,
			"committedResults":     committedResults,
			"confirmedFailures":    confirmedFailures,
			"lostReplaySafe":       lostReplaySafe,
			"detachedOperations":   detachedOperations,
		}); err != nil {
			return nil, err
		}
	}
	return engines, nil
}

// ActivationNode finds the declaration in the pinned graph that owns an activation.
func ActivationNode(p *Plan, act state.Activation) *Node {
	graph, ok := graphAtActivationScope(p, act.ScopePath)
	if !ok {
		return nil
	}
	for _, node := range graph.Nodes {
		if node.ID == act.NodeID {
			return &node
		}
	}
	return nil
}
