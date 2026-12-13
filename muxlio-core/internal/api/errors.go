package api

import "github.com/muxlio/muxlio-core/internal/diagnostic"

// Stable MUXLIO_* error codes for the HTTP API.
//
// Every response with a non-2xx status includes a JSON body:
//
//	{
//	  "code":    "MUXLIO_...",
//	  "message": "human-readable description",
//	  "fix":     "actionable repair instruction",       // omitted when not applicable
//	  "details": [ { "code": "...", "message": "...", "fix": "..." }, ... ] // omitted when empty
//	}
//
// Coding agents should match on `code`, not on `message` or HTTP status, since
// messages may be refined across minor releases while codes remain stable.

// API-level error codes (request/protocol layer).
const (
	// 400
	CodeBadRequest            = "MUXLIO_BAD_REQUEST"
	CodeInvalidJSON           = "MUXLIO_INVALID_JSON"
	CodeMissingRunID          = "MUXLIO_MISSING_RUN_ID"
	CodeUnsupportedProtocol   = "MUXLIO_UNSUPPORTED_PROTOCOL"
	CodeInvalidRegistration   = "MUXLIO_INVALID_REGISTRATION"
	CodeInvalidCompletion     = "MUXLIO_INVALID_COMPLETION"
	CodeInvalidArtifactDigest = "MUXLIO_INVALID_ARTIFACT_DIGEST"
	CodeBadEventCursor        = "MUXLIO_BAD_EVENT_CURSOR"

	// 401 / 403
	CodeUnauthorized           = "MUXLIO_UNAUTHORIZED"
	CodeWorkerRevoked          = "MUXLIO_WORKER_REVOKED"
	CodeAuthorityRevoked       = "MUXLIO_AUTHORITY_REVOKED"
	CodeSubmissionUnauthorized = "MUXLIO_SUBMISSION_UNAUTHORIZED"

	// 404
	CodeNotFound = "MUXLIO_NOT_FOUND"

	// 405
	CodeMethodNotAllowed = "MUXLIO_METHOD_NOT_ALLOWED"

	// 409
	CodeWorkerNotRegistered        = "MUXLIO_WORKER_NOT_REGISTERED"
	CodeEnrollmentConflict         = "MUXLIO_WORKER_ENROLLMENT_CONFLICT"
	CodeStaleAssignment            = "MUXLIO_STALE_ASSIGNMENT"
	CodeRunControlRejected         = "MUXLIO_RUN_CONTROL_REJECTED"
	CodeInputRequestClosed         = "MUXLIO_INPUT_REQUEST_CLOSED"
	CodeNamedWorkflowConflict      = "MUXLIO_WORKFLOW_CONFLICT"
	CodeWorkspaceConflict          = "MUXLIO_WORKSPACE_CONFLICT"
	CodeWorkflowVersionCurrent     = "MUXLIO_WORKFLOW_VERSION_CURRENT"
	CodeWorkflowVersionPinned      = "MUXLIO_WORKFLOW_VERSION_PINNED"
	CodeIdempotencyKeyConflict     = "MUXLIO_IDEMPOTENCY_KEY_CONFLICT"
	CodeAutomationRevisionConflict = "MUXLIO_AUTOMATION_REVISION_CONFLICT"
	CodeAutomationArchived         = "MUXLIO_AUTOMATION_ARCHIVED"
	CodeWebhookTargetMissing       = "MUXLIO_WEBHOOK_TARGET_MISSING"
	CodeWebhookTargetClosed        = "MUXLIO_WEBHOOK_TARGET_CLOSED"
	CodeDeploymentOwnership        = "MUXLIO_DEPLOYMENT_OWNERSHIP_CONFLICT"
	CodeSessionResetRejected       = "MUXLIO_SESSION_RESET_REJECTED"

	// 410 – intentionally removed by retention
	CodeWorkflowVersionRetired = "MUXLIO_WORKFLOW_VERSION_RETIRED"
	CodeArtifactExpired        = "MUXLIO_ARTIFACT_EXPIRED"

	// 422 – semantic / validation failures
	CodeValidationError   = "MUXLIO_VALIDATION_ERROR"
	CodeDigestMismatch    = "MUXLIO_DIGEST_MISMATCH"
	CodeArtifactIntegrity = "MUXLIO_ARTIFACT_INTEGRITY"

	// 429 / 413 – quota & limits
	CodeArtifactQuotaExceeded  = "MUXLIO_ARTIFACT_QUOTA_EXCEEDED"
	CodeAutomationBackpressure = "MUXLIO_AUTOMATION_BACKPRESSURE"
	CodeCorrelationCapacity    = "MUXLIO_CORRELATION_CAPACITY"

	// 500 / 503 – server-side
	CodeStoreError             = "MUXLIO_STORE_ERROR"
	CodeRunError               = "MUXLIO_RUN_ERROR"
	CodeRunnerUnavailable      = "MUXLIO_RUNNER_UNAVAILABLE"
	CodeRunControlUnavailable  = "MUXLIO_RUN_CONTROL_UNAVAILABLE"
	CodeArtifactUploadFailed   = "MUXLIO_ARTIFACT_UPLOAD_FAILED"
	CodeArtifactDownloadFailed = "MUXLIO_ARTIFACT_DOWNLOAD_FAILED"
	CodeStreamUnsupported      = "MUXLIO_STREAM_UNSUPPORTED"
	CodeCoordinatorError       = "MUXLIO_COORDINATOR_ERROR"
	CodeWorkerProtocolError    = "MUXLIO_WORKER_PROTOCOL_UNAVAILABLE"
)

