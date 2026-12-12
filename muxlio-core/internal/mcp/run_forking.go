package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

func decodeStrictArgs(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// forkComparisonLimit bounds comparison projections returned to MCP clients.
// Run inputs, outputs, and full plan documents stay behind the dedicated run,
// activation, and workflow-version detail tools.
const forkComparisonLimit = 200

func (s *server) toolForkRun(args json.RawMessage) toolCallResult {
	var p struct {
		RunID            string          `json:"runId"`
		Plan             json.RawMessage `json:"plan,omitempty"`
		PlanDigest       string          `json:"planDigest,omitempty"`
		WorkflowID       string          `json:"workflowId,omitempty"`
		Input            json.RawMessage `json:"input"`
		ReuseActivations []string        `json:"reuseActivations,omitempty"`
		Start            bool            `json:"start,omitempty"`
	}
	if err := decodeStrictArgs(args, &p); err != nil {
		return errResult("invalid arguments: " + err.Error())
	}
	p.PlanDigest = strings.TrimSpace(p.PlanDigest)
	p.WorkflowID = strings.TrimSpace(p.WorkflowID)
	if p.RunID == "" {
		return errResult("runId is required")
	}
	hasPlan := len(p.Plan) > 0 && string(p.Plan) != "null"
	selectors := 0
	for _, present := range []bool{hasPlan, p.PlanDigest != "", p.WorkflowID != ""} {
		if present {
			selectors++
		}
	}
	// Selectors are rejected before any request is sent, because a fork
	// creation attempt cannot be retried safely without an idempotency key.
	if selectors > 1 {
		return errResult("select at most one of plan, planDigest, or workflowId")
	}
	// An omitted or explicit null input inherits the source run's inputs,
	// matching the fork request contract. Never serialize input: null, which
	// the coordinator would record as a literal null input instead.
	hasInput := len(p.Input) > 0 && string(p.Input) != "null"
	body := map[string]any{"start": p.Start}
	if hasInput {
		body["input"] = p.Input
	}
	if hasPlan {
		body["plan"] = p.Plan
	}
	if p.PlanDigest != "" {
		body["planDigest"] = p.PlanDigest
	}
	if p.WorkflowID != "" {
		body["workflowId"] = p.WorkflowID
	}
	if p.ReuseActivations != nil {
		body["reuseActivations"] = p.ReuseActivations
	}
	resp, err := s.api.post("/v1/runs/"+url.PathEscape(p.RunID)+"/fork", body)
	if err != nil {
		return errResult("fork request outcome is uncertain; inspect list_runs before retrying: " + err.Error())
	}
	if resp.isError() {
		if resp.statusCode >= 500 {
			return errResult("fork request outcome is uncertain; if the fork was persisted its runId is in the coordinator message — inspect list_runs before retrying (fork creation is not idempotent): " + resp.asText())
		}
		// Deterministic 4xx rejections persist nothing; no retry guidance.
		return errResult("fork request failed: " + resp.asText())
	}
	var created struct {
		RunID   string `json:"runId"`
		Started bool   `json:"started"`
	}
	if err := json.Unmarshal(resp.body, &created); err != nil {
		return apiResultOrError(resp)
	}
	state := "created and dormant; call start_persisted_run with this runId to execute the same run"
	if created.Started {
		state = "created and execution was requested; inspect get_run for progress"
	}
	out, _ := json.Marshal(map[string]any{
		"runId":            created.RunID,
		"started":          created.Started,
		"status":           state,
		"reuseActivations": p.ReuseActivations,
	})
	return toolCallResult{Content: []contentBlock{{Type: "text", Text: string(out)}}}
}

// comparisonRunSide projects one compared run without its inputs, outputs, or
// full plan document. Callers follow the referenced detail tools instead.
type comparisonRun struct {
	ID           string          `json:"id"`
	State        string          `json:"state"`
	PlanDigest   string          `json:"planDigest"`
	WorkflowName string          `json:"workflowName"`
	Fork         json.RawMessage `json:"fork"`
}

func comparisonRunSide(run *comparisonRun) map[string]any {
	if run == nil {
		return nil
	}
	side := map[string]any{"runId": run.ID, "state": run.State, "planDigest": run.PlanDigest}
	if run.WorkflowName != "" {
		side["workflowName"] = run.WorkflowName
	}
	if len(run.Fork) > 0 && string(run.Fork) != "null" {
		var fork struct {
			SourceRunID string `json:"sourceRunId"`
		}
		if json.Unmarshal(run.Fork, &fork) == nil && fork.SourceRunID != "" {
			side["forkedFromRunId"] = fork.SourceRunID
		}
	}
	return side
}

func (s *server) toolCompareRuns(args json.RawMessage) toolCallResult {
	var p struct {
		RunID      string `json:"runId"`
		OtherRunID string `json:"otherRunId"`
	}
	if err := decodeStrictArgs(args, &p); err != nil {
		return errResult("invalid arguments: " + err.Error())
	}
	if p.RunID == "" || p.OtherRunID == "" {
		return errResult("runId and otherRunId are required")
	}
	resp, err := s.api.get("/v1/runs/"+url.PathEscape(p.RunID)+"/compare", url.Values{"other": {p.OtherRunID}})
	if err != nil {
		return errResult("coordinator request failed: " + err.Error())
	}
	if resp.isError() {
		return apiResultOrError(resp)
	}
	var comparison struct {
		BeforeAccounting json.RawMessage `json:"beforeAccounting"`
		AfterAccounting  json.RawMessage `json:"afterAccounting"`
		Before           *comparisonRun  `json:"before"`
		After            *comparisonRun  `json:"after"`
		InputsChanged    bool            `json:"inputsChanged"`
		PlanChanged      bool            `json:"planChanged"`
		ResultsChanged   bool            `json:"resultsChanged"`
		Activations      []struct {
			ScopePath []string `json:"scopePath"`
			NodeID    string   `json:"nodeId"`
			Changed   bool     `json:"changed"`
			Before    *struct {
				ID    string `json:"id"`
				State string `json:"state"`
			} `json:"before"`
			After *struct {
				ID    string `json:"id"`
				State string `json:"state"`
			} `json:"after"`
		} `json:"activations"`
		ReusedOutputs []struct {
			SubjectID string         `json:"subjectId"`
			Payload   map[string]any `json:"payload"`
		} `json:"reusedOutputs"`
	}
	if err := json.Unmarshal(resp.body, &comparison); err != nil {
		// Never pass raw comparison payloads (full runs/plans) through, and
		// never report a truncated body as success.
		return errResult(fmt.Sprintf("coordinator comparison payload could not be projected (%d bytes received; it may have been truncated at the client limit). Use the REST compare endpoint directly.", len(resp.body)))
	}
	rows := make([]map[string]any, 0, len(comparison.Activations))
	for _, row := range comparison.Activations {
		entry := map[string]any{"scopePath": row.ScopePath, "nodeId": row.NodeID, "changed": row.Changed}
		if row.Before != nil {
			entry["beforeActivationId"] = row.Before.ID
			entry["beforeState"] = row.Before.State
		}
		if row.After != nil {
			entry["afterActivationId"] = row.After.ID
			entry["afterState"] = row.After.State
		}
		rows = append(rows, entry)
	}
	activationsTruncated := len(rows) > forkComparisonLimit
	if activationsTruncated {
		rows = rows[:forkComparisonLimit]
	}
	reuse := make([]map[string]any, 0, len(comparison.ReusedOutputs))
	for _, event := range comparison.ReusedOutputs {
		entry := map[string]any{"activationId": event.SubjectID}
		for _, key := range []string{"sourceRunId", "sourceActivationId"} {
			if value, ok := event.Payload[key]; ok {
				entry[key] = value
			}
		}
		reuse = append(reuse, entry)
	}
	reuseTruncated := len(reuse) > forkComparisonLimit
	if reuseTruncated {
		reuse = reuse[:forkComparisonLimit]
	}
	out := map[string]any{
		"before":          comparisonRunSide(comparison.Before),
		"after":           comparisonRunSide(comparison.After),
		"inputsChanged":   comparison.InputsChanged,
		"planChanged":     comparison.PlanChanged,
		"resultsChanged":  comparison.ResultsChanged,
		"activationRows":  rows,
		"activationTotal": len(comparison.Activations),
		"reusedOutputs":   reuse,
		"references": map[string]string{
			"runs":        "get_run",
			"activations": "get_activations",
			"attempts":    "get_attempts",
			"outcome":     "get_run_summary",
			"plan":        "get_workflow_version",
		},
	}
	if activationsTruncated {
		out["activationRowsTruncated"] = true
	}
	if reuseTruncated {
		out["reusedOutputsTruncated"] = true
	}
	if len(comparison.BeforeAccounting) > 0 {
		out["beforeAccounting"] = comparison.BeforeAccounting
	}
	if len(comparison.AfterAccounting) > 0 {
		out["afterAccounting"] = comparison.AfterAccounting
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return errResult("could not encode comparison")
	}
	return toolCallResult{Content: []contentBlock{{Type: "text", Text: string(raw)}}}
}
