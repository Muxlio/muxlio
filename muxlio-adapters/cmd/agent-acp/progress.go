package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/muxlio/muxlio-adapters/adapter"
)

const (
	acpProgressBudget     = 64 << 10
	acpTextLogBudget      = 64 << 10
	acpStderrLogBudget    = 8 << 10
	acpProgressTitleLimit = 256
	acpProgressTextLimit  = 4096
	acpProgressToolLimit  = 1024
	acpProgressQueueSize  = 256
	acpProgressFlushLimit = time.Second
)

type acpLogEvent struct{ stream, text string }

// acpProgressLog is owned by the serial ACP callback. Only its writer
// goroutine invokes the sink. Progress is lossy; execution results are not.
// A slow sink must never block the protocol or result collection.
type acpProgressLog struct {
	queue                                chan acpLogEvent
	done                                 chan struct{}
	abandon                              chan struct{}
	diagnosticLeft, textLeft, stderrLeft int
	lineOpen                             bool
	omitted                              uint64
	tools                                map[[32]byte]acpToolState
	toolOrder                            [acpProgressToolLimit][32]byte
	toolNext                             int
	lastPlan                             string
}

type acpToolState struct{ title, kind, status, lastLine string }

func newACPProgressLog(sink func(string, string)) *acpProgressLog {
	p := &acpProgressLog{
		queue: make(chan acpLogEvent, acpProgressQueueSize), done: make(chan struct{}), abandon: make(chan struct{}),
		diagnosticLeft: acpProgressBudget, textLeft: acpTextLogBudget, stderrLeft: acpStderrLogBudget,
		tools: make(map[[32]byte]acpToolState),
	}
	go func() {
		defer close(p.done)
		for event := range p.queue {
			select {
			case <-p.abandon:
				return
			default:
			}
			sink(event.stream, event.text)
		}
		select {
		case <-p.abandon:
			return
		default:
		}
		// Receiving the closed channel synchronizes with finish; no more producers.
		if p.omitted != 0 {
			sink("acp", fmt.Sprintf("[ACP] %d live log chunks omitted or truncated (budget or backpressure)\n", p.omitted))
		}
	}()
	return p
}

// finish is called once, after all callbacks have returned. If the underlying
// sink is permanently blocked, the one-shot adapter can still return a result.
// No new goroutines are started to retry a blocked sink.
func (p *acpProgressLog) finish() bool {
	close(p.queue)
	timer := time.NewTimer(acpProgressFlushLimit)
	defer timer.Stop()
	select {
	case <-p.done:
		return true
	case <-timer.C:
		close(p.abandon)
		return false
	}
}

func (p *acpProgressLog) enqueue(stream, value string, budget *int) {
	if value == "" {
		return
	}
	// Charge for per-event overhead as well as payload, including tiny tokens.
	const overhead = 64
	if *budget <= overhead {
		p.omitted++
		return
	}
	value = adapter.Redact(value)
	limit := min(acpProgressTextLimit, *budget-overhead)
	if len(value) > limit {
		value = acpClip(value, limit)
		p.omitted++
	}
	if value == "" {
		return
	}
	// Clone to avoid retaining the original potentially multi-megabyte string.
	event := acpLogEvent{stream, strings.Clone(value)}
	select {
	case p.queue <- event:
		*budget -= len(value) + overhead
		p.lineOpen = !strings.HasSuffix(value, "\n")
	default:
		p.omitted++
	}
}

func (p *acpProgressLog) diagnostic(value string) {
	if p.lineOpen {
		value = "\n" + value
	}
	p.enqueue("acp", value, &p.diagnosticLeft)
}

// Preserve the existing result buffer independently of the lossy live stream.
func (p *acpProgressLog) agentText(result io.Writer, value string) {
	_, _ = io.WriteString(result, value)
	p.enqueue("agent", value, &p.textLeft)
}

func (p *acpProgressLog) stderr(value string) {
	p.enqueue("stderr", value, &p.stderrLeft)
}

// acpClip keeps valid UTF-8 at a byte boundary. JSON-decoded strings are UTF-8.
func acpClip(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Titles are agent-provided, not trusted. Strip controls/format characters
// (including terminal escapes and bidi overrides) and keep one bounded line.
// This is not a general secret-redaction mechanism.
func acpTitle(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsSpace(r) {
			r = ' '
		} else if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > acpProgressTitleLimit {
			break
		}
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func acpToolKind(s string) string {
	switch s {
	case "read", "edit", "delete", "move", "search", "execute", "think", "fetch", "switch_mode", "other":
		return s
	default:
		return "tool"
	}
}

func acpToolStatus(s string) string {
	switch s {
	case "pending", "in_progress", "completed", "failed":
		return s
	default:
		return ""
	}
}

// observe receives live, already-accounted notifications. Decode only fields
// that may enter the log. Unknown extensions or malformed optional diagnostic
// fields are ignored rather than making an otherwise valid turn fail.
func (p *acpProgressLog) observe(raw json.RawMessage) {
	var u struct {
		Kind     string `json:"sessionUpdate"`
		ID       string `json:"toolCallId"`
		Title    string `json:"title"`
		ToolKind string `json:"kind"`
		Status   string `json:"status"`
		Entries  []struct {
			Status string `json:"status"`
		} `json:"entries"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	switch u.Kind {
	case "tool_call", "tool_call_update":
		p.tool(u.ID, u.Title, u.ToolKind, u.Status)
	case "plan":
		var completed, running int
		for _, e := range u.Entries {
			switch e.Status {
			case "completed":
				completed++
			case "in_progress":
				running++
			}
		}
		line := fmt.Sprintf("[ACP] Plan: %d steps, %d completed, %d active\n", len(u.Entries), completed, running)
		if line != p.lastPlan {
			p.lastPlan = line
			p.diagnostic(line)
		}
		// Command/model catalogues, session metadata, usage (already accounted),
		// agent thoughts, user echoes, non-text messages and unknown updates are
		// intentionally not part of the default execution log.
	}
}

func (p *acpProgressLog) tool(id, title, kind, status string) {
	if id == "" {
		return
	}
	key := sha256.Sum256([]byte(id))
	state, exists := p.tools[key]
	if !exists {
		if len(p.tools) == acpProgressToolLimit {
			delete(p.tools, p.toolOrder[p.toolNext])
		}
		p.toolOrder[p.toolNext] = key
		p.toolNext = (p.toolNext + 1) % acpProgressToolLimit
	}
	// Updates are partial: preserve previously known fields.
	// Do not reopen a terminal tool on late/duplicate updates.
	if state.status == "completed" || state.status == "failed" {
		return
	}
	if t := acpTitle(adapter.Redact(title)); t != "" {
		state.title = t
	}
	if kind != "" {
		state.kind = acpToolKind(kind)
	}
	if s := acpToolStatus(status); s != "" && !(state.status == "in_progress" && s == "pending") {
		state.status = s
	}
	label := state.title
	if label == "" {
		label = state.kind
	}
	if label == "" {
		label = "tool"
	}
	var action string
	switch state.status {
	case "in_progress":
		action = "Running"
	case "completed":
		action = "Completed"
	case "failed":
		action = "Failed"
	}
	if action != "" {
		line := fmt.Sprintf("[ACP] %s: %s\n", action, label)
		if line != state.lastLine {
			state.lastLine = line
			p.diagnostic(line)
		}
	}
	p.tools[key] = state
}
