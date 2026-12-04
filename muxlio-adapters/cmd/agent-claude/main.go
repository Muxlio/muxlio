// agent-claude adapter for muxlio.
//
// Reads an adapter.Request from stdin, invokes the Anthropic Claude CLI
// non-interactively (one-shot or persistent session create/resume), collects
// declared output files and the final assistant text, and writes an
// adapter.Response to stdout.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/muxlio/muxlio-adapters/accounting"
	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

func main() {
	if adapter.ReportReleaseVersion(os.Args) {
		return
	}
	if adapter.ProbeRequested(os.Args) {
		adapter.RunProbe(runnerChecks(resolveClaudeCLI(), "auth", "status")...)
		return
	}
	req, err := adapter.ReadRequestWithManifest(manifest)
	if err != nil {
		adapter.Fail("agent-claude: %v", err)
	}
	if err := adapter.CheckRunnerEnvironment(req, resolveClaudeCLI()); err != nil {
		adapter.Fail("agent-claude: %v", err)
	}

	model := ""
	if len(req.Params) > 0 {
		var p struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			adapter.Fail("agent-claude: invalid params: %v", err)
		}
		model = p.Model
	}

	claudeCLI := resolveClaudeCLI()
	workDir, err := adapter.WorkingDir(req)
	if err != nil {
		adapter.Fail("agent-claude: finding working directory: %v", err)
	}

	prompt, err := buildPrompt(req)
	if err != nil {
		adapter.Fail("agent-claude: %v", err)
	}

	var observedVersion string
	args, err := adapter.AuthorizeRunner(req, claudeCLI, func(p *contract.AuthorizationPolicy, version string) ([]string, error) {
		observedVersion = version
		return sessionInvocationArgs(p, version, model, req.WorkDir, prompt, req.Session)
	})
	if err != nil {
		adapter.Fail("agent-claude: %v", err)
	}
	runnerVersion := observedVersion
	if runnerVersion == "" {
		runnerVersion = adapter.CommandCheck(contract.ProbeVersion, claudeCLI, "--version").Version
	}
	sessionCtx, err := prepareClaudeSession(req, workDir, runnerVersion)
	if err != nil {
		adapter.Fail("agent-claude: %v", err)
	}

	cmd := exec.Command(claudeCLI, args...)
	cmd.Dir = workDir
	stderr := &tailBuffer{limit: 8 * 1024}
	cmd.Stderr = stderr
	cmd.Env = adapter.CleanEnvForChild()

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		adapter.Fail("agent-claude: stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		adapter.Fail("agent-claude: starting claude CLI: %v\n(hint: install the Anthropic Claude CLI or set $CLAUDE_CLI)", err)
	}

	// Parse the newline-delimited stream-json event stream.
	var textChunks adapter.BoundedBuffer
	var quota *contract.Availability
	var rateLimit claudeRateLimit
	var runErr string
	completed := false
	var observedSessionID string
	var firstOutputAt *time.Time
	var lastCumulativeState *claudeUsageState
	var lastCumulative bool
	markFirstOutput := func() {
		if firstOutputAt == nil {
			now := time.Now().UTC()
			firstOutputAt = &now
		}
	}
	observeSessionID := func(ev map[string]json.RawMessage) {
		rawID, hasField := ev["session_id"]
		if !hasField || len(rawID) == 0 || string(rawID) == "null" {
			return
		}
		var sid string
		if json.Unmarshal(rawID, &sid) != nil || strings.TrimSpace(sid) == "" {
			if req.Session != nil {
				runErr = appendFailure(runErr, "malformed claude session_id field")
			}
			return
		}
		if observedSessionID != "" && observedSessionID != sid {
			runErr = appendFailure(runErr, fmt.Sprintf("conflicting claude session_id values (%q vs %q)", observedSessionID, sid))
			return
		}
		observedSessionID = sid
		_ = recorderReportSession(nil, sid, runnerVersion, req.Session == nil)
	}

	var confirmedTokens *contract.TokenMeasures
	var confirmedCosts []contract.CostMeasure
	recorder := accounting.NewRecorder()
	observeSessionID = func(ev map[string]json.RawMessage) {
		rawID, hasField := ev["session_id"]
		if !hasField || len(rawID) == 0 || string(rawID) == "null" {
			return
		}
		var sid string
		if json.Unmarshal(rawID, &sid) != nil || strings.TrimSpace(sid) == "" {
			if req.Session != nil {
				runErr = appendFailure(runErr, "malformed claude session_id field")
			}
			return
		}
		if observedSessionID != "" && observedSessionID != sid {
			runErr = appendFailure(runErr, fmt.Sprintf("conflicting claude session_id values (%q vs %q)", observedSessionID, sid))
			return
		}
		observedSessionID = sid
		_ = recorder.ReportSession(contract.AccountingSession{
			ID:       sid,
			Provider: "anthropic",
			Source:   "claude-session",
			Version:  runnerVersion,
			Isolated: req.Session == nil,
		})
	}
	if model != "" {
		_ = recorder.ReportModel(contract.AccountingModel{ID: model, Role: "requested", Source: "adapter-params"})
	}
	publisher := adapter.NewAccountingPublisher()
	_ = recorder.SetCoverage(contract.AccountingKey{Kind: "tokens"}, "unknown", "no-confirmed-report")
	stdoutTail := &tailBuffer{limit: 32 * 1024}

	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		_, _ = stdoutTail.Write([]byte(line + "\n"))
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		typeRaw, ok := ev["type"]
		if !ok {
			continue
		}
		var evType string
		_ = json.Unmarshal(typeRaw, &evType)

		switch evType {
		case "system":
			observeSessionID(ev)
			var selected string
			if json.Unmarshal(ev["model"], &selected) == nil && selected != "" {
				_ = recorder.ReportModel(contract.AccountingModel{ID: selected, Role: "selected", Source: "claude-init"})
			}
		case "rate_limit_event":
			var reported claudeRateLimit
			if json.Unmarshal(ev["rate_limit_info"], &reported) == nil && reported.Status != "" {
				rateLimit = reported
			}
		case "assistant":
			observeSessionID(ev)
			markFirstOutput()
			var message struct {
				Model string `json:"model"`
			}
			if json.Unmarshal(ev["message"], &message) == nil && message.Model != "" {
				served := message.Model
				_ = recorder.ReportModel(contract.AccountingModel{ID: served, Role: "served", Source: "claude-assistant"})
			}
			for _, chunk := range extractAssistantText(ev["message"]) {
				adapter.CaptureAgentText(&textChunks, chunk)
			}
		case "text":
			markFirstOutput()
			var payload struct {
				Content string `json:"content"`
			}
			if dataRaw, ok := ev["data"]; ok {
				_ = json.Unmarshal(dataRaw, &payload)
			}
			if payload.Content != "" {
				adapter.CaptureAgentText(&textChunks, payload.Content)
			}
		case "completion", "done":
			observeSessionID(ev)
			completed = true
		case "result":
			observeSessionID(ev)
			var models map[string]json.RawMessage
			if json.Unmarshal(ev["modelUsage"], &models) == nil {
				for id := range models {
					_ = recorder.ReportModel(contract.AccountingModel{ID: id, Role: "served", Source: "claude-result-model-usage"})
				}
			}
			completed = true
			cumulative := isClaudeUsageCumulative(ev)
			rawEntry, decodeErr := claudeAccountingEntry(ev)
			if decodeErr != nil {
				adapter.AppendLogChunk("stderr", "accounting-observation-rejected")
			}
			entry, cumState, deltaErr := resolveClaudeTurnAccounting(sessionCtx, req, rawEntry, cumulative)
			if deltaErr != nil {
				adapter.AppendLogChunk("stderr", "accounting-observation-rejected")
			}
			lastCumulative = cumulative
			lastCumulativeState = cumState
			if entry.Tokens != nil {
				confirmedTokens = entry.Tokens
			} else if !cumulative {
				entry.Tokens = confirmedTokens
			}
			if len(entry.Costs) > 0 {
				confirmedCosts = entry.Costs
			} else if !cumulative {
				entry.Costs = confirmedCosts
			}
			if entry.Tokens == nil && len(entry.Costs) == 0 {
				// A result without verifiable turn-scoped usage or cost reports no accounting.
			} else if err := recorder.ReplaceScope("invocation", []accounting.Part{{Scope: "invocation", Entry: entry}}); err == nil {
				if entry.Tokens != nil {
					_ = recorder.SetCoverage(contract.AccountingKey{Kind: "tokens"}, "partial", "source-coverage-unverified")
				}
				if len(entry.Costs) > 0 {
					_ = recorder.SetCoverage(contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "unspecified"}, "partial", "source-coverage-unverified")
				}
				if snapshot, err := recorder.Snapshot(); err == nil {
					_ = publisher.Publish(*snapshot, true)
				}
			}
			for _, key := range []string{"result", "text", "content"} {
				var s string
				if raw, ok := ev[key]; ok {
					if json.Unmarshal(raw, &s) == nil && s != "" {
						if textChunks.Len() == 0 {
							adapter.CaptureAgentText(&textChunks, s)
						}
						break
					}
				}
			}
			var isErr bool
			_ = json.Unmarshal(ev["is_error"], &isErr)
			if isErr {
				runErr = appendFailure(runErr, "claude reported a terminal error")
				var result string
				var status int
				_ = json.Unmarshal(ev["result"], &result)
				_ = json.Unmarshal(ev["api_error_status"], &status)
				quota = claudeQuotaAvailability(result, status, rateLimit, time.Now())
			}
			for _, key := range []string{"error", "subtype"} {
				if raw, ok := ev[key]; ok && len(raw) > 0 && string(raw) != "null" {
					var s string
					if json.Unmarshal(raw, &s) != nil {
						s = strings.TrimSpace(string(raw))
					}
					if s == "" {
						continue
					}
					if key == "subtype" && !strings.Contains(strings.ToLower(s), "error") {
						continue
					}
					runErr = appendFailure(runErr, s)
					break
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		_ = cmd.Process.Kill()
		runErr = appendFailure(runErr, fmt.Sprintf("reading claude stdout: %v", err))
	}

	if err := cmd.Wait(); err != nil {
		runErr = appendFailure(runErr, fmt.Sprintf("claude process error: %v", err))
	}
	adapter.AppendLogChunk("stderr", stderr.String())
	if !completed {
		runErr = appendFailure(runErr, "claude stream ended without a terminal event")
	}

	sessionHandle, sessionErr := finalizeClaudeSession(sessionCtx, req, observedSessionID, completed, runErr, lastCumulativeState, lastCumulative)
	if sessionErr != "" {
		runErr = appendFailure(runErr, sessionErr)
	}

	finalAccounting, accountingErr := adapter.FinalizeAccounting(recorder, publisher)
	if accountingErr != nil {
		adapter.AppendLogChunk("stderr", "accounting-finalization-failed: confirmed progress remains partial")
	}
	if runErr != "" {
		availability := quota
		if availability == nil {
			availability = adapter.ClassifyAuthenticationFailure(runErr, stderr.String())
			runErr = adapter.RunnerFailure(runErr, stderr.String(), "claude auth login")
		}
		runErr = appendFailure(runErr, "stdout tail: "+stdoutTail.String())
		if availability != nil {
			adapter.FailWithAvailability(finalAccounting, availability, "agent-claude: %s", withStderr(runErr, stderr.String()))
		}
		adapter.FailWithAccounting(finalAccounting, "agent-claude: %s", withStderr(runErr, stderr.String()))
	}

	// Provider turn is confirmed completed. Preserve TurnCompleted + Session even
	// when declared output files are missing or invalid so F04 commits the
	// advanced native conversation handle while failing output validation.
	outputs, missing, outputErrors := adapter.CollectOutputs(req)
	outputs["_text"] = map[string]any{
		"mime": "text/plain",
		"data": textChunks.String(),
	}

	errMsg := ""
	if len(missing) > 0 {
		errMsg = withStderr(
			fmt.Sprintf("claude did not write expected output files: %s", strings.Join(missing, ", ")),
			stderr.String(),
		)
	}

	_ = adapter.WriteResponse(adapter.Response{
		Outputs:       outputs,
		OutputErrors:  outputErrors,
		Error:         errMsg,
		Accounting:    finalAccounting,
		Session:       sessionHandle,
		TurnCompleted: true,
		FirstOutputAt: firstOutputAt,
	})
}

