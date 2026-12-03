package state

import (
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
)

func TestConflictingSessionTurnReceiptHandles_Memory(t *testing.T) {
	store := New()
	if err := store.CreateRun(&Run{ID: "r"}); err != nil {
		t.Fatal(err)
	}
	h1 := contract.SessionHandle{ID: "h1", Executor: "e"}
	h2 := contract.SessionHandle{ID: "h2", Executor: "e"}
	if err := store.RecordSessionTurnReceipt(SessionTurnReceipt{AttemptID: "a", RunID: "r", Handle: &h1, ProviderCompleted: true}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSessionTurnReceipt(SessionTurnReceipt{AttemptID: "a", RunID: "r", Handle: &h2, ProviderCompleted: true}); err == nil {
		t.Fatal("expected conflicting session turn handles error")
	}
	got, _ := store.GetSessionTurnReceipt("a")
	if got == nil || got.Handle == nil || got.Handle.ID != "h1" {
		t.Fatalf("original handle must remain, got %+v", got)
	}
}

// TestFirstOutputAtPreserved_Memory mirrors the SQLite COALESCE behaviour: the
// first non-nil FirstOutputAt written for an attempt must survive a later update
// that supplies nil.
func TestFirstOutputAtPreserved_Memory(t *testing.T) {
	store := New()
	if err := store.CreateRun(&Run{ID: "r"}); err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := store.RecordSessionTurnReceipt(SessionTurnReceipt{
		AttemptID:    "a",
		RunID:        "r",
		FirstOutputAt: &ts,
	}); err != nil {
		t.Fatal(err)
	}
	// Update without FirstOutputAt — existing value must be preserved.
	if err := store.RecordSessionTurnReceipt(SessionTurnReceipt{
		AttemptID:         "a",
		RunID:             "r",
		ProviderCompleted: true,
	}); err != nil {
		t.Fatal(err)
	}
	got, _ := store.GetSessionTurnReceipt("a")
	if got == nil || got.FirstOutputAt == nil || !got.FirstOutputAt.Equal(ts) {
		t.Fatalf("FirstOutputAt must be preserved; got %+v", got)
	}
}