// fix messages paired with their codes.
var codeFix = map[string]string{
	CodeNamedWorkflowConflict:                 "Inspect the named workflow and use its current revision for an update.",
	CodeWorkspaceConflict:                     "Inspect the workspace catalog and choose a distinct workspace ID and directory, or remove the conflicting workspace first. The reserved default workspace always exists and cannot be removed or redefined.",
	CodeWorkflowVersionCurrent:                "Switch every named workflow using this current digest before retiring it.",
	CodeWorkflowVersionRetired:                "Register a new workflow version and submit its digest.",
	CodeBadRequest:                            "Check the request body and URL parameters; resend a well-formed request.",
	CodeInvalidJSON:                           "Ensure the request body is a single, valid JSON object.",
	CodeMissingRunID:                          "Include a run ID in the URL path, e.g. /v1/runs/<runId>.",
	CodeUnsupportedProtocol:                   "Set protocolVersion to \"v1\" in the worker registration payload.",
	CodeInvalidRegistration:                   "Provide a non-empty workerId, a nonnegative capacity (0 drains), and trimmed unique capability names.",
	CodeInvalidCompletion:                     "Supply assignment identity fields, a positive coordinatorEpoch, positive generation, and a terminal state (succeeded|failed|cancelled).",
	CodeInvalidArtifactDigest:                 "Use a well-formed digest in the URL, e.g. sha256:<64 hex chars>.",
	CodeBadEventCursor:                        "Set the after query parameter to a non-negative integer sequence number.",
	CodeUnauthorized:                          "Provide a valid Bearer token in the Authorization header.",
	CodeWorkerRevoked:                         "Issue a new worker bootstrap credential to re-enroll this worker identity.",
	CodeAuthorityRevoked:                      "This submitting principal or grant has been revoked; request a replacement grant from an operator.",
	CodeSubmissionUnauthorized:                "Submit an operator-approved workflowId or planDigest within your granted workspace, capability, secret, and policy ceiling.",
	CodeNotFound:                              "Verify the ID exists; use GET /v1/runs to list known runs.",
	CodeMethodNotAllowed:                      "Consult the Allow response header for the supported HTTP methods on this endpoint.",
	CodeWorkerNotRegistered:                   "Call POST /v1/workers/register before polling for assignments or sending heartbeats.",
	CodeEnrollmentConflict:                    "Bootstrap token was already redeemed or workerId is already enrolled; issue a replacement enrollment if needed.",
	CodeStaleAssignment:                       "Fetch a fresh assignment via GET /v1/workers/<workerId>/assignments.",
	CodeRunControlRejected:                    "The run may already be terminal or in an incompatible state; check GET /v1/runs/<runId>.",
	CodeInputRequestClosed:                    "List input requests to inspect their state; retry accepted delivery with its original Idempotency-Key.",
	CodeIdempotencyKeyConflict:                "The Idempotency-Key was already used with a different plan, input, or workspace; use a new key for a different submission.",
	CodeAutomationRevisionConflict:            "Fetch the latest automation resource and resubmit with its current expectedRevision.",
	CodeAutomationArchived:                    "Archived automations are read-only for history inspection; create a new automation resource ID if needed.",
	CodeWebhookTargetMissing:                  "Verify the target run or correlated active run exists before routing signals or collection items.",
	CodeWebhookTargetClosed:                   "Target run is terminal or collection is closed; configure onClosedTarget=\"new-generation\" on start-or-route triggers if appropriate.",
	CodeDeploymentOwnership:                   "Inspect manual drift or conflicting ownership with muxlio diff before applying with --force and matching revision.",
	CodeSessionResetRejected:                  "Wait for the active turn to complete or expire before resetting this session binding.",
	CodeArtifactQuotaExceeded:                 "Reduce the number or total byte size of artifacts uploaded by this assignment, or raise the assignment upload quota.",
	CodeAutomationBackpressure:                "Wait for outstanding runs, active environments, or ingress rate window to drain before retrying.",
	CodeCorrelationCapacity:                   "Wait for active correlated runs in this namespace to finish or raise maxActiveKeys.",
	"MUXLIO_INPUT_RESPONSE_VALIDATION_FAILED": "Submit a JSON value matching the input request's schema.",
	CodeValidationError:                       "Correct the plan validation errors listed in details[] and resubmit.",
	CodeDigestMismatch:                        "Recompile the workflow to regenerate a consistent plan digest before submitting.",
	CodeArtifactExpired:                       "This artifact was removed by retention; rerun its producer to recreate it.",
	CodeArtifactIntegrity:                     "Recompute the artifact digest and reupload the correct bytes.",
	CodeStoreError:                            "Retry the request; if the problem persists inspect coordinator logs.",
	CodeRunError:                              "Inspect the run events via GET /v1/runs/<runId>/events for failure details.",
	CodeRunnerUnavailable:                     "The coordinator has no runner configured; ensure the server was started correctly.",
	CodeRunControlUnavailable:                 "Run pause/resume/cancel controls require a coordinator started with run control support.",
	CodeArtifactUploadFailed:                  "Verify the uploaded bytes match the declared digest and retry.",
	CodeArtifactDownloadFailed:                "The artifact may not have been uploaded yet; check the digest and retry.",
	CodeStreamUnsupported:                     "The reverse proxy or transport does not support streaming; use GET /v1/runs/<runId>/events for paginated events instead.",
	CodeCoordinatorError:                      "An unexpected coordinator error occurred; inspect coordinator logs.",
	CodeWorkerProtocolError:                   "Worker protocol is not configured on this coordinator.",
}

// APIError is the structured error envelope returned by every non-2xx
// API response.
type APIError struct {
	// Code is a stable MUXLIO_* identifier. Coding agents should branch
	// on this field to detect and repair failures.
	ID       string `json:"id"`
	Severity string `json:"severity"`
	Phase    string `json:"phase"`
	Code     string `json:"code"`
	// Message is a human-readable explanation of what went wrong.
	Message string `json:"message"`
	// Fix is an actionable suggestion for how to resolve the error.
	// Omitted when no specific guidance is available.
	Fix string `json:"fix,omitempty"`
	// Details carries sub-errors, e.g. individual plan validation failures.
	// Omitted when empty.
	Details []ErrorDetail `json:"details,omitempty"`
}

// ErrorDetail is a single structured sub-error within an APIError.
type ErrorDetail = diagnostic.Diagnostic
