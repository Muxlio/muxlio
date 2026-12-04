package workers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/state"
)

type completionOutbox struct {
	workBase string
	path     string
	call     func(string, string, any, any) (int, error)
}

func (o completionOutbox) persist(c remoteCompletion, raw json.RawMessage) (string, error) {
	if o.workBase == "" {
		return "", nil
	}
	if len(raw) == 0 || len(raw) > state.MaxWorkerJSONBytes {
		return "", errors.New("completion cannot be encoded within the worker receipt size limit")
	}
	path := filepath.Join(o.workBase, "pending-completions", completionFilename(c, raw))
	if err := writeAtomicWorkerJSON(path, raw); err != nil {
		return "", fmt.Errorf("persist pending completion: %w", err)
	}
	return path, nil
}

// checkWriteAccess exercises the receipt directory without leaving an outbox record.
func (o completionOutbox) checkWriteAccess() error {
	dir := filepath.Join(o.workBase, "pending-completions")
	if err := makeWorkerDirectory(dir); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".write-check-")
	if err != nil {
		return err
	}
	_, writeErr := file.WriteString("{}")
	return errors.Join(writeErr, file.Sync(), file.Close(), removeWorkerReceipt(file.Name()))
}

func completionFilename(c remoteCompletion, raw []byte) string {
	identity, _ := json.Marshal([]any{c.AssignmentID, c.AttemptID, c.Generation, c.CoordinatorEpoch})
	return "receipt-" + state.CompletionDigest(identity) + "-" + state.CompletionDigest(raw) + ".json"
}

// A transport failure leaves the receipt eligible for replay on the next start.
func (o completionOutbox) deliver(path string, c remoteCompletion, raw json.RawMessage, sessionOnly bool) (retained, quarantine bool, err error) {
	var ack state.CompletionAcknowledgement
	var status int
	var deliveryErr error
	if len(raw) == 0 {
		return false, true, errors.New("encode worker completion receipt")
	}
	if len(raw) <= state.MaxWorkerJSONBytes {
		status, deliveryErr = o.call(http.MethodPost, o.path, raw, &ack)
	}
	digestMatches := ack.ReceiptDigest == state.CompletionDigest(raw)
	if deliveryErr == nil && status == http.StatusAccepted && ack.Accepted && digestMatches {
		switch ack.Disposition {
		case state.CompletionCommitted, state.CompletionDuplicate, state.CompletionDiagnostic:
			if !sessionOnly && c.TurnCompleted && c.Session != nil {
				// Remove the fallback first, so a crash cannot leave just the fallback.
				sessionPath := filepath.Join(o.workBase, "session-receipts", safePathPart(c.AttemptID)+".json")
				if err := removeWorkerReceipt(sessionPath); err != nil {
					return true, false, err
				}
			}
			return true, false, removeWorkerReceipt(path)
		}
	}
	reason := "unrecognized completion acknowledgement"
	transient := len(raw) <= state.MaxWorkerJSONBytes && (status == 0 || status >= 500 || status == http.StatusTooManyRequests)
	switch {
	case len(raw) > state.MaxWorkerJSONBytes:
		reason = "completion exceeds the receipt size limit"
	case transient:
		reason = "completion delivery exhausted its retry budget"
	case status == http.StatusConflict && ack.Disposition == state.CompletionRejected && digestMatches:
		reason = "coordinator rejected the completion identity"
	}
	// Response bodies may contain execution data.
	err = fmt.Errorf("%s (HTTP %d)", reason, status)
	if path == "" || transient {
		return path != "", !transient, err
	}
	return true, true, errors.Join(err, quarantinePendingRecord(path))
}

func removeWorkerReceipt(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return syncWorkerDirectory(filepath.Dir(path))
}

