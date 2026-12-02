package api

import (
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/state"
)

func coordinatorFromRunner(runner Runner) *Coordinator {
	if runner == nil {
		return nil
	}
	if c, ok := any(runner).(*Coordinator); ok {
		return c
	}
	if p, ok := runner.(interface{ Coordinator() *Coordinator }); ok {
		return p.Coordinator()
	}
	return nil
}

func registerEnvironmentRoutes(mux *http.ServeMux, store state.Store, runner Runner) {
	mux.HandleFunc("/v1/environment-profiles", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
			return
		}
		coord := coordinatorFromRunner(runner)
		var out []map[string]any
		if coord != nil {
			names := make([]string, 0, len(coord.EnvironmentProfiles))
			for name := range coord.EnvironmentProfiles {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				prof := coord.EnvironmentProfiles[name].Normalized()
				active := 0
				if es, ok := store.(state.EnvironmentStore); ok {
					active, _ = es.CountActiveEnvironments(name)
				}
				out = append(out, map[string]any{
					"name":            name,
					"revision":        prof.Revision(),
					"runtime":         prof.Runtime,
					"capabilities":    prof.AllowedCapabilities,
					"maxConcurrent":   prof.Limits.MaxConcurrent,
					"activeCount":     active,
					"retentionPolicy": prof.Limits.RetentionPolicy,
				})
			}
		}
		if out == nil {
			out = []map[string]any{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"profiles": out})
	})

	mux.HandleFunc("/v1/environment-profiles/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/environment-profiles/"), "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] != "prepare" {
			writeError(w, http.StatusNotFound, CodeNotFound, "unknown environment profile endpoint")
			return
		}
		coord := coordinatorFromRunner(runner)
		if coord == nil {
			writeError(w, http.StatusNotFound, CodeNotFound, "environment profile not found")
			return
		}
		prof, ok := coord.EnvironmentProfiles[parts[0]]
		if !ok {
			writeError(w, http.StatusNotFound, CodeNotFound, "environment profile not found")
			return
		}
		prep, err := environments.BuildPreparationPlan(parts[0], prof)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, prep)
	})

	mux.HandleFunc("/v1/environments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
			return
		}
		es, ok := store.(state.EnvironmentStore)
		if !ok || es == nil {
			writeError(w, http.StatusServiceUnavailable, CodeStoreError, "environment store unavailable")
			return
		}
		profile := r.URL.Query().Get("profile")
		activeOnly := r.URL.Query().Get("active") == "true"
		items, err := es.ListEnvironments(profile, activeOnly)
		if err != nil {
			writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
			return
		}
		if items == nil {
			items = []state.ManagedEnvironment{}
		}
		var pendingCleanup, retaining int
		for i := range items {
			items[i].OwnershipMarker = ""
			item := items[i]
			if item.State == state.EnvStateCleanupPending {
				pendingCleanup++
			}
			if item.State == state.EnvStateRetaining {
				retaining++
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"environments":        items,
			"cleanupPendingCount": pendingCleanup,
			"retainingCount":      retaining,
		})
	})

	mux.HandleFunc("/v1/environments/", func(w http.ResponseWriter, r *http.Request) {
		es, ok := store.(state.EnvironmentStore)
		if !ok || es == nil {
			writeError(w, http.StatusServiceUnavailable, CodeStoreError, "environment store unavailable")
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/environments/"), "/")
		if len(parts) == 1 && parts[0] != "" {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
				return
			}
			env, err := es.GetEnvironment(parts[0])
			if err != nil {
				writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
				return
			}
			if env == nil {
				writeError(w, http.StatusNotFound, CodeNotFound, "environment not found")
				return
			}
			env.OwnershipMarker = ""
			writeJSON(w, http.StatusOK, env)
			return
		}
		if len(parts) == 2 && parts[0] != "" && parts[1] == "release" {
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
				return
			}
			caller := CallerFromRequest(r)
			if caller.ScopedGrant && !caller.HasPermission("environments:admin") {
				writeError(w, http.StatusForbidden, CodeUnauthorized, "releasing an environment requires administrator or environments:admin permission")
				return
			}
			var req struct {
				Force          bool `json:"force"`
				AcceptDataLoss bool `json:"acceptDataLoss"`
			}
			if r.ContentLength != 0 {
				dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&req); err != nil && err != io.EOF {
					writeError(w, http.StatusBadRequest, CodeInvalidJSON, err.Error())
					return
				}
			}
			if req.Force && !req.AcceptDataLoss {
				writeError(w, http.StatusBadRequest, CodeBadRequest, "force release requires acceptDataLoss=true")
				return
			}
			env, err := es.GetEnvironment(parts[0])
			if err != nil {
				writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
				return
			}
			if env == nil {
				writeError(w, http.StatusNotFound, CodeNotFound, "environment not found")
				return
			}
			coord := coordinatorFromRunner(runner)
			if coord == nil || coord.EnvironmentManager == nil {
				writeError(w, http.StatusServiceUnavailable, CodeRunnerUnavailable, "environment manager unavailable")
				return
			}
			cleanupErr := coord.EnvironmentManager.CleanupEnvironment(r.Context(), env.ID, req.Force)
			updated, _ := es.GetEnvironment(env.ID)
			if updated != nil {
				updated.OwnershipMarker = ""
			}
			if cleanupErr != nil || updated == nil || updated.State != state.EnvStateDestroyed {
				remediation := "environment cleanup is pending"
				if cleanupErr != nil {
					remediation = cleanupErr.Error()
				}
				writeJSON(w, http.StatusAccepted, map[string]any{
					"environment": updated,
					"pending":     true,
					"remediation": remediation,
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"environment": updated,
				"released":    true,
			})
			return
		}
		writeError(w, http.StatusNotFound, CodeNotFound, "unknown environment endpoint")
	})
}
