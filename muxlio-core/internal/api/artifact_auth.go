package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/state"
)

// NewRouterWithArtifactsAndQuota builds the coordinator API with an artifact
// driver and explicit per-assignment upload quota bounds.
func NewRouterWithArtifactsAndQuota(store state.Store, runner Runner, driver artifacts.Driver, quota state.AssignmentArtifactQuota, workerProtocol ...http.Handler) http.Handler {
	return newRouterWithQuota(store, runner, driver, nil, quota, workerProtocol...)
}

// ReconcileArtifactTransfers aborts orphaned/expired upload reservations and
// cleans their uncommitted staging objects from local disk and S3.
func ReconcileArtifactTransfers(ctx context.Context, store state.Store, driver artifacts.Driver) error {
	if driver == nil {
		return nil
	}
	now := time.Now().UTC()
	if as, ok := store.(state.AssignmentArtifactStore); ok {
		stageIDs, err := as.ReconcileIncompleteArtifactTransfers(now)
		if err != nil {
			return err
		}
		var cleanupErr error
		if staging, ok := driver.(artifacts.StagingDriver); ok {
			for _, id := range stageIDs {
				err := staging.DeleteStaged(ctx, id)
				if err == nil {
					err = as.ConfirmArtifactStagingCleaned(id, now)
				}
				cleanupErr = errors.Join(cleanupErr, err)
			}
		}
		if cleanupErr != nil {
			return cleanupErr
		}
	}
	return artifacts.CleanStaging(ctx, driver, nil, now.Add(-artifacts.ScopedTransferTTL))
}

func hasAssignmentArtifactScope(r *http.Request) bool {
	scope := parseAssignmentArtifactScope(r, "probe")
	return scope.Valid()
}

func parseAssignmentArtifactScope(r *http.Request, workerID string) state.AssignmentArtifactScope {
	q := r.URL.Query()
	first := func(headerKey, queryKey string) string {
		if v := strings.TrimSpace(r.Header.Get(headerKey)); v != "" {
			return v
		}
		return strings.TrimSpace(q.Get(queryKey))
	}
	gen, _ := strconv.ParseInt(first(artifacts.HeaderGeneration, "generation"), 10, 64)
	epoch, _ := strconv.ParseInt(first(artifacts.HeaderCoordinatorEpoch, "coordinatorEpoch"), 10, 64)
	return state.AssignmentArtifactScope{
		WorkerID:         workerID,
		AssignmentID:     first(artifacts.HeaderAssignmentID, "assignmentId"),
		RunID:            first(artifacts.HeaderRunID, "runId"),
		ActivationID:     first(artifacts.HeaderActivationID, "activationId"),
		AttemptID:        first(artifacts.HeaderAttemptID, "attemptId"),
		Generation:       gen,
		CoordinatorEpoch: epoch,
	}
}