func recorderReportSession(_ *accounting.Recorder, _, _ string, _ bool) error { return nil }

// extractAssistantText pulls text from a "message" JSON blob.
// Supports both a plain string content and an array of content blocks.
func extractAssistantText(raw json.RawMessage) []string {
	if raw == nil {
		return nil
	}
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return nil
	}
	var s string
	if json.Unmarshal(msg.Content, &s) == nil && s != "" {
		return []string{s}
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(msg.Content, &blocks) != nil {
		return nil
	}
	var chunks []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			chunks = append(chunks, b.Text)
		}
	}
	return chunks
}

func buildPrompt(req *adapter.Request) (string, error) {
	return adapter.ComposePrompt(req)
}

func resolveClaudeCLI() string {
	if v := os.Getenv("CLAUDE_CLI"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, ".local", "bin", "claude"),
		"claude",
	}
	for _, c := range candidates {
		if path, err := exec.LookPath(c); err == nil {
			return path
		}
	}
	return filepath.Join(home, ".local", "bin", "claude")
}

type tailBuffer struct {
	data  []byte
	limit int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.limit <= 0 {
		return n, nil
	}
	if len(p) >= b.limit {
		b.data = append(b.data[:0], p[len(p)-b.limit:]...)
		return n, nil
	}
	if excess := len(b.data) + len(p) - b.limit; excess > 0 {
		copy(b.data, b.data[excess:])
		b.data = b.data[:len(b.data)-excess]
	}
	b.data = append(b.data, p...)
	return n, nil
}

func (b *tailBuffer) String() string { return string(b.data) }

func withStderr(reason, stderr string) string {
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return reason
	}
	return fmt.Sprintf("%s (stderr: %s)", reason, stderr)
}

func appendFailure(current, next string) string {
	if current == "" {
		return next
	}
	return current + "; " + next
}
