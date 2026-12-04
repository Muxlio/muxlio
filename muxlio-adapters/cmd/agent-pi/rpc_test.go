package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
)

const promptReply = `{"type":"response","id":"muxlio-prompt","command":"prompt","success":true,"data":{"disposition":"started"}}`
const start = `{"type":"agent_start"}`
const settled = `{"type":"agent_settled"}`
const complete = `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"OK"}]}],"willRetry":false}`
const accountedMessage = `{"type":"message_end","message":{"role":"assistant","provider":"fixture","responseId":"one","stopReason":"stop","content":[],"usage":{"input":3,"output":2,"cacheRead":1,"cacheWrite":0,"totalTokens":6}}}`

func TestRPCSubprocessProtocol(t *testing.T) {
	cases := []struct {
		mode, wantText, wantError string
	}{
		{"recovery", "Recovered\u2028OK", ""},
		{"intermediate-retry", "OK", ""},
		{"late-acceptance", "OK", ""},
		{"rejected", "", "rejected the prompt"},
		{"handled", "", "did not start a run"},
		{"missing-settlement", "", "without an accepted and settled prompt"},
		{"missing-acceptance", "", "without an accepted and settled prompt"},
		{"failed", "", "stop reason: error"},
		{"truncated", "", "stop reason: length"},
		{"invalid-id", "", "unexpected or duplicate"},
		{"duplicate", "", "unexpected or duplicate"},
		{"wrong-command", "", "unexpected or duplicate"},
		{"out-of-order", "", "out-of-order"},
		{"second-run", "", "out-of-order Pi agent_start"},
		{"unsolicited-state", "", "unexpected or duplicate"},
		{"tool-out-of-order", "", "unexpected Pi tool call ID"},
		{"malformed", "", "malformed Pi RPC frame"},
		{"oversized", "", "exceeds 4 MiB"},
		{"unterminated", "", "missing its newline"},
		{"unclean-exit", "", "exited unsuccessfully"},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			cmd := fixtureCommand(t, tc.mode)
			result := runPiRPC(ctx, cmd, "synthetic prompt", nil, nil)
			if result.err != nil {
				if tc.wantError == "" || !strings.Contains(result.err.Error(), tc.wantError) {
					t.Fatalf("unexpected RPC failure: %v\n%s", result.err, result.diagnostics)
				}
			} else if tc.wantError != "" || tc.wantText != result.text {
				t.Fatalf("result = %+v, want text %q or error %q", result, tc.wantText, tc.wantError)
			}
			if cmd.ProcessState == nil {
				t.Fatal("Pi child was not reaped")
			}
			if strings.Contains(result.diagnostics, "PRIVATE_") || len(result.diagnostics) > diagnosticLimit {
				t.Fatalf("unsafe diagnostics: %q", result.diagnostics)
			}
			if tc.mode == "recovery" && (result.firstOutputAt == nil || !strings.Contains(result.diagnostics, "stderr (content omitted)")) {
				t.Fatalf("missing progress timestamp or stderr summary: %+v", result)
			}
		})
	}
}

func TestRPCSubprocessInterruption(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout", "blocked-stdin", "unresponsive-abort", "hung-after-settlement"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "timeout" {
				ctx, cancel = context.WithTimeout(t.Context(), time.Second)
				defer cancel()
			}
			cmd := fixtureCommand(t, mode)
			ready := filepath.Join(cmd.Dir, "ready")
			if mode == "cancel" || mode == "unresponsive-abort" {
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(ready); err == nil {
							cancel()
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}
			if mode == "blocked-stdin" {
				ctx, cancel = context.WithTimeout(t.Context(), 150*time.Millisecond)
				defer cancel()
			}
			prompt := "synthetic prompt"
			if mode == "blocked-stdin" {
				prompt = strings.Repeat("x", 2<<20)
			}
			started := time.Now()
			usage := newPiAccounting("1.0.0", piParams{})
			result := runPiRPC(ctx, cmd, prompt, nil, usage)
			if result.err == nil || time.Since(started) > 3*time.Second || cmd.ProcessState == nil {
				t.Fatalf("interrupted child was not promptly reaped: %+v", result)
			}
			if mode == "hung-after-settlement" {
				if !strings.Contains(result.err.Error(), "shutdown timed out") {
					t.Fatal(result.err)
				}
			} else if !errors.Is(result.err, ctx.Err()) || ctx.Err() == nil {
				t.Fatalf("interrupted child returned %v", result.err)
			}
			if mode == "cancel" || mode == "timeout" {
				raw, err := os.ReadFile(filepath.Join(cmd.Dir, "abort"))
				if err != nil || string(raw) != abortID || !strings.Contains(result.diagnostics, "acknowledged abort") {
					t.Fatalf("abort was not observed and correlated: %s %v (%s)", raw, err, result.diagnostics)
				}
			}
			if mode == "unresponsive-abort" {
				checkPiTotal(t, usage.finish(), "6")
			}
		})
	}
}

