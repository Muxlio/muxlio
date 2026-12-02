package api

import (
	"net/http"
	"sort"

	"github.com/muxlio/muxlio-core/internal/state"
)

func registerProtectedProfileRoutes(mux *http.ServeMux, _ state.Store, runner Runner) {
	mux.HandleFunc("/v1/protected-profiles", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
			return
		}
		coord := coordinatorFromRunner(runner)
		var out []map[string]any
		if coord != nil {
			names := make([]string, 0, len(coord.ProtectedProfiles))
			for name := range coord.ProtectedProfiles {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				prof := coord.ProtectedProfiles[name].Normalized()
				reqApproval := prof.Approval != nil && prof.Approval.Required
				out = append(out, map[string]any{
					"name":             name,
					"revision":         prof.Revision(),
					"executor":         prof.Executor,
					"effect":           prof.Effect,
					"quota":            prof.Quota,
					"approvalRequired": reqApproval,
					"inputSchema":      prof.InputSchema,
					"targetRules":      prof.TargetRules,
				})
			}
		}
		if out == nil {
			out = []map[string]any{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"profiles": out})
	})
}

func handleGetRunProtectedEffects(w http.ResponseWriter, r *http.Request, store state.Store, runID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
		return
	}
	if _, err := runHeader(store, runID); err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
		return
	}
	ps, ok := store.(state.ProtectedInvocationStore)
	if !ok || ps == nil {
		writeJSON(w, http.StatusOK, map[string]any{"effects": []state.ProtectedEffectRecord{}})
		return
	}
	effects, err := ps.ListProtectedEffects(runID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	if effects == nil {
		effects = []state.ProtectedEffectRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"effects": effects})
}
