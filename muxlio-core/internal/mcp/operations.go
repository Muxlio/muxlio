package mcp

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
)

// These reads deliberately use the coordinator's administrator protected
// operational endpoints. Scoped run and worker grants cannot inspect global
// execution histories; the REST endpoint remains the authorization boundary.
func (s *server) toolCoordinatorDiagnostics() toolCallResult {
	resp, err := s.api.get("/v1/operations", url.Values{"kind": {"subsystems"}})
	if err != nil {
		return resultJSON(map[string]any{"state": "unreachable", "reasonCode": "coordinator_unreachable"})
	}
	if resp.isError() {
		return apiResultOrError(resp)
	}
	var data struct {
		Subsystems []struct {
			Status string `json:"status"`
		} `json:"subsystems"`
		Admission *struct {
			Ready  bool   `json:"ready"`
			Reason string `json:"reason,omitempty"`
			Code   string `json:"code,omitempty"`
		} `json:"admission"`
	}
	if json.Unmarshal(resp.body, &data) != nil {
		return errResult("coordinator returned invalid operational diagnostics")
	}
	state, reason := "operational_ready", ""
	switch {
	case data.Admission == nil:
		// The coordinator did not report admission readiness, so the snapshot
		// is incomplete rather than healthy.
		state, reason = "degraded", "diagnostics_partial"
	case !data.Admission.Ready:
		state, reason = "admission_blocked", "admission_blocked"
		if admissionCause(data.Admission.Code, data.Admission.Reason) == "draining" {
			state, reason = "draining", "coordinator_draining"
		}
	case len(data.Subsystems) == 0:
		// Admission is ready but no subsystem has reported a reading yet
		// (e.g. just after startup): partial information, not degraded.
		state, reason = "diagnostics_partial", "diagnostics_partial"
	default:
		for _, subsystem := range data.Subsystems {
			if subsystem.Status != "ok" {
				state, reason = "degraded", "subsystem_unhealthy"
				break
			}
		}
	}
	var out map[string]any
	if json.Unmarshal(resp.body, &out) != nil {
		return errResult("coordinator returned invalid operational diagnostics")
	}
	out["state"] = state
	if reason != "" {
		out["reasonCode"] = reason
	}
	return resultJSON(out)
}

// admissionCause prefers the coordinator's stable cause code and falls back to
// the reason text for coordinators that predate the code field.
func admissionCause(code, reason string) string {
	if code != "" {
		return code
	}
	if strings.Contains(strings.ToLower(reason), "draining") {
		return "draining"
	}
	return ""
}

func (s *server) toolExecutionDiagnostics(args json.RawMessage) toolCallResult {
	var request struct {
		Category string `json:"category"`
		Limit    *int   `json:"limit"`
		Offset   *int   `json:"offset"`
	}
	if len(args) == 0 || json.Unmarshal(args, &request) != nil {
		return errResult("invalid execution diagnostics arguments")
	}
	switch request.Category {
	case "queue", "detached", "recovery", "attention":
	default:
		return errResult("category must be queue, detached, recovery, or attention")
	}
	limit, offset := 50, 0
	if request.Limit != nil {
		limit = *request.Limit
	}
	if request.Offset != nil {
		offset = *request.Offset
	}
	if limit < 1 || limit > 100 || offset < 0 {
		return errResult("limit must be 1..100 and offset must be non-negative")
	}
	query := url.Values{"kind": {request.Category}, "limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
	resp, err := s.api.get("/v1/operations", query)
	if err != nil {
		return errResult("coordinator request failed: " + err.Error())
	}
	return apiResultOrError(resp)
}

func resultJSON(value any) toolCallResult {
	raw, err := json.Marshal(value)
	if err != nil {
		return errResult("could not encode coordinator diagnostics")
	}
	return toolCallResult{Content: []contentBlock{{Type: "text", Text: string(raw)}}}
}
