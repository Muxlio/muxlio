package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/adapter"

	"github.com/muxlio/muxlio-adapters/contract"
)

func TestClaudeQuotaAvailability(t *testing.T) {
	for _, message := range []string{
		"You've hit your limit · resets 12:10pm (America/New_York)",
		"You’ve hit your session limit · resets 3:50am (Europe/Madrid)",
	} {
		got := claudeQuotaAvailability(message, 0, claudeRateLimit{}, time.Now())
		if got == nil || got.Reason != contract.AvailabilityQuotaExhausted || got.RetryAt != nil {
			t.Fatalf("expected quota availability for %q, got %+v", message, got)
		}
	}
	for _, message := range []string{"429 Too Many Requests", "Invalid API key", "MCP tool: You've hit your limit · resets tomorrow"} {
		if got := claudeQuotaAvailability(message, 0, claudeRateLimit{}, time.Now()); got != nil {
			t.Fatalf("unexpected block for %q: %+v", message, got)
		}
	}
}

func TestClaudeAvailabilityCorrelatesLimitWithTerminalResult(t *testing.T) {
	binary := buildAgentClaude(t)
	reset := time.Now().Add(20 * time.Minute).UTC().Truncate(time.Second)
	rejected := fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":%d}}`, reset.Unix())
	for _, tc := range []struct {
		name, rateLimit, result string
		wantError, wantQuota    bool
	}{
		{"quota failure", rejected, `{"type":"result","subtype":"success","is_error":true,"api_error_status":429}`, true, true},
		{"successful overage", rejected, `{"type":"result","subtype":"success","is_error":false,"result":"done"}`, false, false},
		{"unrelated failure", rejected, `{"type":"result","is_error":true,"api_error_status":403}`, true, false},
		{"temporary throttle", "", `{"type":"result","is_error":true,"api_error_status":429}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := "cat <<'EVENTS'\n" + tc.rateLimit + "\n" + tc.result + "\nEVENTS\n"
			cli := writeFakeSessionClaude(t, dir, "2.1.316", script)
			got := runClaudeSessionRequest(t, binary, cli, t.TempDir(), adapter.Request{
				Authorization: fixtureAuthorization(),
				Executor:      "agent/claude", Workspace: dir, WorkDir: dir, Task: "noop",
			})
			if (got.Error != "") != tc.wantError {
				t.Fatalf("unexpected attempt error: %q", got.Error)
			}
			if !tc.wantQuota {
				if got.Availability != nil {
					t.Fatalf("unexpected availability block: %+v", got.Availability)
				}
				return
			}
			if got.Availability == nil || got.Availability.Reason != contract.AvailabilityQuotaExhausted ||
				got.Availability.RetryAt == nil || !got.Availability.RetryAt.Equal(reset) {
				t.Fatalf("expected quota block until %v, got %+v", reset, got.Availability)
			}
		})
	}
}