const missingFixtureCredentials = "No API key found for fixture.\n\nUse /login to log into a provider via OAuth or API key. See:\n  /pi/docs/providers.md\n  /pi/docs/models.md"

func TestRPCFailureAvailability(t *testing.T) {
	for _, mode := range []string{"pi-no-credentials", "network-rejection", "missing-model", "quota-rejection", "untrusted-diagnostics"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			usage := newPiAccounting(supportedVersion, piParams{})
			result := runPiRPC(ctx, fixtureCommand(t, mode), "fixture prompt", nil, usage)
			if result.err == nil || result.completed {
				t.Fatalf("expected ordinary unsuccessful turn: %+v", result)
			}
			if mode == "pi-no-credentials" {
				if result.availability == nil || result.availability.Reason != contract.AvailabilityAuthenticationFailed ||
					result.availability.RetryAt != nil || strings.Contains(result.availability.Message, "/pi/docs") {
					t.Fatalf("qualified authentication evidence: %+v", result)
				}
			} else if result.availability != nil {
				t.Fatalf("unsupported availability classification: %+v", result.availability)
			}
			if mode == "untrusted-diagnostics" {
				checkPiTotal(t, usage.finish(), "6")
				if result.observedSessionID != "fixture-session" {
					t.Fatal("lost observed session identity")
				}
			}
		})
	}
}

func TestRPCAccountingFallback(t *testing.T) {
	for _, tc := range []struct {
		mode, total string
		failed      bool
	}{
		{mode: "late-acceptance", total: "135"},
		{mode: "fractional-context", total: "135"},
		{mode: "missing-baseline"},
		{mode: "missing-final", total: "6"},
		{mode: "changed-session", total: "6"},
		{mode: "intermediate-retry", total: "12"},
		{mode: "failed-zero", failed: true},
		{mode: "failed-partial", total: "6", failed: true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			usage := newPiAccounting("1.0.0", piParams{})
			result := runPiRPC(ctx, fixtureCommand(t, tc.mode), "synthetic prompt", nil, usage)
			if (result.err != nil) != tc.failed {
				t.Fatalf("unexpected RPC result: %+v", result)
			}
			checkPiTotal(t, usage.finish(), tc.total)
		})
	}
}

