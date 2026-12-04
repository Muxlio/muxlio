// agent-cursor adapter for muxlio.
//
// Reads an adapter.Request from stdin, invokes Cursor's agent CLI in
// stream-json mode, collects declared output files and assistant text, and
// writes an adapter.Response.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"github.com/muxlio/muxlio-adapters/contract"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/muxlio/muxlio-adapters/adapter"
)

func main() {
	if adapter.ReportReleaseVersion(os.Args) {
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--reconcile-accounting" {
		if err := runCursorReconciliation(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	// Probes and pinned-version checks must use the same credential store as
	// execution. This environment belongs only to the adapter subprocess.
	if err := os.Setenv("AGENT_CLI_CREDENTIAL_STORE", "file"); err != nil {
		adapter.Fail("agent-cursor: configuring credential store: %v", err)
	}
	if adapter.ProbeRequested(os.Args) {
		cli, _ := resolveCursorAgent()
		adapter.RunProbe(runnerChecks(cli, "status")...)
		return
	}
	req, err := adapter.ReadRequestWithManifest(manifest)
	if err != nil {
		adapter.Fail("agent-cursor: %v", err)
	}

	model := ""
	var billing cursorBillingConfig
	if req.Params != nil {
		var params struct {
			Model   string              `json:"model"`
			Billing cursorBillingConfig `json:"billing"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			adapter.Fail("agent-cursor: invalid params: %v", err)
		}
		if params.Model != "" {
			model = params.Model
		}
		billing = params.Billing
	}

	cli, err := resolveCursorAgent()
	if err != nil {
		adapter.Fail("agent-cursor: %v", err)
	}
	if err := adapter.CheckRunnerEnvironment(req, cli); err != nil {
		adapter.Fail("agent-cursor: %v", err)
	}
	workDir, err := adapter.WorkingDir(req)
	if err != nil {
		adapter.Fail("agent-cursor: finding working directory: %v", err)
	}

	prompt, err := adapter.ComposePrompt(req)
	if err != nil {
		adapter.Fail("agent-cursor: %v", err)
	}
	var sessionRunnerVersion string
	args, err := adapter.AuthorizeRunner(req, cli, func(p *contract.AuthorizationPolicy, version string) ([]string, error) {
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
		adapter.Fail("agent-cursor: %v", err)
	}
	cmd := exec.Command(cli, args...)
	cmd.Dir = workDir
	var diagnostics adapter.BoundedBuffer
	cmd.Stderr = &diagnostics
	cmd.Env = cursorAgentEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		adapter.Fail("agent-cursor: stdout pipe: %v", err)
	}
	startedAt := time.Now().UTC()
	version := cursorVersion(cli)
	if err := cmd.Start(); err != nil {
		adapter.Fail("agent-cursor: starting agent: %v", err)
	}

	var textChunks adapter.BoundedBuffer
	var streamErr, reportedError string
	completed := false
	usageSequence := 0
	conversationID := ""
	conversationConflict := false
	nativeID := ""
	var sessionErr error
	accountingRecorder := adapter.NewTokenRecorder("cursor-stream")
	if model != "" {
		_ = accountingRecorder.ReportModel(model, "requested", "adapter-params")
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
stream:
	for scanner.Scan() {
		line := scanner.Bytes()
		if strings.TrimSpace(string(line)) == "" {
			continue
		}
		var event map[string]json.RawMessage
		if json.Unmarshal(line, &event) != nil {
			continue
		}
		var eventType string
		if json.Unmarshal(event["type"], &eventType) != nil {
			continue
		}
		switch eventType {
		case "system":
			if id := cursorConversation(event); id != "" {
				sessionErr = adapter.ObserveNativeSessionID(req, &nativeID, id)
				if sessionErr != nil {
					_ = cmd.Process.Kill()
					break stream
				}
				if conversationID != "" && conversationID != id {
					conversationConflict = true
				}
				conversationID = id
			}
			var selected string
			if json.Unmarshal(event["model"], &selected) == nil && selected != "" {
				_ = accountingRecorder.ReportModel(selected, "selected", "cursor-init")
			}
		case "assistant":
			var message struct {
				Model string `json:"model"`
			}
			if json.Unmarshal(event["message"], &message) == nil && message.Model != "" {
				served := message.Model
				_ = accountingRecorder.ReportModel(served, "served", "cursor-assistant")
			}
			for _, text := range assistantText(event["message"]) {
				adapter.CaptureAgentText(&textChunks, text)
			}
		case "text":
			var data struct {
				Content string `json:"content"`
			}
			_ = json.Unmarshal(event["data"], &data)
			if data.Content != "" {
				adapter.CaptureAgentText(&textChunks, data.Content)
			}
		case "usage":
			if reported := parseCursorTokenUsage(event["usage"]); reported != nil {
				usageSequence++
				if err := accountingRecorder.Delta(fmt.Sprintf("usage-%d", usageSequence), reported); err != nil {
					adapter.AppendLogChunk("stderr", "accounting-observation-rejected")
				}
			}
		case "result":
			completed = true
			if reported := parseCursorTokenUsage(event["usage"]); reported != nil {
				if err := accountingRecorder.Replace(reported); err != nil {
					adapter.AppendLogChunk("stderr", "accounting-observation-rejected")
				}
			}
			if textChunks.Len() == 0 {
				for _, text := range resultText(event) {
					adapter.CaptureAgentText(&textChunks, text)
				}
			}
			if msg := resultError(event); msg != "" {
				streamErr = msg
			}
		case "error":
			if msg := resultError(event); msg != "" {
				reportedError = msg
			} else if json.Unmarshal(event["message"], &msg) == nil && msg != "" {
				reportedError = msg
			}
		case "completion", "done":
			completed = true
		}
	}
	readErr := scanner.Err()
	if readErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	finishedAt := time.Now().UTC()
	freshConversation := req.Session == nil || req.Session.Mode == "create"
	session := contract.AccountingSession{ID: conversationID, Provider: "cursor", Source: "cursor-init", Version: version, StartedAt: startedAt.Format(time.RFC3339Nano), FinishedAt: finishedAt.Format(time.RFC3339Nano), Principal: billing.principal(), Isolated: freshConversation && !conversationConflict}
	costKey := contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "provider-metered"}
	if conversationID != "" && !conversationConflict {
		if err := accountingRecorder.ReportSession(session); err != nil {
			_ = accountingRecorder.SetCoverage(costKey, "unknown", "conversation-identity-invalid")
		} else {
			// Conversation-level totals cannot be attributed to a resumed turn.
			if freshConversation {
				recoverCursorCosts(accountingRecorder, billing, session)
			} else {
				_ = accountingRecorder.SetCoverage(costKey, "unknown", "conversation-cost-not-turn-scoped")
			}
		}
	} else {
		_ = accountingRecorder.SetCoverage(costKey, "unknown", "conversation-identity-unavailable")
	}
	finalAccounting := accountingRecorder.Finish()
	adapter.AppendLogChunk("stderr", diagnostics.String())
	if streamErr == "" && (!completed || waitErr != nil) {
		streamErr = reportedError
	}
	fail := func(format string, args ...any) {
		reason := fmt.Sprintf(format, args...)
		message := adapter.RunnerFailure(reason, diagnostics.String(), "agent login")
		resp := adapter.Response{Error: message, Logs: diagnostics.String(), Accounting: finalAccounting}
		resp.Availability = adapter.ClassifyAuthenticationFailure(streamErr, diagnostics.String())
		_ = adapter.WriteResponse(resp)
	}
	if sessionErr != nil {
		fail("agent-cursor: %v", sessionErr)
		return
	}
	if readErr != nil {
		fail("agent-cursor: reading stream: %v", readErr)
		return
	}
	if streamErr != "" {
		fail("agent-cursor: %s", streamErr)
		return
	}
	if !completed {
		fail("agent-cursor: stream ended without a completion event")
		return
	}
	if waitErr != nil {
		fail("agent-cursor: agent exited with error: %v", waitErr)
		return
	}

	handle, err := adapter.NativeSessionResult(req, sessionRunnerVersion, nativeID)
	if err != nil {
		fail("agent-cursor: %v", err)
		return
	}

	// Collect declared outputs. Scalar ports (no file path) are returned as
	// parsed JSON values; file-artifact ports as {mime, path, data} maps.
	outputs, missing, outputErrors := adapter.CollectOutputs(req)
	outputs["_text"] = map[string]any{"mime": "text/plain", "data": textChunks.String()}
	errMsg := ""
	if len(missing) > 0 {
		errMsg = fmt.Sprintf("agent-cursor did not write expected output files: %s", strings.Join(missing, ", "))
	}
	_ = adapter.WriteResponse(adapter.Response{Outputs: outputs, OutputErrors: outputErrors, Error: errMsg, Logs: diagnostics.String(), Accounting: finalAccounting, Session: handle, TurnCompleted: handle != nil})
}

func assistantText(raw json.RawMessage) []string {
	var message struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &message) != nil {
		return nil
	}
	var direct string
	if json.Unmarshal(message.Content, &direct) == nil {
		if direct != "" {
			return []string{direct}
		}
		return nil
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(message.Content, &blocks) != nil {
		return nil
	}
	var chunks []string
	for _, block := range blocks {
		if block.Type == "text" && block.Text != "" {
			chunks = append(chunks, block.Text)
		}
	}
	return chunks
}

func resultText(event map[string]json.RawMessage) []string {
	for _, key := range []string{"result", "text", "content"} {
		var s string
		if json.Unmarshal(event[key], &s) == nil && s != "" {
			return []string{s}
		}
	}
	if msg, ok := event["message"]; ok {
		return assistantText(msg)
	}
	return nil
}

func subtypeIndicatesError(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	switch lower {
	case "", "success", "no_error":
		return false
	case "error":
		return true
	}
	return strings.HasPrefix(lower, "error_")
}

func resultError(event map[string]json.RawMessage) string {
	for _, key := range []string{"error", "subtype"} {
		raw := event[key]
		var value string
		if len(raw) != 0 && string(raw) != "null" {
			if json.Unmarshal(raw, &value) != nil {
				value = strings.TrimSpace(string(raw))
			}
			if value == "" {
				continue
			}
			if key == "subtype" && !subtypeIndicatesError(value) {
				continue
			}
			return value
		}
	}
	var failed bool
	if json.Unmarshal(event["is_error"], &failed) == nil && failed {
		return "Cursor reported a terminal error"
	}
	return ""
}

func cursorAgentEnv() []string {
	env := adapter.CleanEnvForChild()
	// Billing lookup credentials belong only to this adapter, never the agent.
	filtered := env[:0]
	for _, value := range env {
		if !strings.HasPrefix(value, "CURSOR_ADMIN_API_KEY=") {
			filtered = append(filtered, value)
		}
	}
	env = filtered
	// Force on-disk credential storage so the Cursor agent CLI does not attempt
	// to unlock the macOS keychain in headless environments (SSH, launchd).
	return upsertEnvVar(env, "AGENT_CLI_CREDENTIAL_STORE", "file")
}

func upsertEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			out = append(out, prefix+value)
			replaced = true
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

func resolveCursorAgent() (string, error) {
	if path := os.Getenv("CURSOR_AGENT"); path != "" {
		return path, nil
	}
	path, err := exec.LookPath("agent")
	if err != nil {
		return "", fmt.Errorf("could not find Cursor agent executable (set CURSOR_AGENT or add agent to PATH): %w", err)
	}
	return path, nil
}