func randomHexToken(bytesLen int) (string, error) {
	buf := make([]byte, bytesLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func hashTokenHex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func writeAssignmentArtifactError(w http.ResponseWriter, err error, fallbackCode string) {
	switch {
	case errors.Is(err, state.ErrArtifactUnauthorized), errors.Is(err, state.ErrArtifactGrantExpired):
		writeError(w, http.StatusForbidden, CodeUnauthorized, err.Error())
	case errors.Is(err, state.ErrArtifactStaleAssignment):
		writeError(w, http.StatusConflict, CodeStaleAssignment, err.Error())
	case errors.Is(err, state.ErrArtifactQuotaExceeded):
		writeError(w, http.StatusTooManyRequests, CodeArtifactQuotaExceeded, err.Error())
	case errors.Is(err, state.ErrArtifactSizeConflict), errors.Is(err, artifacts.ErrIntegrity), errors.Is(err, artifacts.ErrInvalidDigest):
		writeError(w, http.StatusUnprocessableEntity, CodeDigestMismatch, err.Error())
	case errors.Is(err, artifacts.ErrNotFound):
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
	default:
		writeError(w, http.StatusBadRequest, fallbackCode, err.Error())
	}
}

func registerArtifactRoutes(mux *http.ServeMux, store state.Store, artifactDriver artifacts.Driver, quota state.AssignmentArtifactQuota) {
	quota = quota.Normalized()
	_ = ReconcileArtifactTransfers(context.Background(), store, artifactDriver)
	planner := artifacts.PlannerFromDriver(artifactDriver)
	artifactStore, _ := store.(state.AssignmentArtifactStore)
	stagingDriver, _ := artifactDriver.(artifacts.StagingDriver)

	mux.HandleFunc("/v1/artifacts/", func(w http.ResponseWriter, r *http.Request) {
		remainder := strings.TrimPrefix(r.URL.Path, "/v1/artifacts/")
		if remainder == "" || strings.Count(remainder, "/") > 1 {
			writeError(w, http.StatusBadRequest, CodeInvalidArtifactDigest, "invalid artifact digest")
			return
		}
		parts := strings.SplitN(remainder, "/", 2)
		digest := parts[0]
		sub := ""
		if len(parts) > 1 {
			sub = parts[1]
		}
		caller := CallerFromRequest(r)
		scoped := caller.AssignmentArtifactScoped || (caller.WorkerID != "" && !caller.IsAdmin && !caller.TrustedWorker && !staticCallerArtifactAllowed(caller, digest, r, sub))

		if sub == "transfer" {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
				return
			}
			method := r.URL.Query().Get("method")
			if method == "" {
				method = http.MethodGet
			}
			var size int64
			hasSize := false
			if raw := r.URL.Query().Get("size"); raw != "" {
				var err error
				size, err = strconv.ParseInt(raw, 10, 64)
				if err != nil || size < 0 {
					writeError(w, http.StatusBadRequest, CodeBadRequest, "size must be a non-negative integer")
					return
				}
				hasSize = true
			}
			if scoped {
				if artifactStore == nil || stagingDriver == nil {
					writeError(w, http.StatusForbidden, CodeUnauthorized, "assignment-scoped artifact authorization is unavailable")
					return
				}
				scope := parseAssignmentArtifactScope(r, caller.WorkerID)
				if !scope.Valid() {
					writeError(w, http.StatusForbidden, CodeUnauthorized, "assignment fencing headers are required")
					return
				}
				now := time.Now().UTC()
				switch method {
				case http.MethodGet:
					expiresAt, err := artifactStore.AuthorizeAssignmentArtifactRead(scope, digest, now)
					if err != nil {
						writeAssignmentArtifactError(w, err, CodeArtifactDownloadFailed)
						return
					}
					ttl := time.Until(expiresAt)
					if ttl <= 0 {
						ttl = time.Second
					}
					plan, err := planner.Plan(r.Context(), digest, method, size, &artifacts.ScopedPlanOptions{TTL: ttl})
					if err != nil {
						writeAssignmentArtifactError(w, err, CodeArtifactDownloadFailed)
						return
					}
					writeJSON(w, http.StatusOK, plan)
					return
				case http.MethodPut:
					if !hasSize {
						writeError(w, http.StatusBadRequest, CodeBadRequest, "size is required for assignment-scoped upload declarations")
						return
					}
					if size > artifacts.MaxTransferBytes {
						writeError(w, http.StatusRequestEntityTooLarge, CodeArtifactQuotaExceeded, "artifact size exceeds transfer limit")
						return
					}
					rawStageID, err := randomHexToken(16)
					if err != nil {
						writeError(w, http.StatusInternalServerError, CodeArtifactUploadFailed, "could not allocate staging handle")
						return
					}
					uploadGrant, err := randomHexToken(24)
					if err != nil {
						writeError(w, http.StatusInternalServerError, CodeArtifactUploadFailed, "could not allocate upload grant")
						return
					}
					reservation, err := artifactStore.ReserveAssignmentArtifactUpload(
						scope,
						digest,
						r.URL.Query().Get("mime"),
						"stg-"+rawStageID,
						hashTokenHex(uploadGrant),
						size,
						quota,
						now,
					)
					if err != nil {
						writeAssignmentArtifactError(w, err, CodeArtifactUploadFailed)
						return
					}
					ttl := time.Until(reservation.ExpiresAt)
					if ttl <= 0 {
						ttl = time.Second
					}
					plan, err := planner.Plan(r.Context(), digest, method, size, &artifacts.ScopedPlanOptions{
						StageID:     reservation.StageID,
						UploadGrant: uploadGrant,
						TTL:         ttl,
					})
					if err != nil {
						writeAssignmentArtifactError(w, err, CodeArtifactUploadFailed)
						return
					}
					writeJSON(w, http.StatusOK, plan)
					return
				default:
					writeError(w, http.StatusBadRequest, CodeBadRequest, "unsupported transfer method")
					return
				}
			}

			plan, err := planner.Plan(r.Context(), digest, method, size, nil)
			if err != nil {
				writeError(w, http.StatusBadRequest, CodeArtifactDownloadFailed, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, plan)
			return
		}

		if sub == "finalize" {
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
				return
			}
			if artifactStore == nil || stagingDriver == nil || caller.WorkerID == "" {
				writeError(w, http.StatusForbidden, CodeUnauthorized, "assignment-scoped artifact finalization requires a worker identity")
				return
			}
			scope := parseAssignmentArtifactScope(r, caller.WorkerID)
			grantToken := strings.TrimSpace(r.Header.Get(artifacts.HeaderUploadGrant))
			if !scope.Valid() || grantToken == "" {
				writeError(w, http.StatusForbidden, CodeUnauthorized, "assignment fencing headers and upload grant are required")
				return
			}
			rec, err := artifactStore.FinalizeAssignmentArtifactUpload(
				scope,
				digest,
				hashTokenHex(grantToken),
				func(stageID string, declaredSize int64, mime string) error {
					_, err := stagingDriver.PromoteStaged(r.Context(), stageID, digest, mime, declaredSize)
					return err
				},
				time.Now().UTC(),
			)
			if err != nil {
				writeAssignmentArtifactError(w, err, CodeArtifactUploadFailed)
				return
			}
			_ = stagingDriver.DeleteStaged(r.Context(), rec.StageID)
			writeJSON(w, http.StatusOK, artifacts.Ref{Digest: rec.Digest, Size: rec.DeclaredSize, Mime: rec.Mime})
			return
		}

		if sub != "" {
			writeError(w, http.StatusNotFound, CodeNotFound, "unknown artifact endpoint")
			return
		}

		switch r.Method {
		case http.MethodPut:
			expected := r.Header.Get("X-Artifact-SHA256")
			if expected != "" && expected != digest {
				writeError(w, http.StatusUnprocessableEntity, CodeDigestMismatch, "header digest does not match URL digest")
				return
			}
			if scoped {
				if artifactStore == nil || stagingDriver == nil {
					writeError(w, http.StatusForbidden, CodeUnauthorized, "assignment-scoped artifact upload is unavailable")
					return
				}
				scope := parseAssignmentArtifactScope(r, caller.WorkerID)
				grantToken := strings.TrimSpace(r.Header.Get(artifacts.HeaderUploadGrant))
				if !scope.Valid() || grantToken == "" {
					writeError(w, http.StatusForbidden, CodeUnauthorized, "assignment fencing headers and upload grant are required")
					return
				}
				tokenHash := hashTokenHex(grantToken)
				rec, err := artifactStore.MarkAssignmentArtifactStaged(scope, digest, tokenHash, -1, time.Now().UTC())
				if err != nil {
					writeAssignmentArtifactError(w, err, CodeArtifactUploadFailed)
					return
				}
				r.Body = http.MaxBytesReader(w, r.Body, rec.DeclaredSize)
				ref, err := stagingDriver.PutStagedStream(r.Context(), rec.StageID, r.Body, r.Header.Get("Content-Type"), digest, rec.DeclaredSize)
				if err != nil {
					_ = stagingDriver.DeleteStaged(r.Context(), rec.StageID)
					status := http.StatusBadRequest
					if errors.Is(err, artifacts.ErrIntegrity) || errors.Is(err, artifacts.ErrInvalidDigest) {
						status = http.StatusUnprocessableEntity
					}
					writeError(w, status, CodeArtifactUploadFailed, err.Error())
					return
				}
				if _, err := artifactStore.MarkAssignmentArtifactStaged(scope, digest, tokenHash, ref.Size, time.Now().UTC()); err != nil {
					_ = stagingDriver.DeleteStaged(r.Context(), rec.StageID)
					writeAssignmentArtifactError(w, err, CodeArtifactUploadFailed)
					return
				}
				writeJSON(w, http.StatusCreated, ref)
				return
			}

			r.Body = http.MaxBytesReader(w, r.Body, artifacts.MaxTransferBytes)
			ref, err := artifactDriver.PutStream(r.Context(), r.Body, r.Header.Get("Content-Type"), digest)
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, artifacts.ErrIntegrity) || errors.Is(err, artifacts.ErrInvalidDigest) {
					status = http.StatusUnprocessableEntity
				}
				writeError(w, status, CodeArtifactUploadFailed, err.Error())
				return
			}
			writeJSON(w, http.StatusCreated, ref)
		case http.MethodGet:
			if scoped {
				if artifactStore == nil {
					writeError(w, http.StatusForbidden, CodeUnauthorized, "assignment-scoped artifact authorization is unavailable")
					return
				}
				scope := parseAssignmentArtifactScope(r, caller.WorkerID)
				if _, err := artifactStore.AuthorizeAssignmentArtifactRead(scope, digest, time.Now().UTC()); err != nil {
					writeAssignmentArtifactError(w, err, CodeArtifactDownloadFailed)
					return
				}
			}
			stream, ref, err := artifactDriver.GetStream(r.Context(), digest)
			if err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, artifacts.ErrNotFound) {
					status = http.StatusNotFound
				} else if errors.Is(err, artifacts.ErrExpired) {
					writeError(w, http.StatusGone, CodeArtifactExpired, err.Error())
					return
				} else if errors.Is(err, artifacts.ErrInvalidDigest) {
					status = http.StatusBadRequest
				}
				writeError(w, status, CodeArtifactDownloadFailed, err.Error())
				return
			}
			defer stream.Close()
			if ref.Size > artifacts.MaxTransferBytes {
				writeError(w, http.StatusRequestEntityTooLarge, CodeArtifactDownloadFailed, "artifact exceeds transfer limit")
				return
			}
			head, err := readArtifactHead(stream)
			if err != nil {
				writeError(w, http.StatusInternalServerError, CodeArtifactDownloadFailed, "artifact unavailable")
				return
			}
			body := io.MultiReader(bytes.NewReader(head), stream)
			setArtifactHeaders(w, ref, head)
			var offset int64
			if value := r.Header.Get("Range"); value != "" {
				var err error
				if strings.HasPrefix(value, "bytes=") && strings.HasSuffix(value, "-") {
					offset, err = strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(value, "bytes="), "-"), 10, 64)
				} else {
					err = fmt.Errorf("unsupported range")
				}
				if err != nil || offset < 0 || offset >= ref.Size {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", ref.Size))
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				if _, err := io.CopyN(io.Discard, body, offset); err != nil {
					writeError(w, http.StatusInternalServerError, CodeArtifactDownloadFailed, "artifact range unavailable")
					return
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, ref.Size-1, ref.Size))
			}
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.FormatInt(ref.Size-offset, 10))
			if r.Header.Get("Range") != "" {
				w.WriteHeader(http.StatusPartialContent)
			}
			_, _ = io.CopyN(w, body, ref.Size-offset)
		case http.MethodHead:
			if scoped {
				if artifactStore == nil {
					writeError(w, http.StatusForbidden, CodeUnauthorized, "assignment-scoped artifact authorization is unavailable")
					return
				}
				scope := parseAssignmentArtifactScope(r, caller.WorkerID)
				if _, err := artifactStore.AuthorizeAssignmentArtifactRead(scope, digest, time.Now().UTC()); err != nil {
					writeAssignmentArtifactError(w, err, CodeArtifactDownloadFailed)
					return
				}
			}
			stream, ref, err := artifactDriver.GetStream(r.Context(), digest)
			if err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, artifacts.ErrNotFound) {
					status = http.StatusNotFound
				} else if errors.Is(err, artifacts.ErrExpired) {
					writeError(w, http.StatusGone, CodeArtifactExpired, err.Error())
					return
				} else if errors.Is(err, artifacts.ErrInvalidDigest) {
					status = http.StatusBadRequest
				}
				writeError(w, status, CodeArtifactDownloadFailed, err.Error())
				return
			}
			head, err := readArtifactHead(stream)
			_ = stream.Close()
			if err != nil {
				writeError(w, http.StatusInternalServerError, CodeArtifactDownloadFailed, "artifact unavailable")
				return
			}
			w.Header().Set("Content-Length", strconv.FormatInt(ref.Size, 10))
			setArtifactHeaders(w, ref, head)
			w.WriteHeader(http.StatusOK)
		default:
			w.Header().Set("Allow", "GET, HEAD, PUT")
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET, HEAD, or PUT")
		}
	})
}

func staticCallerArtifactAllowed(caller Caller, digest string, r *http.Request, sub string) bool {
	if sub != "" && sub != "transfer" {
		return false
	}
	found := false
	for _, d := range caller.StaticArtifactDigests {
		if d == digest {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	method := r.Method
	if sub == "transfer" {
		if method != http.MethodGet {
			return false
		}
		method = r.URL.Query().Get("method")
		if method == "" {
			method = http.MethodGet
		}
	}
	return ((method == http.MethodGet || method == http.MethodHead) && caller.HasPermission("artifacts:read")) ||
		(method == http.MethodPut && caller.HasPermission("artifacts:write"))
}

func collectOutputDigests(outputs map[string]any) []string {
	if len(outputs) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var walk func(any)
	walk = func(v any) {
		switch typed := v.(type) {
		case map[string]any:
			if d, ok := typed["digest"].(string); ok && strings.HasPrefix(d, "sha256:") && len(d) == 71 {
				seen[d] = true
			}
			for _, child := range typed {
				walk(child)
			}
		case []any:
			for _, elem := range typed {
				walk(elem)
			}
		}
	}
	walk(outputs)
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for d := range seen {
		out = append(out, d)
	}
	return out
}
