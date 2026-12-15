package sqlite

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

func TestListProtectedEffectsOrder(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	wholeSecond := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	effects := []struct {
		key, runID string
		offset     time.Duration
	}{
		{key: "whole-second", runID: "run"},
		{key: "hundred-milliseconds", runID: "run", offset: 100 * time.Millisecond},
		{key: "one-nanosecond", runID: "run", offset: time.Nanosecond},
		{key: "tie-b", runID: "run", offset: time.Second},
		{key: "tie-a", runID: "run", offset: time.Second},
		{key: "other-run", runID: "other", offset: 50 * time.Millisecond},
	}
	stores := map[string]state.ProtectedInvocationStore{"sqlite": db, "memory": state.New()}
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			for _, effect := range effects {
				if err := store.SaveProtectedEffect(state.ProtectedEffectRecord{
					EffectKey:   effect.key,
					RunID:       effect.runID,
					ProfileName: "operation",
					CreatedAt:   wholeSecond.Add(effect.offset),
				}); err != nil {
					t.Fatal(err)
				}
			}

			for _, query := range []struct {
				name, runID string
				want        []string
			}{
				{name: "all", want: []string{"whole-second", "one-nanosecond", "other-run", "hundred-milliseconds", "tie-a", "tie-b"}},
				{name: "run", runID: "run", want: []string{"whole-second", "one-nanosecond", "hundred-milliseconds", "tie-a", "tie-b"}},
			} {
				t.Run(query.name, func(t *testing.T) {
					records, err := store.ListProtectedEffects(query.runID)
					if err != nil {
						t.Fatal(err)
					}
					got := make([]string, len(records))
					for i, record := range records {
						got[i] = record.EffectKey
					}
					if !slices.Equal(got, query.want) {
						t.Errorf("effect keys = %v, want %v", got, query.want)
					}
				})
			}
		})
	}
}

func TestPendingApprovalCannotOverwriteProtectedReservation(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stores := map[string]state.ProtectedInvocationStore{"sqlite": db, "memory": state.New()}
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			reservation := state.ProtectedEffectRecord{
				EffectKey: "effect", RunID: "run", AttemptID: "attempt", ProfileName: "operation",
				PayloadDigest: "original", ApprovalRequestID: "approval",
			}
			quota := state.ProtectedQuotaSpec{MaxPerRun: 1}
			if _, err := store.ReserveProtectedEffect(reservation, quota, ""); err != nil {
				t.Fatal(err)
			}
			changed := reservation
			changed.AttemptID = ""
			changed.PayloadDigest = "changed"
			changed.ApprovalRequestID = "later"
			changed.State = state.ProtectedEffectPendingApproval

			for _, phase := range []string{state.ProtectedEffectReserved, state.ProtectedEffectUncertain} {
				if err := store.SaveProtectedEffect(changed); err != nil {
					t.Fatal(err)
				}
				if err := store.FinalizeProtectedEffect(changed.EffectKey, "", state.ProtectedEffectFailed, nil, "rejected", time.Now()); err != nil {
					t.Fatal(err)
				}
				saved, err := store.GetProtectedEffect(reservation.EffectKey)
				if err != nil || saved == nil || saved.State != phase ||
					saved.AttemptID != reservation.AttemptID || saved.PayloadDigest != reservation.PayloadDigest ||
					saved.ApprovalRequestID != reservation.ApprovalRequestID {
					t.Fatalf("approval rewrote %s effect: %+v (%v)", phase, saved, err)
				}
				changed.AttemptID = "later-attempt"
				if _, err := store.ReserveProtectedEffect(changed, quota, ""); !errors.Is(err, state.ErrProtectedEffectUncertain) {
					t.Fatalf("changed binding reused %s reservation: %v", phase, err)
				}
				other := changed
				other.EffectKey = "other"
				if _, err := store.ReserveProtectedEffect(other, quota, ""); !errors.Is(err, state.ErrProtectedQuotaExceeded) {
					t.Fatalf("%s reservation stopped consuming quota: %v", phase, err)
				}
				if err := store.FinalizeProtectedEffect(reservation.EffectKey, reservation.AttemptID, state.ProtectedEffectUncertain, nil, "", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
