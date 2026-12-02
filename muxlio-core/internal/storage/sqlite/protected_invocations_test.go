package sqlite

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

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
