package workers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-core/internal/state"
)

func outboxTestCompletion() remoteCompletion {
	return remoteCompletion{AssignmentID: "assignment", AttemptID: "attempt", RunID: "run", ActivationID: "step", Generation: 1, CoordinatorEpoch: 1, State: "succeeded", Outputs: map[string]any{"value": json.Number("9007199254740993")}}
}

func marshalTestCompletion(t *testing.T, c remoteCompletion) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestRemoteCompletionOutboxAcknowledgements(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		disposition string
		wrongDigest bool
		quarantined bool
		replayable  bool
	}{
		{name: "committed", status: 202, disposition: state.CompletionCommitted},
		{name: "duplicate", status: 202, disposition: state.CompletionDuplicate},
		{name: "diagnostic", status: 202, disposition: state.CompletionDiagnostic},
		{name: "legacy success", status: 202, quarantined: true},
		{name: "mismatched digest", status: 202, disposition: state.CompletionCommitted, wrongDigest: true, quarantined: true},
		{name: "generic conflict", status: 409, quarantined: true},
		{name: "explicit rejection", status: 409, disposition: state.CompletionRejected, quarantined: true},
		{name: "network unavailable", replayable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := completionOutbox{workBase: t.TempDir()}
			c := outboxTestCompletion()
			path, err := o.persist(c, marshalTestCompletion(t, c))
			if err != nil {
				t.Fatal(err)
			}
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("receipt permissions: %v %v", info, err)
			}
			calls := 0
			o.call = func(_ string, _ string, body, response any) (int, error) {
				calls++
				raw := body.(json.RawMessage)
				if string(raw) != string(original) {
					t.Fatalf("replayed receipt changed: %s", raw)
				}
				digest := state.CompletionDigest(raw)
				if tc.wrongDigest {
					digest = "wrong"
				}
				*response.(*state.CompletionAcknowledgement) = state.CompletionAcknowledgement{Accepted: tc.status == 202, Disposition: tc.disposition, ReceiptDigest: digest}
				if tc.status != http.StatusAccepted {
					return tc.status, errors.New("request failed")
				}
				return tc.status, nil
			}
			if err := o.replay(); err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Fatalf("deliveries = %d", calls)
			}
			quarantined, err := filepath.Glob(filepath.Join(filepath.Dir(path), "quarantine", "*", filepath.Base(path)))
			if err != nil {
				t.Fatal(err)
			}
			if tc.quarantined {
				if len(quarantined) != 1 {
					t.Fatalf("quarantined records = %v", quarantined)
				}
				retained, err := os.ReadFile(quarantined[0])
				if err != nil || string(retained) != string(original) {
					t.Fatalf("quarantined receipt changed: %s (%v)", retained, err)
				}
			} else if len(quarantined) != 0 {
				t.Fatalf("unexpected quarantine: %v", quarantined)
			}
			_, err = os.Stat(path)
			if tc.replayable && err != nil || !tc.replayable && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("pending receipt state: %v", err)
			}
		})
	}
}

func TestRemoteCompletionOutboxQuarantinesMalformedAndTamperedReceipts(t *testing.T) {
	o := completionOutbox{workBase: t.TempDir(), call: func(string, string, any, any) (int, error) {
		t.Fatal("delivered invalid receipt")
		return 0, nil
	}}
	path, err := o.persist(outboxTestCompletion(), marshalTestCompletion(t, outboxTestCompletion()))
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(original), "9007199254740993", "9007199254740992", 1)
	files := map[string]string{filepath.Base(path): tampered, "bad.json": "{invalid", "oversized.json": strings.Repeat("x", state.MaxWorkerJSONBytes+1)}
	for name, body := range files {
		for i := 0; i < 2; i++ {
			if err := os.WriteFile(filepath.Join(filepath.Dir(path), name), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if err := o.replay(); err != nil {
				t.Fatal(err)
			}
		}
		slots, err := filepath.Glob(filepath.Join(filepath.Dir(path), "quarantine", "*", name))
		if err != nil || len(slots) != 2 {
			t.Fatalf("quarantine for %s: %v (%v)", name, slots, err)
		}
	}
}

func TestRemoteCompletionOutboxReportsDirectorySyncFailure(t *testing.T) {
	o := completionOutbox{workBase: t.TempDir()}
	c := outboxTestCompletion()
	dir := filepath.Join(o.workBase, "pending-completions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// This allows the temp write and rename, but denies the directory open
	// required by the final sync.
	if err := os.Chmod(dir, 0300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	if f, err := os.Open(dir); err == nil {
		f.Close()
		t.Skip("filesystem or caller permits reading an execute-only directory")
	}
	path, err := o.persist(c, marshalTestCompletion(t, c))
	if err == nil || path != "" {
		t.Fatalf("claimed durable persistence: %q, %v", path, err)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, completionFilename(c, raw))); err != nil {
		t.Fatalf("failed before rename: %v", err)
	}
}

func TestRemoteWorkerDurableModeRequiresReceiptStorage(t *testing.T) {
	err := RunRemoteWorker(context.Background(), RemoteWorkerConfig{CoordinatorURL: "http://coordinator", WorkerID: "worker", RequireDurableReceipts: true}, NewFake())
	if err == nil || !strings.Contains(err.Error(), "receipt directory") {
		t.Fatalf("missing receipt directory error: %v", err)
	}
}
