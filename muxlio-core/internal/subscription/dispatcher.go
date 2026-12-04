package subscription

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// Hook receives the same signed, redacted bytes as a webhook. Hooks must honor
// context cancellation and are registered by the embedding process, never by
// executing commands supplied through the management API.
type Hook func(context.Context, []byte, string) error

// SubsystemHealthReporter is implemented by the coordinator's health tracker.
// The dispatcher only needs RecordSuccess and RecordFailure.
type SubsystemHealthReporter interface {
	RecordSuccess(name string, pending *int)
	RecordFailure(name string, err error, pending *int)
}

// Dispatcher is owned by one coordinator process. Only one Run or Tick may
// execute at a time. Hooks must be configured before starting the dispatcher.
type Dispatcher struct {
	Store    Store
	Events   EventReader
	Hooks    map[string]Hook
	hookBusy chan struct{}
	// deferred holds deliveries skipped while the local hook slot was busy.
	// Contention is not an attempt, so it is tracked here rather than stored.
	deferred map[string]time.Time
}

const (
	dueBatch         = 32
	maxDueScan       = 1000
	hookBusyDeferral = 5 * time.Second
)

// errHookSlotBusy distinguishes internal hook-slot contention from a hook
// return value so reserved errors cannot bypass MaxRetries.
var errHookSlotBusy = errors.New("muxlio: local hook slot busy")

// Run delivers independently of workflow execution. Persistence failures are
// retried on the next poll; cursors advance only after durable enqueue.
func (d *Dispatcher) Run(ctx context.Context) {
	d.RunWithHealth(ctx, nil)
}

