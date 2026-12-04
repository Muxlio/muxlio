package main

import (
	"net/http"
	"strings"
	"time"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

type claudeRateLimit struct {
	Status       string `json:"status"`
	ResetsAt     int64  `json:"resetsAt"`
	UsingOverage bool   `json:"isUsingOverage"`
}

// Only call this for a failed terminal result. Claude can report a rejected
// limit while continuing successfully on overage.
func claudeQuotaAvailability(result string, status int, limit claudeRateLimit, now time.Time) *contract.Availability {
	text := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(result), "’", "'"))
	quotaMessage := (strings.HasPrefix(text, "you've hit your limit") || strings.HasPrefix(text, "you've hit your session limit")) && strings.Contains(text, "· resets ")
	rejected := limit.Status == "rejected" && !limit.UsingOverage
	if !quotaMessage && !(rejected && status == http.StatusTooManyRequests) {
		return nil
	}
	var retryAt *time.Time
	if reset := time.Unix(limit.ResetsAt, 0).UTC(); rejected && reset.After(now) {
		retryAt = &reset
	}
	return adapter.QuotaExhausted("Claude usage limit reached", retryAt)
}
