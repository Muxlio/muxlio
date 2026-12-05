package plan

import (
	"fmt"
	"strings"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

const (
	// defaultPlacementPollInterval bounds availability re-checks while an
	// eligible executor is awaited.
	defaultPlacementPollInterval = 500 * time.Millisecond
	// placementWaitEvent persists the original queue deadline for a logical
	// attempt so restarts cannot extend the placement window.
	placementWaitEvent = "placement.wait"
	// placementWaitingEvent makes the current blocking reason visible while a
	// run waits for an eligible executor.
	placementWaitingEvent = "placement.waiting"
)

// placementWaitEnabled reports whether the pinned plan opts into the
// versioned durable placement policy.
func (e *Engine) placementWaitEnabled() bool {
	return e.plan != nil && e.plan.Placement.waitingEnabled()
}

// placementCandidates returns the executors this attempt may run on, in
// preference order. Explicit requirements win: keyed effect replay, pinned
// session affinity and protected invocations restrict placement to the bound
// executor; otherwise authorized fallbacks extend the primary choice. The
// primary is always retained: prepare and dispatch enforce its own
// authorization and capability checks.
func (e *Engine) placementCandidates(req workers.ExecuteRequest, node *Node, primary string, restricted, allowFallback bool, ceiling *state.ExecutionAuthority) []string {
	candidates := []string{primary}
	if restricted || !allowFallback || workers.IsAnyAgent(primary) {
		return candidates
	}
	return append(candidates, e.placementAuthorizedFallbacks(req, node, primary, ceiling)...)
}

// placementAuthorizedFallbacks returns authorized node fallbacks in preference
// order, omitting excluded or duplicate executors.
func (e *Engine) placementAuthorizedFallbacks(req workers.ExecuteRequest, node *Node, primary string, ceiling *state.ExecutionAuthority) []string {
	if node == nil || len(node.FallbackExecutors) == 0 {
		return nil
	}
	excluded := make(map[string]bool, len(node.ExcludedExecutors))
	for _, x := range node.ExcludedExecutors {
		excluded[x] = true
	}
	out := make([]string, 0, len(node.FallbackExecutors))
	for _, fb := range node.FallbackExecutors {
		if fb == "" || excluded[fb] || fb == primary || workers.IsAnyAgent(fb) {
			continue
		}
		if !placementCandidateAuthorized(req, fb, ceiling) {
			continue
		}
		out = append(out, fb)
	}
	return out
}

// placementCandidateAuthorized reports whether the operator authority ceiling
// permits dispatching req to the executor.
func placementCandidateAuthorized(req workers.ExecuteRequest, executor string, ceiling *state.ExecutionAuthority) bool {
	if ceiling == nil {
		return true
	}
	probe := req
	probe.Executor = executor
	_, err := workers.ConstrainExecuteRequestByAuthority(probe, ceiling)
	return err == nil
}

// executorAdmissionBlock returns the durable unavailability row that blocks
// admitting the executor right now, or nil when the executor is eligible.
func (e *Engine) executorAdmissionBlock(executor string, node *Node) (*state.ExecutorUnavailability, error) {
	_ = node
	store, _ := e.store.(workers.AvailabilityStore)
	if store == nil || executor == "" || workers.IsAnyAgent(executor) {
		return nil, nil
	}
	// The injected clock keeps admission blocks consistent with the durable
	// retry eligibility under deterministic tests.
	now := e.clock()
	if workerID := e.knownAvailabilityWorkerID(); workerID != "" {
		u, err := store.GetExecutorUnavailability(state.ExecutorBinding{WorkerID: workerID, Executor: executor})
		if err != nil {
			return nil, err
		}
		if state.AvailabilityBlocksAdmission(u, now) {
			return u, nil
		}
		return nil, nil
	}
	return e.namedExecutorBlockedOnAllWorkers(store, executor, now)
}

// awaitPlacementExecutor returns the first candidate admissible right now.
// When every candidate is unavailable it waits, without consuming any
// invocation or retry budget, until one becomes eligible or the original
// queue deadline persisted for this logical attempt (or the run deadline)
// elapses. Authentication failures remain visible through the blocking reason
// and placement events; an operator recheck or repair unblocks the wait, and
// the bounded deadline guarantees they never become silent infinite retries.
func (e *Engine) awaitPlacementExecutor(runID, actID string, node *Node, candidates []string, retryNumber int) (string, error) {
	deadline, err := e.placementQueueDeadline(runID, actID, retryNumber, node)
	if err != nil {
		return "", err
	}
	poll := e.plan.Placement.pollInterval()
	lastReason := ""
	for {
		if err := e.checkpoint(); err != nil {
			return "", err
		}
		available := ""
		var blocked []*state.ExecutorUnavailability
		for _, cand := range candidates {
			if workers.IsAnyAgent(cand) {
				// Deferred any-agent selection is paced by the admission
				// queue, not by durable unavailability rows.
				available = cand
				break
			}
			row, lookupErr := e.executorAdmissionBlock(cand, node)
			if lookupErr != nil {
				return "", lookupErr
			}
			if row == nil {
				available = cand
				break
			}
			blocked = append(blocked, row)
		}
		if available != "" {
			return available, nil
		}
		reason := placementBlockReason(candidates, blocked)
		if reason != lastReason {
			_ = e.store.AppendEvent(runID, placementWaitingEvent, actID, map[string]any{
				"executors": blockedExecutors(candidates, blocked),
				"reason":    reason,
				"deadline":  deadline.UTC().Format(time.RFC3339Nano),
			})
			lastReason = reason
		}
		now := time.Now()
		if !now.Before(deadline) {
			return "", fmt.Errorf("%w: no eligible executor before the queue deadline: %s", state.ErrExecutorUnavailable, reason)
		}
		delay := poll
		if remaining := deadline.Sub(now); remaining < delay {
			delay = remaining
		}
		if err := e.wait(delay); err != nil {
			return "", err
		}
	}
}

// placementQueueDeadline returns the durable deadline bounding the placement
// wait for a logical attempt. The first waiting episode persists it; a
// recovered run reuses the original deadline so a restart cannot extend it.
func (e *Engine) placementQueueDeadline(runID, actID string, retryNumber int, node *Node) (time.Time, error) {
	subject := identity.Attempt(actID, retryNumber)
	events, err := e.store.GetEvents(runID, 0, 0)
	if err != nil {
		return time.Time{}, err
	}
	for _, ev := range events {
		if ev.Type != placementWaitEvent || ev.SubjectID != subject {
			continue
		}
		if raw, ok := ev.Payload["deadline"].(string); ok {
			if t, perr := time.Parse(time.RFC3339Nano, raw); perr == nil {
				return t, nil
			}
		}
	}
	timeout := workers.DefaultQueueTimeoutSeconds
	if node != nil && node.QueueTimeoutSeconds != nil && *node.QueueTimeoutSeconds > 0 {
		timeout = *node.QueueTimeoutSeconds
	}
	deadline := time.Now().Add(time.Duration(timeout * float64(time.Second)))
	if err := e.store.AppendEvent(runID, placementWaitEvent, subject, map[string]any{
		"deadline":            deadline.UTC().Format(time.RFC3339Nano),
		"queueTimeoutSeconds": timeout,
	}); err != nil {
		return time.Time{}, err
	}
	return deadline, nil
}

// placementBlockReason renders the visible reason for the current block set.
func placementBlockReason(candidates []string, blocked []*state.ExecutorUnavailability) string {
	parts := make([]string, 0, len(blocked))
	for i, row := range blocked {
		if row == nil {
			continue
		}
		msg := row.Message
		if msg == "" {
			msg = "executor unavailable"
		}
		line := fmt.Sprintf("%s: %s (%s)", candidates[i], row.Reason, msg)
		if row.RetryAt != nil {
			line += fmt.Sprintf("; eligible after %s", row.RetryAt.UTC().Format(time.RFC3339))
		}
		if row.Reason == contract.AvailabilityAuthenticationFailed {
			line += "; operator recheck required"
		}
		parts = append(parts, line)
	}
	if len(parts) == 0 {
		return "no eligible executor"
	}
	return strings.Join(parts, "; ")
}

// blockedExecutors lists the candidate names that produced the block rows.
func blockedExecutors(candidates []string, blocked []*state.ExecutorUnavailability) []string {
	out := make([]string, 0, len(blocked))
	for i, row := range blocked {
		if row == nil || i >= len(candidates) {
			continue
		}
		out = append(out, candidates[i])
	}
	return out
}

// placementPacing waits one poll interval, bounded by the durable queue
// deadline for the logical attempt, for cases where eligibility cannot be
// derived from durable unavailability rows (deferred any-agent selection).
func (e *Engine) placementPacing(runID, actID string, retryNumber int, node *Node) error {
	deadline, err := e.placementQueueDeadline(runID, actID, retryNumber, node)
	if err != nil {
		return err
	}
	delay := e.plan.Placement.pollInterval()
	if remaining := time.Until(deadline); remaining < delay {
		delay = remaining
	}
	if delay <= 0 {
		return fmt.Errorf("%w: no eligible executor before the queue deadline", state.ErrExecutorUnavailable)
	}
	return e.wait(delay)
}
