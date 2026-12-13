package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/subscription"
)

type subscriptionWriteRequest struct {
	subscription.Subscription
	Secret           string `json:"secret,omitempty"`
	Enabled          *bool  `json:"enabled,omitempty"`
	MaxRetries       *int   `json:"maxRetries,omitempty"`
	ExpectedRevision int64  `json:"expectedRevision,omitempty"`
	CancelPending    bool   `json:"cancelPending,omitempty"`
}

func writeSubscriptionMutationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, state.ErrAutomationRevisionConflict):
		writeError(w, http.StatusConflict, CodeAutomationRevisionConflict, err.Error())
	case errors.Is(err, state.ErrAutomationArchived):
		writeError(w, http.StatusConflict, CodeAutomationArchived, err.Error())
	case strings.Contains(err.Error(), "not found"):
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
	default:
		writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
	}
}

func registerSubscriptions(mux *http.ServeMux, store state.Store) {
	management := func(w http.ResponseWriter, r *http.Request) {
		s, ok := store.(subscription.Store)
		if !ok {
			writeError(w, 503, CodeStoreError, "durable subscription storage unavailable")
			return
		}
		adminStore, hasAdmin := store.(subscription.AdminStore)

		if r.URL.Path == "/v1/subscriptions" {
			switch r.Method {
			case http.MethodGet:
				items, err := s.ListSubscriptions()
				if err != nil {
					writeError(w, 500, CodeStoreError, "could not list subscriptions")
					return
				}
				if items == nil {
					items = []subscription.Subscription{}
				}
				page, total, hasMore := paginateQuery(items, r)
				writeJSON(w, 200, map[string]any{"subscriptions": page, "total": total, "hasMore": hasMore})
			case http.MethodPost:
				var req subscriptionWriteRequest
				dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&req); err != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid subscription JSON")
					return
				}
				var extra any
				if dec.Decode(&extra) != io.EOF {
					writeError(w, 400, CodeInvalidJSON, "expected exactly one JSON value")
					return
				}
				sub := req.Subscription
				sub.ManagedBy = ""
				sub.Archived = false
				sub.ArchivedAt = nil
				sub.Secret = req.Secret
				sub.Enabled = req.Enabled == nil || *req.Enabled
				sub.MaxRetries = subscription.DefaultMaxRetries
				if req.MaxRetries != nil {
					sub.MaxRetries = *req.MaxRetries
				}
				if err := sub.Normalize(); err != nil {
					writeError(w, 400, CodeBadRequest, err.Error())
					return
				}
				if err := s.CreateSubscription(sub); err != nil {
					writeError(w, 400, CodeBadRequest, "subscription already exists or cannot be stored")
					return
				}
				sub.Revision = 1
				writeJSON(w, 201, sub)
			default:
				w.Header().Set("Allow", "GET, POST")
				writeError(w, 405, CodeMethodNotAllowed, "use GET or POST")
			}
			return
		}

		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/subscriptions/"), "/")
		if len(parts) == 1 && parts[0] == "deadletters" {
			if r.Method != http.MethodGet {
				writeError(w, 405, CodeMethodNotAllowed, "use GET")
				return
			}
			items, err := s.ListDeadLetters(1000)
			if err != nil {
				writeError(w, 500, CodeStoreError, "could not list dead letters")
				return
			}
			writeJSON(w, 200, map[string]any{"deliveries": items})
			return
		}
		if len(parts) == 3 && parts[0] == "deliveries" && parts[2] == "requeue" {
			if r.Method != http.MethodPost {
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			if err := s.RequeueDeadLetter(parts[1], time.Now().UTC()); err != nil {
				writeError(w, 400, CodeBadRequest, "dead letter unavailable")
				return
			}
			writeJSON(w, 200, map[string]any{"requeued": true})
			return
		}

		if len(parts) == 0 || parts[0] == "" || len(parts) > 2 {
			writeError(w, 404, CodeNotFound, "unknown subscription endpoint")
			return
		}
		id := parts[0]

		if len(parts) == 1 {
			switch r.Method {
			case http.MethodGet:
				sub, err := s.GetSubscription(id)
				if err != nil {
					writeError(w, 404, CodeNotFound, "subscription not found")
					return
				}
				writeJSON(w, 200, sub)
			case http.MethodDelete:
				sub, err := s.GetSubscription(id)
				if err != nil {
					writeError(w, 404, CodeNotFound, "subscription not found")
					return
				}
				if err := s.DeleteSubscription(sub.ID); err != nil {
					writeError(w, 500, CodeStoreError, "could not disable subscription")
					return
				}
				w.WriteHeader(http.StatusNoContent)
			case http.MethodPut, http.MethodPatch:
				if !hasAdmin {
					writeError(w, 503, CodeStoreError, "subscription administration unavailable")
					return
				}
				cur, err := s.GetSubscription(id)
				if err != nil {
					writeError(w, 404, CodeNotFound, "subscription not found")
					return
				}
				if cur.Archived {
					writeError(w, http.StatusConflict, CodeAutomationArchived, "archived subscription cannot be modified")
					return
				}
				rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
				if err != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid subscription JSON")
					return
				}
				base := subscriptionWriteRequest{Subscription: cur}
				if r.Method == http.MethodPut {
					base = subscriptionWriteRequest{
						Subscription: subscription.Subscription{
							ID:         cur.ID,
							Enabled:    cur.Enabled,
							MaxRetries: subscription.DefaultMaxRetries,
						},
					}
				}
				dec := json.NewDecoder(bytes.NewReader(rawBody))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&base); err != nil || dec.Decode(new(any)) != io.EOF {
					writeError(w, 400, CodeInvalidJSON, "invalid subscription update JSON")
					return
				}
				if base.ID != "" && base.ID != id {
					writeError(w, 400, CodeBadRequest, "subscription id cannot be changed")
					return
				}
				sub := base.Subscription
				sub.ID = id
				sub.ManagedBy = cur.ManagedBy
				sub.Archived = cur.Archived
				sub.ArchivedAt = cur.ArchivedAt
				if base.Secret != "" {
					sub.Secret = base.Secret
				} else {
					sub.Secret = cur.Secret
				}
				if base.Enabled != nil {
					sub.Enabled = *base.Enabled
				} else if r.Method == http.MethodPatch {
					sub.Enabled = cur.Enabled
				}
				if base.MaxRetries != nil {
					sub.MaxRetries = *base.MaxRetries
				} else if r.Method == http.MethodPatch {
					sub.MaxRetries = cur.MaxRetries
				}
				updated, err := adminStore.UpdateSubscription(sub, base.ExpectedRevision, base.CancelPending)
				if err != nil {
					writeSubscriptionMutationError(w, err)
					return
				}
				writeJSON(w, 200, updated)
			default:
				w.Header().Set("Allow", "GET, PUT, PATCH, DELETE")
				writeError(w, 405, CodeMethodNotAllowed, "use GET, PUT, PATCH, or DELETE")
			}
			return
		}

		action := parts[1]
		switch action {
		case "deliveries":
			if r.Method != http.MethodGet {
				writeError(w, 405, CodeMethodNotAllowed, "use GET")
				return
			}
			sub, err := s.GetSubscription(id)
			if err != nil {
				writeError(w, 404, CodeNotFound, "subscription not found")
				return
			}
			items, err := s.ListSubscriptionDeliveries(sub.ID, 1000)
			if err != nil {
				writeError(w, 500, CodeStoreError, "could not list deliveries")
				return
			}
			writeJSON(w, 200, map[string]any{"deliveries": items})

		case "enable", "disable":
			if r.Method != http.MethodPost {
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			if !hasAdmin {
				writeError(w, 503, CodeStoreError, "subscription administration unavailable")
				return
			}
			var req struct {
				ExpectedRevision int64 `json:"expectedRevision,omitempty"`
				CancelPending    bool  `json:"cancelPending,omitempty"`
			}
			if r.ContentLength > 0 {
				if decodeOperationalRequest(w, r, &req) != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid request JSON")
					return
				}
			}
			updated, err := adminStore.SetSubscriptionEnabledCAS(id, action == "enable", req.ExpectedRevision, req.CancelPending)
			if err != nil {
				writeSubscriptionMutationError(w, err)
				return
			}
			writeJSON(w, 200, updated)

		case "archive":
			if r.Method != http.MethodPost {
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			if !hasAdmin {
				writeError(w, 503, CodeStoreError, "subscription administration unavailable")
				return
			}
			var req struct {
				ExpectedRevision int64 `json:"expectedRevision,omitempty"`
				CancelPending    bool  `json:"cancelPending,omitempty"`
			}
			if r.ContentLength > 0 {
				if decodeOperationalRequest(w, r, &req) != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid request JSON")
					return
				}
			}
			updated, err := adminStore.ArchiveSubscription(id, req.ExpectedRevision, req.CancelPending)
			if err != nil {
				writeSubscriptionMutationError(w, err)
				return
			}
			writeJSON(w, 200, updated)

		case "rotate-secret":
			if r.Method != http.MethodPost {
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			if !hasAdmin {
				writeError(w, 503, CodeStoreError, "subscription administration unavailable")
				return
			}
			var req struct {
				Secret           string `json:"secret"`
				ExpectedRevision int64  `json:"expectedRevision,omitempty"`
				CancelPending    bool   `json:"cancelPending,omitempty"`
			}
			if decodeOperationalRequest(w, r, &req) != nil {
				writeError(w, 400, CodeInvalidJSON, "invalid rotate-secret request JSON")
				return
			}
			updated, err := adminStore.RotateSubscriptionSecret(id, req.Secret, req.ExpectedRevision, req.CancelPending)
			if err != nil {
				writeSubscriptionMutationError(w, err)
				return
			}
			writeJSON(w, 200, updated)

		case "test":
			if r.Method != http.MethodPost {
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			sub, err := s.GetSubscription(id)
			if err != nil {
				writeError(w, 404, CodeNotFound, "subscription not found")
				return
			}
			var req struct {
				EventType string         `json:"eventType,omitempty"`
				Payload   map[string]any `json:"payload,omitempty"`
			}
			if r.ContentLength > 0 {
				if decodeOperationalRequest(w, r, &req) != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid test request JSON")
					return
				}
			}
			evType := req.EventType
			if evType == "" {
				evType = "run.succeeded"
			}
			samplePayload := req.Payload
			if samplePayload == nil {
				samplePayload = map[string]any{"status": "ok"}
			}
			matches := sub.Matches(evType)
			redacted := subscription.RedactPayload(samplePayload, sub.RedactFields)
			_, _, bErr := subscription.BuildEnvelope(sub, subscription.Delivery{
				ID:             "dryrun",
				SubscriptionID: sub.ID,
				RunID:          "run_dryrun",
				EventSeq:       1,
				EventID:        "run_dryrun:1",
				EventType:      evType,
				Timestamp:      time.Now().UTC(),
				Payload:        redacted,
			})
			if bErr != nil {
				writeJSON(w, 200, map[string]any{"valid": false, "revision": sub.Revision, "error": bErr.Error()})
				return
			}
			writeJSON(w, 200, map[string]any{
				"valid":           true,
				"revision":        sub.Revision,
				"enabled":         sub.Enabled,
				"archived":        sub.Archived,
				"target":          sub.Target,
				"matchesEvent":    matches,
				"redactedPreview": redacted,
			})

		default:
			writeError(w, 404, CodeNotFound, "unknown subscription endpoint")
		}
	}
	mux.HandleFunc("/v1/subscriptions", management)
	mux.HandleFunc("/v1/subscriptions/", management)
}
