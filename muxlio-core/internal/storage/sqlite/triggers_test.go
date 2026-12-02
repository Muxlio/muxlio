package sqlite

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/trigger"
)

func TestWebhookDeduplicationPersistsAndExpires(t *testing.T) {
	path := filepath.Join(t.TempDir(), "webhooks.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tr := trigger.Trigger{ID: "one", WorkflowDigest: "pin", Secret: "0123456789abcdef", Enabled: true}
	if err := tr.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTrigger(tr); err != nil {
		t.Fatal(err)
	}
	tr.ID = "two"
	if err := s.CreateTrigger(tr); err != nil {
		t.Fatal(err)
	}
	req := trigger.WebhookDeliveryRequest{TriggerID: "one", IdempotencyKey: "delivery", WorkflowDigest: "pin", WorkflowName: "test", PlanJSON: []byte(`{"digest":"pin"}`), Input: json.RawMessage(`false`), DeduplicationSeconds: 10}
	first, err := s.DeliverWebhook(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stored, err := s.GetTrigger("one")
	if err != nil || stored.Secret != tr.Secret {
		t.Fatalf("lost authentication config: %+v %v", stored, err)
	}
	duplicate, err := s.DeliverWebhook(req)
	if err != nil || !duplicate.Duplicate || duplicate.RunID != first.RunID {
		t.Fatalf("duplicate=%+v %v", duplicate, err)
	}
	req.TriggerID = "two"
	other, err := s.DeliverWebhook(req)
	if err != nil || other.Duplicate || other.RunID == first.RunID {
		t.Fatalf("trigger namespace collided: %+v %v", other, err)
	}
	// Expire the delivered entry without sleeping. Duplicate retries must not
	// extend the window, which starts at the original accepted delivery.
	if _, err := s.db.Exec(`UPDATE trigger_deliveries SET dedup_until=? WHERE trigger_id='one' AND state='delivered'`, leaseTimestamp(time.Now().Add(-time.Second))); err != nil {
		t.Fatal(err)
	}
	req.TriggerID = "one"
	next, err := s.DeliverWebhook(req)
	if err != nil || next.Duplicate || next.RunID == first.RunID {
		t.Fatalf("expired key not reusable: %+v %v", next, err)
	}
	// A failed audit insert must roll back the run in the same transaction.
	req.TriggerID = "missing"
	if _, err := s.DeliverWebhook(req); err == nil {
		t.Fatal("expected foreign-key failure")
	}
	runs, err := s.ListRuns()
	if err != nil || len(runs) != 3 {
		t.Fatalf("partial run committed: %d %v", len(runs), err)
	}
}

func TestWebhookNumericInputReadableAfterReopen(t *testing.T) {
	for _, input := range []string{`9007199254740993`, `1e400`, `{"values":[9007199254740993,1e400,7,0]}`} {
		t.Run(input, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "webhooks.db")
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			tr := trigger.Trigger{ID: "numbers", WorkflowDigest: "pin", Secret: "0123456789abcdef", Enabled: true}
			if err := tr.Normalize(); err != nil {
				t.Fatal(err)
			}
			if err := s.CreateTrigger(tr); err != nil {
				t.Fatal(err)
			}
			req := trigger.WebhookDeliveryRequest{TriggerID: tr.ID, IdempotencyKey: "delivery", WorkflowDigest: "pin", WorkflowName: "numbers", PlanJSON: []byte(`{"digest":"pin"}`), Input: json.RawMessage(input), DeduplicationSeconds: 60}
			first, err := s.DeliverWebhook(req)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = Open(path)
			if err != nil {
				t.Fatal(err)
			}
			retry, err := s.DeliverWebhook(req)
			if err != nil || !retry.Duplicate || retry.RunID != first.RunID {
				t.Fatalf("retry=%+v: %v", retry, err)
			}
			runs, err := s.ListRuns()
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) != 1 {
				t.Fatalf("runs=%d", len(runs))
			}
			got, err := json.Marshal(runs[0].Input)
			if err != nil || string(got) != input {
				t.Fatalf("input=%s want %s: %v", got, input, err)
			}
		})
	}
}

