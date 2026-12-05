package sqlite

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/state"
)

func TestEnrollmentIDCollisionPreservesExistingEnrollments(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC()
	issue := func(id, worker string, replace bool) error {
		_, err := store.IssueWorkerEnrollment(id, worker, worker+"-hash", "operator", state.WorkerAuthority{}, now.Add(time.Hour), now, replace)
		return err
	}
	if err := issue("first-id", "first-worker", false); err != nil {
		t.Fatal(err)
	}
	if err := issue("second-id", "second-worker", false); err != nil {
		t.Fatal(err)
	}
	if err := issue("first-id", "second-worker", true); !errors.Is(err, identity.ErrConflict) {
		t.Fatalf("replacement with a duplicate ID returned %v", err)
	}
	enrollments, err := store.ListWorkerEnrollments()
	if err != nil || len(enrollments) != 2 {
		t.Fatalf("list enrollments: %v %v", enrollments, err)
	}
	want := map[string]string{"first-worker": "first-id", "second-worker": "second-id"}
	for _, enrollment := range enrollments {
		if enrollment.EnrollmentID != want[enrollment.WorkerID] {
			t.Fatalf("collision changed enrollment for %q to %q", enrollment.WorkerID, enrollment.EnrollmentID)
		}
	}
	if err := issue("replacement-id", "second-worker", true); err != nil {
		t.Fatalf("retry with a fresh ID: %v", err)
	}
}