func quarantinePendingRecord(path string) error {
	dir := filepath.Join(filepath.Dir(path), "quarantine")
	if err := makeWorkerDirectory(dir); err != nil {
		return err
	}
	// A repeated rejection or malformed file must never replace prior evidence.
	slot, err := os.MkdirTemp(dir, "record-")
	if err != nil {
		return err
	}
	if err := syncWorkerDirectory(dir); err != nil {
		return err
	}
	if err := os.Rename(path, filepath.Join(slot, filepath.Base(path))); err != nil {
		return err
	}
	return errors.Join(syncWorkerDirectory(slot), syncWorkerDirectory(filepath.Dir(path)))
}

func readWorkerReceipt(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("completion receipt must be a private regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, state.MaxWorkerJSONBytes+1))
	if len(raw) > state.MaxWorkerJSONBytes {
		return nil, errors.New("completion receipt exceeds the size limit")
	}
	return raw, err
}

type outboxReplay struct {
	storageErr  error
	deliveryErr error
	pending     int
}

func (o completionOutbox) replay() error {
	return o.replayStatus(time.Time{}).storageErr
}

func (o completionOutbox) replayStatus(before time.Time) outboxReplay {
	fullReceipts := map[string]bool{}
	var result outboxReplay
	result.storageErr = o.replayDirectory("pending-completions", false, fullReceipts, &result, before)
	if result.storageErr == nil {
		result.storageErr = o.replayDirectory("session-receipts", true, fullReceipts, &result, before)
	}
	return result
}

func (o completionOutbox) replayDirectory(name string, sessionOnly bool, fullReceipts map[string]bool, result *outboxReplay, before time.Time) error {
	dir := filepath.Join(o.workBase, name)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var recoveryErr error
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if !before.IsZero() {
			info, err := entry.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			// Normal assignment polling can continue during replay. Its newly
			// created receipts belong to the supervisor's regular path.
			if !info.ModTime().Before(before) {
				continue
			}
		}
		raw, err := readWorkerReceipt(path)
		var c remoteCompletion
		if err == nil && sessionOnly {
			var receipt localSessionTurnReceipt
			err = contract.DecodeJSON(raw, &receipt)
			if err == nil && receipt.Completion == nil && receipt.ProviderCompleted && receipt.AttemptID != "" && receipt.Handle != nil {
				continue // checkpoint from a local execution
			}
			if err == nil && receipt.Completion != nil && receipt.Completion.AttemptID == receipt.AttemptID && receipt.Completion.EvidenceOnly {
				c = *receipt.Completion
				raw, err = json.Marshal(c)
			}
		} else if err == nil {
			err = contract.DecodeJSON(raw, &c)
			if err == nil && strings.HasPrefix(entry.Name(), "receipt-") && entry.Name() != completionFilename(c, raw) {
				err = errors.New("completion receipt digest mismatch")
			}
		}
		if err != nil || !c.validIdentity() {
			result.deliveryErr = errors.New("malformed completion receipt; inspect quarantine")
			recoveryErr = errors.Join(recoveryErr, quarantinePendingRecord(path))
			continue
		}
		if sessionOnly && fullReceipts[c.AttemptID] {
			continue
		}
		if !sessionOnly {
			fullReceipts[c.AttemptID] = true
			// Match the request encoder when replaying an older file with whitespace.
			raw, err = json.Marshal(json.RawMessage(raw))
			if err != nil {
				recoveryErr = errors.Join(recoveryErr, quarantinePendingRecord(path))
				continue
			}
		}
		if _, quarantined, err := o.deliver(path, c, raw, sessionOnly); err != nil {
			result.deliveryErr = err
			if !quarantined {
				result.pending++
			}
		}
	}
	return recoveryErr
}

func (c remoteCompletion) validIdentity() bool {
	return c.AssignmentID != "" && c.AttemptID != "" && c.RunID != "" && c.ActivationID != "" &&
		c.Generation > 0 && c.CoordinatorEpoch > 0 &&
		(c.State == "succeeded" || c.State == "failed" || c.State == "cancelled")
}
