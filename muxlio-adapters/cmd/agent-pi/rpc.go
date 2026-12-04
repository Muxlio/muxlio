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
	"strings"
	"time"
	"unicode/utf8"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

const (
	promptID        = "muxlio-prompt"
	stateID         = "muxlio-state"
	finalStateID    = "muxlio-final-state"
	baselineStatsID = "muxlio-baseline-stats"
	finalStatsID    = "muxlio-final-stats"
	abortID         = "muxlio-abort"
	maxFrameBytes   = 4 << 20
	statsWait       = time.Second
	shutdownGrace   = 250 * time.Millisecond
	diagnosticLimit = 4096
)

type rpcCommand struct {
	ID      string  `json:"id"`
	Type    string  `json:"type"`
	Message *string `json:"message,omitempty"`
}

type rpcRecord struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Command string `json:"command"`
	Success *bool  `json:"success"`
	Error   string `json:"error"`
	Data    struct {
		Disposition string `json:"disposition"`
		Model       *struct {
			Provider string `json:"provider"`
			ID       string `json:"id"`
			Name     string `json:"name"`
		} `json:"model"`
		SessionFile  string `json:"sessionFile"`
		SessionID    string `json:"sessionId"`
		IsStreaming  bool   `json:"isStreaming"`
		IsCompacting bool   `json:"isCompacting"`
		Pending      int    `json:"pendingMessageCount"`
	} `json:"data"`
	Result           json.RawMessage `json:"result"`
	ParentToolCallID string          `json:"parentToolCallId"`
	ToolCallID       string          `json:"toolCallId"`
	IsError          bool            `json:"isError"`
	Method           string          `json:"method"`
	WillRetry        *bool           `json:"willRetry"`
	Message          rpcMessage      `json:"message"`
	Messages         []rpcMessage    `json:"messages"`
	Update           struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	} `json:"assistantMessageEvent"`
}

type rpcMessage struct {
	Role          string          `json:"role"`
	StopReason    string          `json:"stopReason"`
	Error         string          `json:"errorMessage"`
	Provider      string          `json:"provider"`
	Model         string          `json:"model"`
	ResponseModel string          `json:"responseModel"`
	ResponseID    string          `json:"responseId"`
	ToolCallID    string          `json:"toolCallId"`
	Timestamp     int64           `json:"timestamp"`
	Usage         json.RawMessage `json:"usage"`
	Content       json.RawMessage `json:"content"`
}

