// agent-codex adapter for muxlio.
//
// Reads an adapter.Request from stdin, builds a prompt from the task and
// inputs, runs `codex exec --json` (ephemeral for one-shot requests or native
// persistent thread create/resume for persistent session requests) with operator
// authorization, parses the JSONL event stream, collects declared output files
// from workDir, and writes an adapter.Response to stdout.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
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
		adapter.RunProbe(runnerChecks("codex", "login", "status")...)
		return
	}
	req, err := adapter.ReadRequestWithManifest(manifest)
	if err != nil {
		adapter.Fail("agent-codex: %v", err)
	}
	if err := adapter.CheckRunnerEnvironment(req, "codex"); err != nil {
		adapter.Fail("agent-codex: %v", err)
	}

	prompt, err := adapter.ComposePrompt(req)
	if err != nil {
		adapter.Fail("agent-codex: %v", err)
	}
	var params struct {
		Model string `json:"model"`
	}
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			adapter.Fail("agent-codex: invalid params: %v", err)
		}
	}

	// Run codex in the per-step workspace when one is supplied, otherwise the
	// authorized workspace. Attempt snapshots deliberately omit Git metadata.
	workDir, err := adapter.WorkingDir(req)
	if err != nil {
		adapter.Fail("agent-codex: finding working directory: %v", err)
	}

	var observedVersion string
	args, err := adapter.AuthorizeRunner(req, "codex", func(p *contract.AuthorizationPolicy, version string) ([]string, error) {
		observedVersion = version
		return sessionInvocationArgs(p, version, params.Model, req.WorkDir, prompt, req.Session)
	})
	if err != nil {
		adapter.Fail("agent-codex: %v", err)
	}
	runnerVersion := observedVersion
	if runnerVersion == "" {
		runnerVersion = adapter.CommandCheck(contract.ProbeVersion, "codex", "--version").Version
	}
	sessionCtx, err := prepareCodexSession(req, workDir, runnerVersion)
	if err != nil {
		adapter.Fail("agent-codex: %v", err)
	}

	cmd := exec.Command("codex", args...)
	cmd.Dir = workDir
	cmd.Env = adapter.CleanEnvForChild()

	stderr := &tailBuffer{limit: 8 * 1024}
	cmd.Stderr = stderr

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		adapter.Fail("agent-codex: stdout pipe: %v", err)
	}

	if err := cmd.Start(); err != nil {
		adapter.Fail("agent-codex: starting codex: %v", err)
	}

	// Parse the newline-delimited JSONL event stream emitted by `codex exec --json`.
	var assistant codexAgentText
	var runErr string
	var completed bool
	var observedThreadID string
	var firstOutputAt *time.Time
	var lastRawUsage json.RawMessage
	var lastCumulative bool
	markFirstOutput := func() {
		if firstOutputAt == nil {
			now := time.Now().UTC()
			firstOutputAt = &now
		}
	}

	recorder := accounting.NewRecorder()
	if params.Model != "" {
		_ = recorder.ReportModel(contract.AccountingModel{ID: params.Model, Role: "requested", Source: "adapter-params"})
	}
	publisher := adapter.NewAccountingPublisher()
	_ = recorder.SetCoverage(contract.AccountingKey{Kind: "tokens"}, "unknown", "no-confirmed-report")
	_ = recorder.SetCoverage(contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "api-equivalent"}, "unknown", "served-model-and-tariff-unverified")
	stdoutTail := &tailBuffer{limit: 32 * 1024}

	accountingScope := "ephemeral-thread"
	if req.Session != nil {
		accountingScope = "session-turn"
	}

	var quota *contract.Availability
	stdout := bufio.NewReaderSize(stdoutPipe, 64*1024)
	for {
		raw, readErr := readCodexLine(stdout, 1024*1024)
		if len(raw) == 0 {
			if readErr == io.EOF {
				break
			}
			if errors.Is(readErr, errCodexLineTooLong) {
				adapter.AppendLogChunk("stderr", "skipped a codex stdout event larger than 1 MiB")
				continue
			}
			if readErr != nil {
				runErr = appendFailure(runErr, fmt.Sprintf("reading codex stdout: %v", readErr))
				_ = cmd.Process.Kill()
				break
			}
			continue
		}
		line := string(raw)
		_, _ = stdoutTail.Write([]byte(line + "\n"))
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev map[string]json.RawMessage
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		typeRaw, ok := ev["type"]
		if !ok {
			continue
		}
		var evType string
		_ = json.Unmarshal(typeRaw, &evType)

		switch evType {
		case "thread.started":
			rawThread, hasField := ev["thread_id"]
			var threadID string
			if !hasField || json.Unmarshal(rawThread, &threadID) != nil || strings.TrimSpace(threadID) == "" {
				if req.Session != nil {
					runErr = appendFailure(runErr, "malformed codex thread.started event: missing thread_id")
				}
				break
			}
			if observedThreadID != "" && observedThreadID != threadID {
				runErr = appendFailure(runErr, fmt.Sprintf("conflicting codex thread.started IDs (%q vs %q)", observedThreadID, threadID))
				break
			}
			observedThreadID = threadID
			_ = recorder.ReportSession(contract.AccountingSession{
				ID:       threadID,
				Provider: "openai",
				Source:   "codex-exec-thread",
				Version:  runnerVersion,
				Isolated: req.Session == nil,
			})
		case "item.started", "item.updated":
			markFirstOutput()
		case "item.completed":
			markFirstOutput()
			var item struct {
				Type  string `json:"type"`
				Text  string `json:"text"`
				Phase string `json:"phase"`
			}
			if raw, ok := ev["item"]; ok {
				_ = json.Unmarshal(raw, &item)
			}
			if item.Type == "agent_message" {
				assistant.observe(item.Phase, item.Text)
			}
		case "turn.completed":
			completed = true
			cumulative := isUsageMarkedCumulative(ev)
			lastRawUsage = ev["usage"]
			lastCumulative = cumulative
			reported, decodeErr := resolveCodexTurnTokens(sessionCtx, req, ev["usage"], cumulative)
			if decodeErr != nil {
				adapter.AppendLogChunk("stderr", "accounting-observation-rejected")
			} else if reported != nil {
				part := accounting.Part{Scope: accountingScope, Entry: contract.AccountingEntry{ID: "thread", Tokens: reported}}
				if err := recorder.ObserveCumulative(part); err != nil {
					adapter.AppendLogChunk("stderr", "accounting-observation-rejected: confirmed progress remains partial")
				} else {
					_ = recorder.SetCoverage(contract.AccountingKey{Kind: "tokens"}, "partial", "source-coverage-unverified")
					if snapshot, err := recorder.Snapshot(); err == nil {
						_ = publisher.Publish(*snapshot, true)
					}
				}
			}
		case "turn.failed":
			var errObj struct {
				Message string `json:"message"`
			}
			if raw, ok := ev["error"]; ok {
				_ = json.Unmarshal(raw, &errObj)
			}
			if errObj.Message != "" {
				if report := codexQuotaAvailability(errObj.Message); report != nil {
					quota = report
				}
				runErr = appendFailure(runErr, errObj.Message)
			} else {
				runErr = appendFailure(runErr, "codex turn failed")
			}
		case "error":
			var msg string
			_ = json.Unmarshal(ev["message"], &msg)
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(msg)), "reconnecting") {
				continue
			}
			if msg != "" {
				if report := codexQuotaAvailability(msg); report != nil {
					quota = report
				}
				runErr = appendFailure(runErr, msg)
			} else {
				runErr = appendFailure(runErr, "codex stream error")
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			runErr = appendFailure(runErr, fmt.Sprintf("reading codex stdout: %v", readErr))
			_ = cmd.Process.Kill()
			break
		}
	}

	if err := cmd.Wait(); err != nil {
		runErr = appendFailure(runErr, fmt.Sprintf("codex exited with error: %v", err))
	}
	adapter.AppendLogChunk("stderr", stderr.String())
	if !completed {
		runErr = appendFailure(runErr, "stream ended without a completion event")
	}

	sessionHandle, sessionErr := finalizeCodexSession(sessionCtx, req, observedThreadID, completed, runErr, lastRawUsage, lastCumulative)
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
			runErr = adapter.RunnerFailure(runErr, stderr.String(), "codex login")
		}
		runErr = appendFailure(runErr, "stdout tail: "+stdoutTail.String())
		if availability != nil {
			adapter.FailWithAvailability(finalAccounting, availability, "agent-codex: %s", withStderr(runErr, stderr.String()))
		}
		adapter.FailWithAccounting(finalAccounting, "agent-codex: %s", withStderr(runErr, stderr.String()))
	}

	// Provider turn is confirmed completed. Even if declared output files are
	// missing or invalid, preserve TurnCompleted + Session so F04 commits the
	// advanced native conversation handle while failing output validation.
	outputs, missing, outputErrors := adapter.CollectOutputs(req)
	outputs["_text"] = map[string]any{"mime": "text/plain", "data": assistant.result()}

	errMsg := ""
	if len(missing) > 0 {
		errMsg = fmt.Sprintf("codex did not write expected output files: %s", strings.Join(missing, ", "))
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

// codexAgentText tracks assistant messages from the Codex JSONL stream.
// Prefer final_answer; otherwise the last non-empty message with no phase.
// Empty agent_message items are ignored so a trailing blank does not erase the answer.
type codexAgentText struct {
	finalAnswer string
	hasFinal    bool
	lastNoPhase string
}

func (s *codexAgentText) observe(phase, text string) {
	if text == "" {
		return
	}
	adapter.AppendStreamText(text)
	switch phase {
	case "commentary":
		// Commentary is useful live progress, but is not the turn answer.
	case "final_answer":
		s.finalAnswer = text
		s.hasFinal = true
	case "":
		s.lastNoPhase = text
	}
}

func (s *codexAgentText) result() string {
	if s.hasFinal {
		return s.finalAnswer
	}
	return s.lastNoPhase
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

var errCodexLineTooLong = errors.New("codex stdout line exceeds limit")

// readCodexLine returns one JSONL line. An oversized event is discarded through
// the next newline so a later turn.completed usage record can still be parsed.
func readCodexLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) > max {
			if err == bufio.ErrBufferFull {
				for {
					_, err = r.ReadSlice('\n')
					if err == bufio.ErrBufferFull {
						continue
					}
					break
				}
			}
			if err != nil && err != io.EOF {
				return nil, err
			}
			return nil, errCodexLineTooLong
		}
		buf = append(buf, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			if len(buf) == 0 {
				return nil, io.EOF
			}
			return bytes.TrimRight(buf, "\r\n"), io.EOF
		}
		if err != nil {
			return nil, err
		}
		return bytes.TrimRight(buf, "\r\n"), nil
	}
}
