package state

import (
	"crypto/sha256"
	"fmt"
)

const (
	CompletionCommitted  = "committed_result"
	CompletionDuplicate  = "exact_duplicate"
	CompletionDiagnostic = "diagnostic_evidence_persisted"
	CompletionRejected   = "stale_evidence_rejected"
	MaxWorkerJSONBytes   = 4 << 20
)

type CompletionAcknowledgement struct {
	Accepted      bool   `json:"accepted"`
	Disposition   string `json:"disposition,omitempty"`
	ReceiptDigest string `json:"receiptDigest,omitempty"`
}

func CompletionDigest(raw []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