func (m rpcMessage) text() (string, error) {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if len(m.Content) == 0 || json.Unmarshal(m.Content, &blocks) != nil || blocks == nil {
		return "", errors.New("invalid Pi assistant content")
	}
	var text strings.Builder
	for _, block := range blocks {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	return text.String(), nil
}

type rpcRun struct {
	accepted, active, ended, settled, retry bool
	abortSent, abortReplied, abortIdle      bool
	streamed, statsUnattributable           bool
	stateObserved, promptStarted            bool
	finalStateSent, finalState              bool
	statsRequest                            string
	baselineDone, finalDone                 bool
	usage                                   *piAccounting
	tools                                   map[string]bool
	terminal                                rpcMessage
	configuredProvider                      string
	observedSessionID, observedSessionFile  string
	firstOutputAt                           *time.Time
	diagnostics                             diagnosticTail
	availability                            *contract.Availability
	sessionCtx                              *piSessionContext
	baseline, finalStats                    *piStats
	compacting                              bool
}

func (r *rpcRun) progress(text string, assistant bool) {
	if text == "" {
		return
	}
	if r.firstOutputAt == nil {
		now := time.Now().UTC()
		r.firstOutputAt = &now
	}
	if assistant {
		adapter.AppendStreamText(text)
	} else {
		adapter.AppendLogChunk("stdout", text)
	}
}

func (r *rpcRun) observeSession(id, file string) {
	if id != "" {
		if r.observedSessionID != "" && r.observedSessionID != id {
			return
		}
		r.observedSessionID = id
	}
	if file != "" {
		r.observedSessionFile = file
	}
}

func (r *rpcRun) expectedSessionID() string {
	if r.sessionCtx == nil {
		return ""
	}
	if r.sessionCtx.priorMeta != nil {
		return r.sessionCtx.priorMeta.SessionID
	}
	return r.sessionCtx.allocSessionID
}

func (r *rpcRun) validateObservedSession() error {
	if r.sessionCtx == nil {
		return nil
	}
	want := r.expectedSessionID()
	if want == "" {
		return errors.New("Pi session identity unavailable")
	}
	if r.observedSessionID == "" {
		return errors.New("Pi did not report a session identifier")
	}
	if r.observedSessionID != want {
		return fmt.Errorf("Pi reported session %q (expected %q)", r.observedSessionID, want)
	}
	if r.observedSessionFile != "" && !isPiPathWithin(r.sessionCtx.sessionsDir, r.observedSessionFile) {
		return errors.New("Pi reported a session file outside authorized storage")
	}
	return nil
}

func (r *rpcRun) response(record rpcRecord) error {
	if record.Success == nil {
		return errors.New("Pi RPC reply lacks a success flag")
	}
	switch {
	case (record.ID == stateID || record.ID == finalStateID) && record.Command == "get_state":
		if record.ID == stateID && r.stateObserved {
			return errors.New("unexpected or duplicate Pi RPC reply")
		}
		if record.ID == finalStateID && (!r.finalStateSent || r.finalState) {
			return errors.New("unexpected or duplicate Pi RPC reply")
		}
		if !*record.Success {
			return errors.New("Pi rejected a state observation request")
		}
		if record.Data.Model != nil {
			r.usage.model(record.Data.Model.Provider, record.Data.Model.ID, "selected", "pi-get-state")
			if record.ID == stateID {
				r.configuredProvider = record.Data.Model.Provider
				r.diagnostics.add("Pi configured model " + record.Data.Model.Provider + "/" + record.Data.Model.ID)
				if record.Data.Model.Name != "" && record.Data.Model.Name != record.Data.Model.ID {
					r.diagnostics.add("Pi model name evidence present")
				}
			}
		} else if record.ID == stateID {
			r.diagnostics.add("Pi did not report a configured model")
		}
		if r.sessionCtx != nil && record.Data.SessionID != r.expectedSessionID() {
			return errors.New("Pi reported an unexpected session identifier")
		}
		if record.Data.IsStreaming || record.Data.IsCompacting || record.Data.Pending != 0 {
			if record.ID == finalStateID && r.sessionCtx != nil {
				return errors.New("Pi reported a busy session")
			}
			r.statsUnattributable = true
		}
		r.observeSession(record.Data.SessionID, record.Data.SessionFile)
		if record.ID == stateID {
			r.stateObserved = true
		} else {
			r.finalState = true
		}
		return r.validateObservedSession()
	case record.ID == promptID && record.Command == "prompt" && r.promptStarted && !r.accepted:
		if !*record.Success {
			if !r.active && !r.ended {
				r.availability = piPromptAvailability(r.configuredProvider, record.Error)
			}
			return errors.New("Pi rejected the prompt")
		}
		if record.Data.Disposition != "started" {
			return errors.New("Pi did not start a run for the prompt")
		}
		r.accepted = true
		r.diagnostics.add("prompt accepted")
	case record.ID == abortID && record.Command == "abort" && r.abortSent && !r.abortReplied:
		r.abortReplied = true
		if *record.Success {
			r.abortIdle = true
			r.diagnostics.add("Pi acknowledged abort")
		} else {
			r.diagnostics.add("Pi rejected abort")
		}
	default:
		return errors.New("unexpected or duplicate Pi RPC reply")
	}
	return nil
}

func (r *rpcRun) statsResponse(id string, line []byte) {
	// Stats are optional. Late or repeated replies cannot replace a baseline.
	if id != r.statsRequest {
		return
	}
	r.statsRequest = ""
	var reply struct {
		Success bool     `json:"success"`
		Data    *piStats `json:"data"`
	}
	if json.Unmarshal(line, &reply) != nil || !reply.Success || reply.Data == nil ||
		reply.Data.SessionID == "" || reply.Data.SessionID != r.observedSessionID {
		r.diagnostics.add("Pi session stats unavailable")
		reply.Data = nil
	} else if file := reply.Data.SessionFile; file != "" {
		switch {
		case r.observedSessionFile != "" && file != r.observedSessionFile:
			r.diagnostics.add("Pi session stats unavailable")
			reply.Data = nil
		case r.sessionCtx != nil && !isPiPathWithin(r.sessionCtx.sessionsDir, file):
			r.diagnostics.add("Pi session stats unavailable")
			reply.Data = nil
		default:
			r.observedSessionFile = file
		}
	}
	if id == baselineStatsID {
		if r.sessionCtx == nil && reply.Data != nil && !reply.Data.empty() {
			r.diagnostics.add("Pi ephemeral baseline could not be verified as empty")
			reply.Data = nil
		}
		r.baselineDone, r.baseline = true, reply.Data
	} else {
		r.finalDone, r.finalStats = true, reply.Data
	}
}

func (r *rpcRun) handle(line []byte) error {
	var header struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Command string `json:"command"`
	}
	if !utf8.Valid(line) || json.Unmarshal(line, &header) != nil || header.Type == "" {
		return errors.New("malformed Pi RPC frame")
	}
	if header.Type == "response" && header.Command == "get_session_stats" &&
		(header.ID == baselineStatsID || header.ID == finalStatsID) {
		r.statsResponse(header.ID, line)
		return nil
	}
	switch header.Type {
	case "response", "agent_start", "agent_end", "agent_settled", "message_start",
		"message_update", "message_end", "tool_execution_start", "tool_execution_update",
		"tool_execution_end", "auto_retry_start", "auto_retry_end", "compaction_start",
		"compaction_end", "extension_ui_request":
	default:
		return nil
	}
	var record rpcRecord
	if json.Unmarshal(line, &record) != nil {
		return errors.New("malformed Pi RPC event")
	}
	if record.Type == "response" {
		return r.response(record)
	}
	// Nested tool calls do not participate in the top-level tool lifecycle.
	if record.ParentToolCallID != "" {
		return nil
	}
	switch record.Type {
	case "agent_start":
		if r.active || r.settled {
			return errors.New("out-of-order Pi agent_start")
		}
		if r.ended && !r.retry && r.terminal.StopReason == "stop" && r.terminal.Error == "" {
			return errors.New("out-of-order Pi agent_start")
		}
		r.active, r.ended, r.streamed, r.retry = true, false, false, false
		if !r.promptStarted {
			r.statsUnattributable = true
		}
		r.terminal = rpcMessage{}
	case "agent_end":
		if !r.active || record.WillRetry == nil || len(r.tools) != 0 {
			return errors.New("invalid or out-of-order Pi agent_end")
		}
		r.active, r.ended, r.retry = false, true, *record.WillRetry
		for i := len(record.Messages) - 1; i >= 0; i-- {
			if record.Messages[i].Role == "assistant" {
				r.terminal = record.Messages[i]
				break
			}
		}
	case "agent_settled":
		if !r.ended || r.settled || r.retry {
			return errors.New("out-of-order Pi agent_settled")
		}
		r.settled = true
	case "message_start", "message_update", "message_end":
		if !r.active {
			return errors.New("out-of-order Pi message event")
		}
		if record.Type == "message_start" && record.Message.Role == "assistant" {
			r.streamed = false
		}
		if record.Type == "message_update" && record.Update.Type == "text_delta" && record.Update.Delta != "" {
			r.streamed = true
			r.progress(record.Update.Delta, true)
		}
		if record.Type == "message_end" && r.promptStarted && !r.statsUnattributable {
			r.usage.message(record.Message)
		}
		if record.Type == "message_end" && record.Message.Role == "assistant" && !r.streamed {
			text, err := record.Message.text()
			if err != nil {
				return err
			}
			r.progress(text, true)
		}
	case "tool_execution_start", "tool_execution_update", "tool_execution_end":
		return r.toolEvent(record)
	case "compaction_start":
		if !r.promptStarted {
			r.statsUnattributable = true
		}
		r.compacting = r.promptStarted && !r.settled && !r.statsUnattributable
		r.progress("Pi "+record.Type, false)
	case "compaction_end":
		if r.compacting {
			var result struct {
				FirstKeptEntryID string          `json:"firstKeptEntryId"`
				Usage            json.RawMessage `json:"usage"`
			}
			if json.Unmarshal(record.Result, &result) == nil && result.FirstKeptEntryID != "" {
				r.usage.compaction(result.FirstKeptEntryID, result.Usage)
			}
		}
		r.compacting = false
		r.progress("Pi "+record.Type, false)
	case "auto_retry_start", "auto_retry_end":
		r.progress("Pi "+record.Type, false)
	case "extension_ui_request":
		return errors.New("Pi requested interactive extension input")
	default:
		return nil
	}
	// Record only known event types. Pi payloads can contain arbitrary data.
	r.diagnostics.add(record.Type)
	return nil
}

