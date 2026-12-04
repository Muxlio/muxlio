package main

import (
	"strings"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

// Codex's quota message can include a clock time without a time zone. Leave
// RetryAt unset so the coordinator uses its normal quota cooldown.
func codexQuotaAvailability(message string) *contract.Availability {
	text := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(message), "’", "'"))
	if strings.HasPrefix(text, "you've hit your usage limit") {
		return adapter.QuotaExhausted("Codex usage limit reached", nil)
	}
	return nil
}