func TestWebhookBodyReplayAndKeyConflict(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "webhooks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tr := trigger.Trigger{ID: "one", WorkflowDigest: "pin", Secret: "0123456789abcdef", Enabled: true}
	if err := tr.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTrigger(tr); err != nil {
		t.Fatal(err)
	}
	req := trigger.WebhookDeliveryRequest{TriggerID: "one", IdempotencyKey: "event", WorkflowDigest: "pin", PlanJSON: []byte(`{"digest":"pin"}`), Input: json.RawMessage(`{"n":1}`), BodyDigest: "body-a", DeduplicationSeconds: 60}
	first, err := s.DeliverWebhook(req)
	if err != nil {
		t.Fatal(err)
	}
	req.IdempotencyKey = "fresh-unsigned-key"
	replay, err := s.DeliverWebhook(req)
	if err != nil || !replay.Duplicate || replay.RunID != first.RunID {
		t.Fatalf("replay=%+v %v", replay, err)
	}
	req.IdempotencyKey = "event"
	req.BodyDigest = "body-b"
	if _, err := s.DeliverWebhook(req); !errors.Is(err, trigger.ErrIdempotencyConflict) {
		t.Fatalf("err=%v", err)
	}
	// A previously accepted body must not bypass a conflicting key.
	req.IdempotencyKey = "other-event"
	second, err := s.DeliverWebhook(req)
	if err != nil || second.Duplicate {
		t.Fatalf("second=%+v %v", second, err)
	}
	for _, key := range []string{"event", "fresh-unsigned-key"} {
		req.IdempotencyKey = key
		if _, err := s.DeliverWebhook(req); !errors.Is(err, trigger.ErrIdempotencyConflict) {
			t.Fatalf("key %q bypassed conflict with existing body: %v", key, err)
		}
	}
	// Duplicate aliases retain the original acceptance window, even if a
	// duplicate was recorded later. Reuse after expiry creates a new run.
	if _, err := s.db.Exec(`UPDATE trigger_deliveries SET dedup_until=? WHERE trigger_id='one' AND state='delivered'`, leaseTimestamp(time.Now().Add(-time.Second))); err != nil {
		t.Fatal(err)
	}
	req.IdempotencyKey = "fresh-unsigned-key"
	next, err := s.DeliverWebhook(req)
	if err != nil || next.Duplicate || next.RunID == first.RunID || next.RunID == second.RunID {
		t.Fatalf("expired alias=%+v %v", next, err)
	}
}

func TestWebhookRevisionCannotShortenAcceptedDeliveryWindow(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "webhooks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tr := trigger.Trigger{
		ID: "one", WorkflowDigest: "pin", Secret: "0123456789abcdef", Enabled: true,
		DedupMode: trigger.DedupModeEventID, EventIDPointer: "/id", DeduplicationSeconds: 3600,
	}
	if err := tr.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTrigger(tr); err != nil {
		t.Fatal(err)
	}
	tr, err = s.GetTrigger(tr.ID)
	if err != nil {
		t.Fatal(err)
	}
	req := trigger.RoutedWebhookRequest{
		TriggerID: tr.ID, TriggerRevision: tr.Revision, WorkflowDigest: tr.WorkflowDigest,
		PlanJSON: json.RawMessage(`{"digest":"pin"}`), StartInput: json.RawMessage(`{}`),
		DedupMode: tr.DedupMode, DeduplicationSeconds: tr.DeduplicationSeconds, EventID: "event", BodyDigest: "body",
	}
	accepted, err := s.RouteWebhook(req)
	if err != nil || accepted.RunID == "" {
		t.Fatalf("initial delivery: %+v %v", accepted, err)
	}
	acceptedAt := time.Now().Add(-2 * time.Minute)
	if _, err := s.db.Exec(`UPDATE trigger_deliveries SET timestamp=?, dedup_until=? WHERE run_id=?`,
		rfc3339(acceptedAt), leaseTimestamp(acceptedAt.Add(time.Hour)), accepted.RunID); err != nil {
		t.Fatal(err)
	}
	tr.DeduplicationSeconds = 1
	updated, err := s.UpdateTrigger(tr, tr.Revision, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.TriggerRevision, req.DeduplicationSeconds = updated.Revision, updated.DeduplicationSeconds
	req.ProbeReplay = true
	replay, err := s.RouteWebhook(req)
	if err != nil || !replay.Duplicate || replay.RunID != accepted.RunID || replay.Revision != accepted.Revision {
		t.Fatalf("replay did not preserve the accepted delivery: %+v %v", replay, err)
	}
	req.ProbeReplay = false
	replay, err = s.RouteWebhook(req)
	if err != nil || !replay.Duplicate || replay.RunID != accepted.RunID {
		t.Fatalf("route reaccepted the original event: %+v %v", replay, err)
	}
}