func (r *rpcRun) toolEvent(record rpcRecord) error {
	if !r.active || record.ToolCallID == "" {
		return errors.New("out-of-order Pi tool event")
	}
	starting := record.Type == "tool_execution_start"
	if r.tools[record.ToolCallID] == starting {
		return errors.New("unexpected Pi tool call ID")
	}
	switch record.Type {
	case "tool_execution_start":
		r.tools[record.ToolCallID] = true
		r.progress("Pi tool started", false)
	case "tool_execution_end":
		delete(r.tools, record.ToolCallID)
		if record.IsError {
			r.progress("Pi tool reported an error", false)
		} else {
			r.progress("Pi tool finished", false)
		}
	}
	r.diagnostics.add(record.Type)
	return nil
}

func (r *rpcRun) finish() (string, error) {
	if !r.accepted || !r.settled {
		return "", errors.New("Pi exited without an accepted and settled prompt")
	}
	if r.terminal.StopReason != "stop" || r.terminal.Error != "" {
		switch r.terminal.StopReason {
		case "error", "aborted", "length", "toolUse", "deferred":
			return "", fmt.Errorf("Pi terminal assistant stop reason: %s", r.terminal.StopReason)
		default:
			return "", errors.New("Pi did not report a successful terminal assistant message")
		}
	}
	return r.terminal.text()
}