func fixtureCommand(t *testing.T, mode string) *exec.Cmd {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := filepath.Abs("testdata/pi-1.0.0-recovery.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "-test.run=^TestPiFixtureProcess$", "--", mode, fixture)
	cmd.Dir = t.TempDir()
	return cmd
}

func TestPiFixtureProcess(t *testing.T) {
	if len(os.Args) < 5 || os.Args[2] != "--" {
		return
	}
	mode, fixture := os.Args[3], os.Args[4]
	if mode == "blocked-stdin" {
		time.Sleep(time.Minute)
		os.Exit(2)
	}
	input := bufio.NewReader(os.Stdin)
	read := func() rpcCommand {
		var command rpcCommand
		line, err := input.ReadBytes('\n')
		if err != nil || json.Unmarshal(line, &command) != nil {
			os.Exit(3)
		}
		return command
	}
	write := func(lines ...string) {
		for _, line := range lines {
			fmt.Fprintln(os.Stdout, line)
		}
	}
	state := read()
	if state.ID != stateID || state.Type != "get_state" {
		os.Exit(4)
	}
	write(`{"type":"response","id":"muxlio-state","command":"get_state","success":true,"data":{"model":{"provider":"fixture","id":"fixture-model","name":"Fixture Label"},"sessionId":"fixture-session"}}`)
	baseline := read()
	if baseline.ID != baselineStatsID || baseline.Type != "get_session_stats" {
		os.Exit(4)
	}
	if mode == "missing-baseline" {
		write(`{"type":"response","id":"muxlio-baseline-stats","command":"get_session_stats","data":[]}`)
	} else {
		write(`{"type":"response","id":"muxlio-baseline-stats","command":"get_session_stats","success":true,"data":{"sessionId":"fixture-session","tokens":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}}}`)
	}
	prompt := read()
	if prompt.ID != promptID || prompt.Type != "prompt" || prompt.Message == nil {
		os.Exit(4)
	}
	switch mode {
	case "recovery", "adapter", "worker":
		if mode == "adapter" {
			checkAdapterFixture(*prompt.Message)
		}
		if mode == "worker" {
			_, output, found := strings.Cut(*prompt.Message, "\n  port \"result\" → ")
			path, _, separated := strings.Cut(output, "  (mime: text/plain)")
			if !found || !separated || !filepath.IsAbs(path) || filepath.Base(path) != "result.txt" ||
				os.WriteFile(path, []byte("fixture-result"), 0o600) != nil {
				os.Exit(5)
			}
		}
		f, err := os.Open(fixture)
		if err != nil {
			os.Exit(5)
		}
		_, _ = io.Copy(os.Stdout, f)
		_ = f.Close()
		fmt.Fprintln(os.Stderr, strings.Repeat("x", 12000)+"PRIVATE_STDERR_SECRET")
	case "intermediate-retry":
		write(promptReply, start,
			strings.Replace(accountedMessage, `"stop"`, `"error"`, 1),
			`{"type":"agent_end","messages":[],"willRetry":true}`,
			start, strings.Replace(accountedMessage, `"one"`, `"two"`, 1), complete, settled)
	case "late-acceptance":
		write(start, complete, settled, promptReply)
	case "persistent-no-final":
		write(promptReply, start, complete, settled)
		os.Exit(0)
	case "persistent-dropped-final", "persistent-busy-final":
		write(promptReply, start, complete, settled)
	case "missing-baseline", "fractional-context":
		write(promptReply, start, complete, settled)
	case "second-run":
		write(promptReply, start, complete, start, complete, settled)
	case "unsolicited-state":
		write(strings.Replace(`{"type":"response","id":"muxlio-state","command":"get_state","success":true,"data":{"sessionId":"fixture-session"}}`,
			stateID, finalStateID, 1), promptReply, start, complete, settled)
	case "changed-session", "missing-final":
		write(promptReply, start, accountedMessage, accountedMessage, complete, settled)
	case "failed-partial", "failed-zero":
		write(promptReply, start)
		if mode == "failed-partial" {
			write(accountedMessage)
		}
		write(strings.Replace(complete, `"stop"`, `"error"`, 1), settled)
	case "pi-no-credentials", "network-rejection", "missing-model", "quota-rejection":
		diagnostics := map[string]string{
			"pi-no-credentials": missingFixtureCredentials,
			"network-rejection": `Authentication failed for "fixture". Credentials may have expired or network is unavailable.`,
			"missing-model":     "No model selected.",
			"quota-rejection":   "HTTP 429: quota exhausted",
		}
		diagnostic, _ := json.Marshal(diagnostics[mode])
		write(fmt.Sprintf(`{"type":"response","id":"muxlio-prompt","command":"prompt","success":false,"error":%s}`, diagnostic))
	case "untrusted-diagnostics":
		diagnostic, _ := json.Marshal(missingFixtureCredentials)
		fmt.Fprintln(os.Stderr, missingFixtureCredentials)
		write(promptReply, start, accountedMessage,
			`{"type":"tool_execution_start","toolCallId":"tool"}`,
			fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":"tool","isError":true,"result":{"text":%s}}`, diagnostic),
			fmt.Sprintf(`{"type":"agent_end","messages":[{"role":"assistant","stopReason":"error","errorMessage":%s,"content":[{"type":"text","text":"429 quota exhausted"}]}],"willRetry":false}`, diagnostic), settled)

	case "rejected":
		write(`{"type":"response","id":"muxlio-prompt","command":"prompt","success":false,"error":"PRIVATE_REJECTION"}`)
	case "handled":
		write(strings.Replace(promptReply, "started", "handled", 1))
	case "missing-settlement":
		write(promptReply, start, complete, `{"type":"completed"}`)
		os.Exit(0)
	case "missing-acceptance":
		write(start, complete, settled)
		os.Exit(0)
	case "failed", "truncated":
		reason := "error"
		if mode == "truncated" {
			reason = "length"
		}
		write(promptReply, start, strings.Replace(complete, `"stop"`, fmt.Sprintf("%q", reason), 1), settled)
	case "invalid-id":
		write(strings.Replace(promptReply, promptID, "another-id", 1))
	case "duplicate":
		write(promptReply, start, complete, settled, promptReply)
	case "wrong-command":
		write(strings.Replace(promptReply, `"command":"prompt"`, `"command":"abort"`, 1))
	case "out-of-order":
		write(promptReply, settled, start, complete)
	case "tool-out-of-order":
		write(promptReply, start, `{"type":"tool_execution_end","toolCallId":"missing"}`)
	case "malformed":
		write("{PRIVATE_MALFORMED")
	case "oversized":
		_, _ = io.WriteString(os.Stdout, strings.Repeat("x", maxFrameBytes))
	case "unterminated":
		_, _ = io.WriteString(os.Stdout, promptReply)
		os.Exit(0)
	case "unclean-exit":
		write(promptReply, start, complete, settled)
		os.Exit(6)
	case "cancel", "timeout", "unresponsive-abort":
		write(promptReply, start)
		if mode == "unresponsive-abort" {
			write(accountedMessage)
		}
		_ = os.WriteFile("ready", nil, 0o600)
		if mode == "unresponsive-abort" {
			time.Sleep(time.Minute)
			os.Exit(7)
		}
		abort := read()
		if abort.Type != "abort" || abort.ID != abortID {
			os.Exit(8)
		}
		_ = os.WriteFile("abort", []byte(abort.ID), 0o600)
		write(`{"type":"response","id":"muxlio-abort","command":"abort","success":true}`)
	case "hung-after-settlement":
		write(promptReply, start, complete, settled)
		for {
			var command rpcCommand
			line, err := input.ReadBytes('\n')
			if err != nil {
				break
			}
			if json.Unmarshal(line, &command) != nil {
				continue
			}
			if command.Type == "get_session_stats" {
				write(fmt.Sprintf(`{"type":"response","id":%q,"command":"get_session_stats","success":true,"data":{"tokens":{"input":1,"output":1,"total":2}}}`, command.ID))
				time.Sleep(time.Minute)
				os.Exit(9)
			}
		}
		time.Sleep(time.Minute)
		os.Exit(9)
	default:
		os.Exit(10)
	}
	for {
		var command rpcCommand
		line, err := input.ReadBytes('\n')
		if err != nil {
			break
		}
		if json.Unmarshal(line, &command) != nil {
			continue
		}
		switch command.Type {
		case "get_session_stats":
			switch mode {
			case "missing-final":
				continue
			case "fractional-context":
				write(`{"type":"response","id":"muxlio-final-stats","command":"get_session_stats","success":true,"data":{"sessionId":"fixture-session","tokens":{"input":100,"output":20,"cacheRead":10,"cacheWrite":5,"total":135},"contextUsage":{"percent":12.5}}}`)
			case "intermediate-retry":
				write(`{"type":"response","id":"muxlio-final-stats","command":"get_session_stats","success":true,"data":{"sessionId":"fixture-session","tokens":{"input":6,"output":4,"cacheRead":2,"cacheWrite":0,"total":12}}}`)
			case "changed-session":
				write(`{"type":"response","id":"muxlio-final-stats","command":"get_session_stats","success":true,"data":{"sessionId":"fork","tokens":{"input":100,"output":20,"cacheRead":10,"cacheWrite":5,"total":135}}}`)
			case "failed-partial", "untrusted-diagnostics":
				write(`{"type":"response","id":"muxlio-final-stats","command":"get_session_stats","success":false}`)
			case "failed-zero":
				write(`{"type":"response","id":"muxlio-final-stats","command":"get_session_stats","success":true,"data":{"sessionId":"fixture-session","tokens":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}}}`)
			default:
				write(fmt.Sprintf(`{"type":"response","id":%q,"command":"get_session_stats","success":true,"data":{"sessionId":"fixture-session","tokens":{"input":100,"output":20,"cacheRead":10,"cacheWrite":5,"total":135},"cost":0.12}}`, command.ID))
			}
		case "get_state":
			if command.ID == finalStateID {
				if mode == "persistent-dropped-final" {
					os.Exit(0)
				}
				if mode == "persistent-busy-final" {
					write(`{"type":"response","id":"muxlio-final-state","command":"get_state","success":true,"data":{"sessionId":"fixture-session","pendingMessageCount":1}}`)
					continue
				}
				write(`{"type":"response","id":"muxlio-final-state","command":"get_state","success":true,"data":{"model":{"provider":"fixture","id":"fixture-model"}}}`)
			}
		case "abort":
			if command.ID == abortID {
				write(`{"type":"response","id":"muxlio-abort","command":"abort","success":true}`)
			}
		}
	}
	os.Exit(0)
}

func checkAdapterFixture(prompt string) {
	if os.Getenv("MUXLIO_LOG_FD") != "" || !strings.Contains(prompt, shellPrompt) ||
		!strings.Contains(prompt, "fixture input") {
		os.Exit(11)
	}
	wd, err := os.Getwd()
	if err != nil || filepath.Base(wd) != "authorized-workspace" {
		os.Exit(12)
	}
	if err := os.WriteFile(os.Getenv("PI_FIXTURE_ARTIFACT"), []byte("declared artifact"), 0o600); err != nil {
		os.Exit(13)
	}
}

func TestRPCPersistentFinalState(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{"persistent-no-final", "without a final session state"},
		{"persistent-dropped-final", "without a final session state"},
		{"persistent-busy-final", "Pi reported a busy session"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			session := &piSessionContext{allocSessionID: "fixture-session", sessionsDir: t.TempDir()}
			result := runPiRPC(ctx, fixtureCommand(t, tc.mode), "fixture prompt", session, nil)
			if result.err == nil || !strings.Contains(result.err.Error(), tc.want) || result.completed || result.text != "" {
				t.Fatalf("expected error containing %q and no completion, got error %v, text %q, completed=%t\n%s",
					tc.want, result.err, result.text, result.completed, result.diagnostics)
			}
		})
	}
}