func TestAutomationRoutingRegressions(t *testing.T) {
	t.Run("retaining environment counts toward backpressure", func(t *testing.T) {
		s, err := Open(filepath.Join(t.TempDir(), "review.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		_, _, err = s.ReserveEnvironment(state.ManagedEnvironment{ID: "env", RunID: "run", Generation: 1, State: state.EnvStateRetaining}, 0)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := checkAutomationBackpressureTx(tx, "trigger:a", "a", &state.AutomationBackpressure{MaxActiveEnvironments: 1}, time.Now()); !errors.Is(err, state.ErrAutomationBackpressure) {
			t.Fatalf("expected environment quota denial, got %v", err)
		}
	})
	t.Run("expired correlation advances generation", func(t *testing.T) {
		s, err := Open(filepath.Join(t.TempDir(), "review.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		tr := trigger.Trigger{ID: "example", WorkflowDigest: "pin", Secret: "0123456789abcdef", Enabled: true}
		if err = tr.Normalize(); err != nil {
			t.Fatal(err)
		}
		if err = s.CreateTrigger(tr); err != nil {
			t.Fatal(err)
		}
		req := trigger.RoutedWebhookRequest{TriggerID: tr.ID, WorkflowDigest: tr.WorkflowDigest, RouteMode: trigger.RouteModeStartOrSignal,
			FirstEventPolicy: "input-only", SignalName: "sample", CorrelationNamespace: "trigger:example", CorrelationKey: "key",
			DedupMode: trigger.DedupModeEventID, EventID: "first", BodyDigest: "first", DeduplicationSeconds: 1,
			PlanJSON: []byte(`{"digest":"pin"}`), StartInput: json.RawMessage(`{}`)}
		first, err := s.RouteWebhook(req)
		if err != nil || first.RunID == "" {
			t.Fatalf("could not create fixture: %v", err)
		}
		if err = s.SetRunState(first.RunID, "succeeded"); err != nil {
			t.Fatal(err)
		}
		old := rfc3339(time.Now().Add(-time.Hour))
		if _, err = s.db.Exec(`UPDATE run_correlations SET state='terminal',updated_at=?,expires_at=?`, old, old); err != nil {
			t.Fatal(err)
		}
		req.EventID, req.BodyDigest = "second", "second"
		if next, err := s.RouteWebhook(req); err != nil || next.CorrelationGeneration != 2 || next.RunID == first.RunID {
			t.Fatalf("expected fresh generation with retained history, got %+v, %v", next, err)
		}
	})
	t.Run("exact body replay wins over changed event identity", func(t *testing.T) {
		s, err := Open(filepath.Join(t.TempDir(), "review.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		tr := trigger.Trigger{ID: "example", WorkflowDigest: "pin", Secret: "0123456789abcdef", Enabled: true}
		if err = tr.Normalize(); err != nil {
			t.Fatal(err)
		}
		if err = s.CreateTrigger(tr); err != nil {
			t.Fatal(err)
		}
		req := trigger.RoutedWebhookRequest{TriggerID: tr.ID, WorkflowDigest: tr.WorkflowDigest, DedupMode: trigger.DedupModeEventID, EventID: "a", BodyDigest: "original-body",
			PlanJSON: []byte(`{"digest":"pin"}`), StartInput: json.RawMessage(`{}`)}
		first, err := s.RouteWebhook(req)
		if err != nil {
			t.Fatal(err)
		}
		req.EventID, req.BodyDigest = "b", "other-body"
		if _, err = s.RouteWebhook(req); err != nil {
			t.Fatal(err)
		}
		req.BodyDigest, req.ProbeReplay = "original-body", true
		if replay, err := s.RouteWebhook(req); err != nil || !replay.Duplicate || replay.RunID != first.RunID {
			t.Fatalf("expected original accepted result, got %+v, %v", replay, err)
		}
		req.BodyDigest = "other-body"
		if replay, err := s.RouteWebhook(req); err != nil || !replay.Duplicate || replay.RunID == first.RunID {
			t.Fatalf("replay overwrote another signed identity: %+v, %v", replay, err)
		}
	})
}

func TestSharedCorrelationRequiresTargetWorkspaceAndEnvironmentAuthority(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "webhooks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for _, id := range []string{"origin", "source"} {
		tr := trigger.Trigger{ID: id, WorkflowDigest: "pin", Secret: "0123456789abcdef", Enabled: true}
		if err := tr.Normalize(); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateTrigger(tr); err != nil {
			t.Fatal(err)
		}
	}

	origin := trigger.RoutedWebhookRequest{
		TriggerID: "origin", RouteMode: trigger.RouteModeStart, WorkflowDigest: "pin",
		PlanJSON: []byte(`{"digest":"pin"}`), CorrelationNamespace: "shared", CorrelationKey: "batch",
		WorkspaceID: "private", EnvironmentProfile: "restricted",
	}
	started, err := s.RouteWebhook(origin)
	if err != nil {
		t.Fatal(err)
	}

	signal := trigger.RoutedWebhookRequest{
		TriggerID: "source", RouteMode: trigger.RouteModeSignal, SignalName: "update",
		CorrelationNamespace: origin.CorrelationNamespace, CorrelationKey: origin.CorrelationKey,
		Authority: &state.ExecutionAuthority{AllowedPlanDigests: []string{"pin"}, AllowedEnvProfiles: []string{"restricted"}},
	}
	if _, err := s.RouteWebhook(signal); !errors.Is(err, state.ErrAuthorityDenied) {
		t.Fatalf("expected workspace denial, got %v", err)
	}
	signal.Authority.AllowedWorkspaces, signal.Authority.AllowedEnvProfiles = []string{"private"}, nil
	if _, err := s.RouteWebhook(signal); !errors.Is(err, state.ErrAuthorityDenied) {
		t.Fatalf("expected environment profile denial, got %v", err)
	}
	signal.Authority.AllowedEnvProfiles = []string{"restricted"}
	routed, err := s.RouteWebhook(signal)
	if err != nil || !routed.RoutedSignal || routed.RunID != started.RunID {
		t.Fatalf("expected authorized signal, got %+v, %v", routed, err)
	}
	signals, err := s.ConsumeSignals(started.RunID, "update")
	if err != nil || len(signals) != 1 {
		t.Fatalf("expected only the authorized delivery, got %+v, %v", signals, err)
	}
}