type rpcResult struct {
	text                string
	err                 error
	firstOutputAt       *time.Time
	diagnostics         string
	availability        *contract.Availability
	observedSessionID   string
	observedSessionFile string
	completed           bool
}

type rpcFrame struct {
	line []byte
	err  error
}

func readFrames(ctx context.Context, stdout io.Reader, frames chan<- rpcFrame) {
	defer close(frames)
	reader := bufio.NewReaderSize(stdout, maxFrameBytes)
	for {
		line, err := reader.ReadSlice('\n')
		switch {
		case err == bufio.ErrBufferFull:
			err = errors.New("Pi RPC frame exceeds 4 MiB")
		case err == io.EOF && len(line) != 0:
			err = errors.New("Pi RPC frame is missing its newline")
		case err != nil && err != io.EOF:
			err = errors.New("cannot read Pi RPC stdout")
		}
		select {
		case frames <- rpcFrame{line: append([]byte(nil), line...), err: err}:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

func sendCommand(stdin io.Writer, command rpcCommand) <-chan error {
	done := make(chan error, 1)
	go func() { done <- json.NewEncoder(stdin).Encode(command) }()
	return done
}

func runPiRPC(ctx context.Context, cmd *exec.Cmd, prompt string, sessionCtx *piSessionContext, usage *piAccounting) rpcResult {
	if err := ctx.Err(); err != nil {
		return rpcResult{err: err}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return rpcResult{err: errors.New("cannot open Pi RPC stdin")}
	}
	defer stdin.Close()
	// Own stdout independently of Wait so an early child exit cannot discard
	// buffered RPC records. Leave Pi in the worker's supervised process group.
	stdout, childStdout, err := os.Pipe()
	if err != nil {
		return rpcResult{err: errors.New("cannot open Pi RPC stdout")}
	}
	defer stdout.Close()
	cmd.Stdout = childStdout
	var stderr stderrCount
	cmd.Stderr = &stderr
	cmd.WaitDelay = shutdownGrace
	err = cmd.Start()
	_ = childStdout.Close()
	if err != nil {
		return rpcResult{err: errors.New("cannot start the Pi RPC subprocess")}
	}

	readerCtx, stopReading := context.WithCancel(context.Background())
	defer stopReading()
	frames := make(chan rpcFrame)
	go readFrames(readerCtx, stdout, frames)
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()

	write := sendCommand(stdin, rpcCommand{ID: stateID, Type: "get_state"})
	run := rpcRun{tools: make(map[string]bool), sessionCtx: sessionCtx, usage: usage}
	var statsDeadline <-chan time.Time
	requestStats := func(id string) {
		run.statsRequest = id
		statsDeadline = time.After(statsWait)
		write = sendCommand(stdin, rpcCommand{ID: id, Type: "get_session_stats"})
	}
	cancelSignal := ctx.Done()
	interrupted := false
	var deadline <-chan time.Time
	var waitErr, runErr error

	// Stdin EOF asks Pi to shut down. Keep reading until EOF and require a
	// clean process exit, including when a duplicate reply follows settlement.
	closeInput := func() {
		_ = stdin.Close()
		if deadline == nil {
			deadline = time.After(shutdownGrace)
		}
	}

	for wait != nil || frames != nil {
		select {
		case <-cancelSignal:
			cancelSignal = nil
			interrupted = true
			deadline = time.After(shutdownGrace)
		case <-statsDeadline:
			switch run.statsRequest {
			case baselineStatsID:
				run.baselineDone = true
			case finalStatsID:
				run.finalDone = true
			}
			run.statsRequest = ""
			statsDeadline = nil
		case err := <-write:
			write = nil
			if err != nil {
				// Pi may exit while the final state command is being written.
				// Drain stdout and check for the required reply at completion.
				if runErr == nil && !interrupted && !run.finalStateSent && run.statsRequest != finalStatsID {
					runErr = errors.New("could not write an RPC command to Pi")
				}
				closeInput()
			}
		case frame, ok := <-frames:
			if !ok || frame.err == io.EOF {
				frames = nil
				closeInput()
				continue
			}
			if runErr != nil {
				continue
			}
			runErr = frame.err
			if runErr == nil {
				runErr = run.handle(frame.line)
			}
			if run.statsRequest == "" {
				statsDeadline = nil
			}
		case waitErr = <-wait:
			wait = nil
			closeInput()
		case <-deadline:
			// A descendant may still hold stdout. The worker reaps the
			// process group after the adapter exits.
			_ = stdin.Close()
			_ = stdout.Close()
			frames = nil
			if wait != nil {
				_ = cmd.Process.Kill()
				<-wait
				wait = nil
			}
			if runErr == nil {
				runErr = errors.New("Pi RPC shutdown timed out")
			}
		}
		if runErr != nil || run.finalDone || (run.abortReplied && (!run.accepted || !run.abortIdle)) {
			closeInput()
		}
		if write != nil || wait == nil || frames == nil || runErr != nil || run.finalDone ||
			(run.abortReplied && (!run.accepted || !run.abortIdle)) {
			continue
		}
		idle := run.accepted && (run.settled || run.abortIdle)
		switch {
		case idle && sessionCtx != nil && run.settled && !run.finalStateSent:
			run.finalStateSent = true
			write = sendCommand(stdin, rpcCommand{ID: finalStateID, Type: "get_state"})
		case idle && (sessionCtx == nil || run.finalState || !run.settled) && run.statsRequest == "":
			requestStats(finalStatsID)
		case interrupted && !idle && !run.abortSent:
			run.abortSent = true
			write = sendCommand(stdin, rpcCommand{ID: abortID, Type: "abort"})
		case !interrupted && run.stateObserved && !run.baselineDone && run.statsRequest == "":
			requestStats(baselineStatsID)
		case !interrupted && run.baselineDone && !run.promptStarted:
			run.promptStarted = true
			write = sendCommand(stdin, rpcCommand{ID: promptID, Type: "prompt", Message: &prompt})
		}
	}
	if ctx.Err() != nil {
		runErr = fmt.Errorf("Pi attempt interrupted: %w", ctx.Err())
		run.availability = nil
	}
	if stderr != 0 {
		run.diagnostics.add(fmt.Sprintf("Pi diagnostic: %d bytes written to stderr (content omitted)", stderr))
	}
	var text string
	completed := false
	if runErr == nil && sessionCtx != nil && run.accepted && run.settled && !run.finalState {
		runErr = errors.New("Pi exited without a final session state")
	}
	if runErr == nil {
		text, runErr = run.finish()
		if runErr == nil {
			completed = true
		}
	}
	if runErr == nil && waitErr != nil {
		runErr = fmt.Errorf("Pi RPC subprocess exited unsuccessfully: %w", waitErr)
	}
	if !run.statsUnattributable && run.accepted && (run.settled || run.abortIdle) {
		usage.reconcile(run.baseline, run.finalStats, run.observedSessionID, runErr != nil)
	}
	return rpcResult{
		text: text, err: runErr, firstOutputAt: run.firstOutputAt,
		diagnostics: string(run.diagnostics), availability: run.availability,
		observedSessionID: run.observedSessionID, observedSessionFile: run.observedSessionFile,
		completed: completed,
	}
}

// Persist only adapter-authored summaries. Neither tool payloads nor raw
// runner errors are safe diagnostics, even after redacting known secrets.
type diagnosticTail string

func (d *diagnosticTail) add(message string) {
	tail := string(*d) + message + "\n"
	if len(tail) > diagnosticLimit {
		tail = tail[len(tail)-diagnosticLimit:]
	}
	*d = diagnosticTail(tail)
}

type stderrCount int64

func (b *stderrCount) Write(p []byte) (int, error) {
	*b += stderrCount(len(p))
	return len(p), nil
}

// Pi 1.0.0 exposes this local credential-resolution diagnostic in its
// correlated prompt rejection. Terminal provider errors are free-form, and
// even Pi's other authentication diagnostic conflates credentials and network.
func piPromptAvailability(provider, diagnostic string) *contract.Availability {
	if provider == "unknown" || validatePiSelectionValue(provider) != nil {
		return nil
	}
	lines := strings.Split(diagnostic, "\n")
	if len(lines) == 5 && lines[0] == "No API key found for "+provider+"." && lines[1] == "" &&
		lines[2] == "Use /login to log into a provider via OAuth or API key. See:" &&
		strings.HasPrefix(lines[3], "  ") && strings.HasSuffix(lines[3], "/providers.md") &&
		strings.TrimSuffix(lines[4], "/models.md") == strings.TrimSuffix(lines[3], "/providers.md") &&
		strings.HasSuffix(lines[4], "/models.md") {
		return adapter.AuthenticationFailed("Pi could not resolve credentials for the selected provider")
	}
	return nil
}
