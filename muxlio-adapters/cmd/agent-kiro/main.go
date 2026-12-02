// agent-kiro adapter for muxlio.
//
// Reads an adapter.Request from stdin, invokes kiro-cli non-interactively,
// collects output files and the final assistant text, writes adapter.Response.
//
// Params (via node.params JSON):
//
//	model   string   kiro model name, e.g. "auto"; omitted uses the CLI default
//	creditPricingContext string  verified "commercial-paid-usd" tariff; omitted by default
//
// Special input port:
//
//	"feature"  map with title/spec/files — expanded inline into the prompt
//
// Built-in output port always populated:
//
//	"_text"    the last assistant text message from the session
//
// kiro-cli resolution order:
//  1. $KIRO_CLI env var
//  2. ~/.local/bin/kiro-cli
//  3. kiro-cli / kiro on PATH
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
	"github.com/muxlio/muxlio-adapters/acp"
	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

func main() {
	if adapter.ProbeRequested(os.Args) {
		adapter.RunProbe(runnerChecks(resolveKiroCLI(), "whoami")...)
		return
	}
	req, err := adapter.ReadRequestWithManifest(manifest)
	if err != nil {
		adapter.Fail("agent-kiro: %v", err)
	}
	if err := adapter.CheckRunnerEnvironment(req, resolveKiroCLI()); err != nil {
		adapter.Fail("agent-kiro: %v", err)
	}

	model := ""
	pricingContext := ""
	usageAt := time.Now().UTC()
	if req.Params != nil {
		var p struct {
			Model                string `json:"model"`
			CreditPricingContext string `json:"creditPricingContext"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			adapter.Fail("agent-kiro: invalid params: %v", err)
		}
		if p.Model != "" {
			model = p.Model
		}
		pricingContext = p.CreditPricingContext
	}

	kiroCLI := resolveKiroCLI()
	workDir, err := adapter.WorkingDir(req)
	if err != nil {
		adapter.Fail("agent-kiro: finding working directory: %v", err)
	}

	prompt, err := adapter.ComposePrompt(req)
	if err != nil {
		adapter.Fail("agent-kiro: %v", err)
	}

	var sessionRunnerVersion string
	args, err := adapter.AuthorizeRunner(req, kiroCLI, func(p *contract.AuthorizationPolicy, version string) ([]string, error) {
		sessionRunnerVersion = version
		resumeID, err := adapter.NativeResumeID(req, version)
		if err != nil {
			return nil, err
		}
		args, err := invocationArgs(p, version, model, req.WorkDir, prompt)
		if err != nil {
			return nil, err
		}
		return sessionInvocationArgs(args, resumeID), nil
	})
	if err != nil {
		adapter.Fail("agent-kiro: %v", err)
	}
	cmd := exec.Command(kiroCLI, args...)
	cmd.Dir = workDir
	stderr := &tailBuffer{limit: 8 * 1024}
	cmd.Stderr = stderr
	cmd.Env = adapter.CleanEnvForChild()
	// Kiro's per-invocation request capture preserves actual repeated history,
	// tool schemas and tool results. Never mix another run's captures into this
	// invocation, and remove prompt-bearing files before returning a response.
	captureDir, captureErr := os.MkdirTemp("", "muxlio-kiro-accounting-")
	if captureErr == nil {
		filtered := cmd.Env[:0]
		for _, env := range cmd.Env {
			if !strings.HasPrefix(env, "KIRO_DUMP_REQUESTS=") && !strings.HasPrefix(env, "KIRO_DUMP_REQUESTS_DIR=") {
				filtered = append(filtered, env)
			}
		}
		cmd.Env = append(filtered, "KIRO_DUMP_REQUESTS=1", "KIRO_DUMP_REQUESTS_DIR="+captureDir)
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		if captureDir != "" {
			_ = os.RemoveAll(captureDir)
		}
		adapter.Fail("agent-kiro: stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		if captureDir != "" {
			_ = os.RemoveAll(captureDir)
		}
		adapter.Fail("agent-kiro: starting kiro-cli: %v", err)
	}

	// Parse the stream-json event stream.
	// Collect all assistant text chunks; watch for runFinished.
	var textChunks adapter.BoundedBuffer
	var runErr string
	var quota *contract.Availability
	var completed bool
	nativeID := ""
	var usage *adapter.TokenCounters
	var estimate kiroOutputEstimator
	recorder := accounting.NewRecorder()
	if model != "" {
		_ = recorder.ReportModel(contract.AccountingModel{ID: model, Role: "requested", Source: "adapter-params"})
	}
	publisher := adapter.NewAccountingPublisher()
	_ = recorder.SetCoverage(contract.AccountingKey{Kind: "tokens"}, "unknown", "no-confirmed-report")
	stdoutTail := &tailBuffer{limit: 32 * 1024}

	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024) // 1 MB line buffer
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
		case "runStarted", "sessionUpdate", "runFinished":
			var payload struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(ev["data"], &payload)
			if err := adapter.ObserveNativeSessionID(req, &nativeID, payload.SessionID); err != nil {
				_ = cmd.Process.Kill()
				runErr = appendFailure(runErr, err.Error())
			}
		}
		if runErr != "" {
			break
		}
		estimate.observe(evType, ev["data"])
		// ACP reports turn metadata on sessionUpdate before runFinished. The
		// final event may carry no usage; do not discard already reported counts.
		if evType == "sessionUpdate" || evType == "runFinished" || evType == "runError" {
			for _, id := range acp.SelectedModels(kiroSessionUpdateBody(ev["data"])) {
				_ = recorder.ReportModel(contract.AccountingModel{ID: id, Role: "selected", Source: "kiro-session-config"})
			}
			if reported := parseKiroUsage(ev["data"]); reported != nil {
				usage = mergeTerminalUsage(usage, reported)
				_ = recorder.ReplaceScope("tokens", []accounting.Part{{Scope: "tokens", Entry: contract.AccountingEntry{ID: "tokens", Tokens: adapter.CollectedTokenMeasures(usage, "kiro-cli")}}})
				_ = recorder.SetCoverage(contract.AccountingKey{Kind: "tokens"}, "partial", "source-coverage-unverified")
			}
			if err := recordKiroCreditsAt(recorder, ev["data"], pricingContext, usageAt); err != nil {
				adapter.AppendLogChunk("stderr", "accounting-observation-rejected")
			}
			if snapshot, err := recorder.Snapshot(); err == nil {
				_ = publisher.Publish(*snapshot, true)
			}
		}

		switch evType {
		case "sessionUpdate":
			var payload struct {
				Kind    string `json:"sessionUpdate"`
				Content struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			}
			if raw := kiroSessionUpdateBody(ev["data"]); len(raw) > 0 {
				_ = json.Unmarshal(raw, &payload)
			}
			if payload.Kind == "agent_message_chunk" && payload.Content.Type == "text" {
				adapter.CaptureAgentText(&textChunks, payload.Content.Text)
			}
		case "text":
			// Incremental assistant text.
			var payload struct {
				Content string `json:"content"`
			}
			if dataRaw, ok := ev["data"]; ok {
				_ = json.Unmarshal(dataRaw, &payload)
			}
			if payload.Content != "" {
				adapter.CaptureAgentText(&textChunks, payload.Content)
			}
		case "runFinished":
			var payload struct {
				StopReason string `json:"stopReason"`
				Status     string `json:"status"`
				FinalText  string `json:"finalText"`
				ExitCode   *int   `json:"exitCode"`
				Error      string `json:"error"`
			}
			dataRaw := ev["data"]
			if len(dataRaw) == 0 || strings.TrimSpace(string(dataRaw)) == "null" || json.Unmarshal(dataRaw, &payload) != nil {
				runErr = appendFailure(runErr, "malformed kiro runFinished data")
				continue
			}
			completed = true
			if payload.Status != "" && payload.Status != "success" {
				runErr = appendFailure(runErr, fmt.Sprintf("kiro run finished with status %s", payload.Status))
			}
			if req.Session != nil && (payload.Status != "success" || payload.StopReason != "end_turn") {
				runErr = appendFailure(runErr, "kiro did not confirm a completed session turn")
			}
			if textChunks.Len() == 0 && payload.FinalText != "" {
				adapter.CaptureAgentText(&textChunks, payload.FinalText)
			}
			if payload.ExitCode != nil && *payload.ExitCode != 0 {
				runErr = appendFailure(runErr, fmt.Sprintf("kiro-cli exited with code %d", *payload.ExitCode))
			}
			if payload.Error != "" {
				runErr = appendFailure(runErr, payload.Error)
				if report := kiroQuotaAvailability(payload.Error); report != nil {
					quota = report
				}
			}
		case "runError":
			var payload struct {
				Stage   string `json:"stage"`
				Message string `json:"message"`
			}
			dataRaw := ev["data"]
			if len(dataRaw) == 0 || strings.TrimSpace(string(dataRaw)) == "null" || json.Unmarshal(dataRaw, &payload) != nil {
				runErr = appendFailure(runErr, "malformed kiro runError data")
				continue
			}
			completed = true
			switch {
			case payload.Message != "":
				runErr = appendFailure(runErr, payload.Message)
				if report := kiroQuotaAvailability(payload.Message); report != nil {
					quota = report
				}
			case payload.Stage != "":
				runErr = appendFailure(runErr, fmt.Sprintf("kiro run error at stage %s", payload.Stage))
			default:
				runErr = appendFailure(runErr, "kiro run error")
			}
		}
	}
	if err := scanner.Err(); err != nil {
		_ = cmd.Process.Kill()
		runErr = appendFailure(runErr, fmt.Sprintf("reading kiro-cli stdout: %v", err))
	}

	if err := cmd.Wait(); err != nil {
		runErr = appendFailure(runErr, fmt.Sprintf("kiro-cli process error: %v", err))
	}
	adapter.AppendLogChunk("stderr", stderr.String())
	if !completed {
		runErr = appendFailure(runErr, "stream ended without a completion event")
	}
	if err := recordKiroEstimates(recorder, usage, &estimate, captureDir); err != nil || captureErr != nil {
		adapter.AppendLogChunk("stderr", "accounting-estimate-incomplete")
	}
	if captureDir != "" {
		if err := os.RemoveAll(captureDir); err != nil {
			adapter.AppendLogChunk("stderr", "accounting-capture-cleanup-failed")
		}
	}
	finalAccounting, accountingErr := adapter.FinalizeAccounting(recorder, publisher)
	if accountingErr != nil {
		adapter.AppendLogChunk("stderr", "accounting-finalization-failed: confirmed progress remains partial")
	}
	if runErr != "" {
		diagnostics := stderr.String() + "\n" + stdoutTail.String()
		runErr = adapter.RunnerFailure(runErr, diagnostics, "kiro-cli login")
		diagnosticPath := filepath.Join(req.WorkDir, "kiro-stream.jsonl")
		_ = os.WriteFile(diagnosticPath, []byte(adapter.Redact(stdoutTail.String())), 0o600)
		runErr = appendFailure(runErr, "stdout tail: "+stdoutTail.String())
		if quota != nil {
			adapter.FailWithAvailability(finalAccounting, quota, "agent-kiro: %s", withStderr(runErr, stderr.String()))
		}
		if availability := adapter.ClassifyAuthenticationFailure(runErr, diagnostics); availability != nil {
			adapter.FailWithAvailability(finalAccounting, availability, "agent-kiro: %s", withStderr(runErr, stderr.String()))
		}
		adapter.FailWithAccounting(finalAccounting, "agent-kiro: %s", withStderr(runErr, stderr.String()))
	}

	handle, err := adapter.NativeSessionResult(req, sessionRunnerVersion, nativeID)
	if err != nil {
		adapter.FailWithAccounting(finalAccounting, "agent-kiro: %v", err)
	}

	// Collect declared outputs. Scalar ports (no file path) are returned as
	// parsed JSON values; file-artifact ports as {mime, path, data} maps.
	outputs, missing, outputErrors := adapter.CollectOutputs(req)

	// Always populate the special "_text" port with the full assistant response.
	fullText := textChunks.String()
	outputs["_text"] = map[string]any{
		"mime": "text/plain",
		"data": fullText,
	}

	errMsg := ""
	if len(missing) > 0 {
		errMsg = withStderr(
			fmt.Sprintf("kiro did not write expected output files: %s", strings.Join(missing, ", ")),
			stderr.String(),
		)
	}

	_ = adapter.WriteResponse(adapter.Response{Outputs: outputs, OutputErrors: outputErrors, Error: errMsg, Accounting: finalAccounting, Session: handle, TurnCompleted: handle != nil})
}

// kiroSessionUpdateBody returns the ACP session/update payload carried in a
// stream-json sessionUpdate event. Kiro normally nests it under data.update; a
// bare update object in data is accepted when it already carries sessionUpdate.
func kiroSessionUpdateBody(data json.RawMessage) json.RawMessage {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	var wrapped struct {
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(data, &wrapped) == nil && len(wrapped.Update) > 0 && string(wrapped.Update) != "null" {
		return wrapped.Update
	}
	var probe struct {
		Kind string `json:"sessionUpdate"`
	}
	if json.Unmarshal(data, &probe) == nil && probe.Kind != "" {
		return data
	}
	return nil
}

func parseKiroUsage(result json.RawMessage) *adapter.TokenCounters {
	var payload map[string]json.RawMessage
	if json.Unmarshal(result, &payload) != nil {
		return nil
	}
	for _, key := range []string{"tokenUsage", "usage", "metrics"} {
		if usage := adapter.ParseTokenUsage(payload[key]); usage != nil {
			return usage
		}
	}
	if usage := adapter.ParseTokenUsage(result); usage != nil {
		return usage
	}
	// Follow only protocol metadata containers, never tool output, credit
	// summaries, or context-window percentages (none are token usage).
	for _, key := range []string{"metadata", "update", "_meta", "kiro"} {
		if usage := parseKiroUsage(payload[key]); usage != nil {
			return usage
		}
	}
	return nil
}

// tailBuffer retains only the most recent limit bytes written to it.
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

func resolveKiroCLI() string {
	if v := os.Getenv("KIRO_CLI"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, ".local", "bin", "kiro-cli"),
		"kiro-cli",
		"kiro",
	}
	for _, c := range candidates {
		if path, err := exec.LookPath(c); err == nil {
			return path
		}
	}
	return filepath.Join(home, ".local", "bin", "kiro-cli")
}