// RunWithHealth is like Run but reports tick outcomes to the given health
// reporter. When reporter is nil, RunWithHealth behaves identically to Run.
func (d *Dispatcher) RunWithHealth(ctx context.Context, health SubsystemHealthReporter) {
	const subsystem = "subscription_dispatch"
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if progress, ok := health.(interface{ StartCycle(string, time.Duration) }); ok {
			// A batch can include up to 32 individual five-second delivery timeouts.
			progress.StartCycle(subsystem, 3*time.Minute)
		}
		var delivery deliveryCycle
		err := d.tick(ctx, time.Now().UTC(), &delivery)
		if ctx.Err() != nil {
			return
		}
		if health != nil {
			if err != nil {
				health.RecordFailure(subsystem, err, nil)
			} else {
				health.RecordSuccess(subsystem, nil)
			}
			if delivery.err != nil {
				health.RecordFailure("subscription_delivery", delivery.err, nil)
			} else if delivery.attempted {
				health.RecordSuccess("subscription_delivery", nil)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type deliveryCycle struct {
	attempted bool
	err       error
}

func (d *Dispatcher) Tick(ctx context.Context, now time.Time) error {
	return d.tick(ctx, now, &deliveryCycle{})
}

func (d *Dispatcher) tick(ctx context.Context, now time.Time, delivery *deliveryCycle) error {
	started := time.Now()
	subs, err := d.Store.ListSubscriptions()
	if err != nil {
		return err
	}
	if len(subs) == 0 {
		return nil
	}
	runs, err := d.Events.ListRuns()
	if err != nil {
		return err
	}
	for _, sub := range subs {
		if !sub.Enabled || sub.Archived {
			continue
		}
		for _, run := range runs {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := sub.ID + ":" + run.ID
			after, err := d.Store.GetCursor(key)
			if err != nil {
				return err
			}
			events, err := d.Events.GetEvents(run.ID, after, 100)
			if err != nil {
				return err
			}
			for _, event := range events {
				payload := event.Payload
				notify := true
				if sub.PayloadMode == "notification" {
					payload, notify = notificationPayload(run.ID, event.Type)
				}
				if notify && sub.Matches(event.Type) {
					// Redact before persistence as well as before transport. Never store an
					// outbound copy of unredacted workflow inputs or worker output.
					rev := sub.Revision
					if rev <= 0 {
						rev = 1
					}
					record := Delivery{
						ID:                   DeliveryID(sub.ID, run.ID, event.Seq),
						SubscriptionID:       sub.ID,
						SubscriptionRevision: rev,
						PinnedTarget:         sub.Target,
						RunID:                run.ID,
						EventSeq:             event.Seq,
						EventID:              EventID(run.ID, event.Seq),
						EventType:            event.Type,
						SubjectID:            event.SubjectID,
						Timestamp:            event.Timestamp,
						Payload:              RedactPayload(payload, sub.RedactFields),
						State:                StatePending,
						MaxRetries:           sub.MaxRetries,
						CreatedAt:            now,
					}
					if err := d.Store.EnqueueDelivery(record); err != nil {
						return err
					}
				}
				if err := d.Store.SetCursor(key, event.Seq); err != nil {
					return err
				}
			}
		}
	}
	for id, until := range d.deferred {
		if !now.Before(until) {
			delete(d.deferred, id)
		}
	}
	// Widen the window past deferred deliveries so they cannot starve others.
	due, err := d.Store.ListDueDeliveries(now, min(dueBatch+len(d.deferred), maxDueScan))
	if err != nil {
		return err
	}
	attempted := 0
	for _, record := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, ok := d.deferred[record.ID]; ok {
			continue
		}
		if attempted == dueBatch {
			break
		}
		sub, err := d.Store.GetSubscription(record.SubscriptionID)
		if err != nil {
			return err
		}
		if !sub.Enabled || sub.Archived {
			continue
		}
		// F13: Already-queued deliveries retain their pinned destination and
		// revision configuration unless explicitly requeued/cancelled; never
		// silently retarget an in-flight payload to a newly configured URL!
		deliverSub := sub
		if record.SubscriptionRevision > 0 {
			if adminStore, ok := d.Store.(AdminStore); ok {
				if pinned, pErr := adminStore.GetSubscriptionRevision(record.SubscriptionID, record.SubscriptionRevision); pErr == nil {
					pinned.Enabled = sub.Enabled
					pinned.Archived = sub.Archived
					// If the target did not change and secret was rotated atomically,
					// use the active rotated secret; if target changed, keep pinned!
					if pinned.Target == sub.Target {
						pinned.Secret = sub.Secret
					}
					deliverSub = pinned
				}
			}
		}
		if record.PinnedTarget != "" && deliverSub.Target != record.PinnedTarget {
			deliverSub.Target = record.PinnedTarget
		}
		err = d.deliver(ctx, deliverSub, record)
		// Shutdown is not a receiver failure. Leave the delivery pending for
		// replay, including when acknowledgement raced cancellation.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A stuck hook from an earlier cancelled attempt holds the single local
		// slot; that is internal contention, not a receiver failure.
		if errors.Is(err, errHookSlotBusy) {
			if d.deferred == nil {
				d.deferred = map[string]time.Time{}
			}
			d.deferred[record.ID] = now.Add(hookBusyDeferral)
			continue
		}
		attempted++
		delivery.attempted = true
		if err != nil {
			// Targets and hook errors can contain credentials or payload data.
			reason := "webhook delivery failed; check the target and delivery attempts"
			if deliverSub.IsLocalHook() {
				reason = "local hook delivery failed; check the hook configuration"
			}
			delivery.err = errors.New(reason)
		}
		// Include fanout and earlier attempts in this batch, while preserving
		// the caller's clock (which can be synthetic in tests).
		finished := now.Add(time.Since(started))
		next := finished.Add(time.Second * time.Duration(1<<min(record.Attempts, 8)))
		if err := d.Store.RecordSubscriptionDelivery(record.ID, DeliveryResult{Succeeded: err == nil}, &next, finished); err != nil {
			return err
		}
	}
	return nil
}

func (d *Dispatcher) deliver(ctx context.Context, sub Subscription, record Delivery) (err error) {
	// A faulty extension cannot terminate the coordinator.
	defer func() {
		if recover() != nil {
			err = fmt.Errorf("local hook panicked")
		}
	}()
	body, sig, err := BuildEnvelope(sub, record)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if sub.IsLocalHook() {
		hook := d.Hooks[sub.LocalHookName()]
		if hook == nil {
			return fmt.Errorf("local hook unavailable")
		}
		// Keep at most one local hook invocation outstanding, even if a buggy
		// extension ignores cancellation. Its timeout must not stall delivery or
		// coordinator shutdown, and retries must not leak additional goroutines.
		if d.hookBusy == nil {
			d.hookBusy = make(chan struct{}, 1)
		}
		select {
		case d.hookBusy <- struct{}{}:
		default:
			return errHookSlotBusy
		}
		done := make(chan error, 1)
		go func() {
			var hookErr error
			defer func() {
				if recover() != nil {
					hookErr = fmt.Errorf("local hook panicked")
				}
				<-d.hookBusy
				done <- hookErr
			}()
			hookErr = hook(ctx, body, sig)
		}()
		select {
		case err := <-done:
			if errors.Is(err, ErrLocalHookBusy) {
				return fmt.Errorf("local hook must not return %v", ErrLocalHookBusy)
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(sub.SignatureHeader, sig)
	req.Header.Set("X-Muxlio-Event-ID", record.EventID)
	// Targets may resolve to this coordinator. Present as cross-site so the
	// local UI never attaches its operator credential to a delivery.
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	// A redirect must never forward the signed payload to another destination.
	client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("receiver rejected delivery")
	}
	return nil
}
