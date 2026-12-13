package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/muxlio/muxlio-adapters/adapter"
)

func TestACPProgressRedactsBeforeClipping(t *testing.T) {
	const secret = "PRIVATE_PREFIX_1234567890"
	if _, err := adapter.ReadRequestFrom(strings.NewReader(`{"secrets":{"TOKEN":"` + secret + `"}}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := adapter.ReadRequestFrom(strings.NewReader(`{}`)); err != nil {
			t.Error(err)
		}
	})
	var out, result strings.Builder
	p := newACPProgressLog(func(_, text string) { out.WriteString(text) })
	message := strings.Repeat("x", acpProgressTextLimit-16) + secret
	p.agentText(&result, message)
	p.tool("a", strings.Repeat("x", acpProgressTitleLimit-16)+secret, "execute", "completed")
	if !p.finish() {
		t.Fatal("normal sink did not flush")
	}
	if strings.Contains(out.String(), "PRIVATE_PREFIX") || strings.Count(out.String(), "[REDACTED]") != 2 {
		t.Fatalf("expected both progress records to redact before clipping")
	}
	if result.String() != message {
		t.Fatal("progress redaction changed the result buffer")
	}
}

func TestACPProgressFormatsAndDeduplicates(t *testing.T) {
	var out strings.Builder
	p := newACPProgressLog(func(stream, text string) { out.WriteString(text) })
	for _, raw := range []string{
		`{"sessionUpdate":"availablecommands_update","availableCommands":[{"name":"CATALOGUE_SECRET"}]}`,
		`{"sessionUpdate":"config_option_update","configOptions":[{"options":[{"value":"MODEL_SECRET"}]}]}`,
		`{"sessionUpdate":"usage_update","used":123,"size":999}`,
		`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"THOUGHT_SECRET"}}`,
		`{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"PROMPT_SECRET"}}`,
		`{"sessionUpdate":"future_extension","rawOutput":"EXTENSION_SECRET"}`,
		`{"sessionUpdate":"plan","entries":[{"content":"PLAN_SECRET","status":"in_progress"}]}`,
		`{"sessionUpdate":"plan","entries":[{"content":"PLAN_SECRET","status":"in_progress"}]}`,
		`{"sessionUpdate":"tool_call","toolCallId":"a","title":"shell","kind":"execute","status":"pending"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"a","title":"npm test","status":"in_progress","rawInput":{"secret":"INPUT_SECRET"}}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"in_progress"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed","content":[{"type":"diff","oldText":"OLD_SECRET","newText":"NEW_SECRET"}],"rawOutput":"OUTPUT_SECRET"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"in_progress"}`,
		`{"sessionUpdate":"tool_call","toolCallId":"b","kind":"read","status":"failed"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"c","status":"completed"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"d","title":[],"status":"completed"}`,
	} {
		p.observe(json.RawMessage(raw))
	}
	if !p.finish() {
		t.Fatal("normal sink did not flush")
	}
	want := "[ACP] Plan: 1 steps, 0 completed, 1 active\n[ACP] Running: npm test\n[ACP] Completed: npm test\n[ACP] Failed: read\n[ACP] Completed: tool\n"
	if got := out.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestACPProgressLargePayloads(t *testing.T) {
	var out strings.Builder
	p := newACPProgressLog(func(stream, text string) { out.WriteString(text) })
	payload := strings.Repeat("PRIVATE_SOURCE_", 6000)
	event, err := json.Marshal(map[string]any{
		"sessionUpdate": "tool_call_update", "toolCallId": "edit-1", "title": "Edit file", "status": "completed",
		"rawInput": map[string]any{"oldText": payload}, "rawOutput": map[string]any{"newText": payload},
		"content": []any{map[string]any{"type": "diff", "oldText": payload, "newText": payload}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 128; i++ {
		p.observe(event)
	}
	if !p.finish() {
		t.Fatal("normal sink did not flush")
	}
	if len(event)*128 < 20<<20 {
		t.Fatal("fixture too small")
	}
	if got := out.String(); got != "[ACP] Completed: Edit file\n" {
		t.Fatalf("unexpected log: %q", got)
	}
}

func TestACPProgressBoundedStateAndBudget(t *testing.T) {
	var out strings.Builder
	p := newACPProgressLog(func(stream, text string) { out.WriteString(text) })
	for i := 0; i < 10000; i++ {
		p.tool(fmt.Sprint(i), strings.Repeat("é", 200), "edit", "completed")
	}
	if len(p.tools) > acpProgressToolLimit {
		t.Fatal("unbounded tool state")
	}
	if !p.finish() {
		t.Fatal("normal sink did not flush")
	}
	if out.Len() > acpProgressBudget+256 {
		t.Fatalf("unbounded diagnostics: %d", out.Len())
	}
	if !utf8.ValidString(out.String()) || !strings.Contains(out.String(), "omitted or truncated") {
		t.Fatal("missing valid truncation diagnostic")
	}
}

func TestACPProgressBackpressureDoesNotLoseResult(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	p := newACPProgressLog(func(stream, text string) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
	})
	p.diagnostic("start\n")
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("writer did not start")
	}
	// Fill the queue with tiny updates while the first write is blocked.
	for i := 0; i < acpProgressQueueSize+100; i++ {
		p.diagnostic("tick\n")
	}
	var result strings.Builder
	p.agentText(&result, "exact answer ")
	p.agentText(&result, "even when logging is blocked")
	if result.String() != "exact answer even when logging is blocked" {
		t.Fatal("result lost")
	}
	if p.omitted == 0 {
		t.Fatal("expected dropped live updates")
	}
	if p.finish() {
		t.Fatal("blocked writer unexpectedly flushed")
	}
	close(release)
	select {
	case <-p.done:
	case <-time.After(time.Second):
		t.Fatal("writer did not exit after release")
	}
}

func TestACPProgressTextBudgetIndependentOfResult(t *testing.T) {
	var out, result strings.Builder
	p := newACPProgressLog(func(stream, text string) { out.WriteString(text) })
	text := strings.Repeat("界", 50000)
	for i := 0; i < 3; i++ {
		p.agentText(&result, text)
	}
	if !p.finish() {
		t.Fatal("normal sink did not flush")
	}
	if result.String() != strings.Repeat(text, 3) {
		t.Fatal("result was truncated by log budget")
	}
	if out.Len() > acpTextLogBudget+256 || !utf8.ValidString(out.String()) {
		t.Fatal("invalid live text limit")
	}
}

func TestACPProgressTitleIsSingleLine(t *testing.T) {
	got := acpTitle("read\n\tfile\x1b[31m\u202E " + strings.Repeat("界", 200))
	if len(got) > acpProgressTitleLimit || !utf8.ValidString(got) || strings.ContainsAny(got, "\n\t\x1b\u202E") {
		t.Fatalf("invalid title %q", got)
	}
}
