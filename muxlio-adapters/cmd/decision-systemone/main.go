// decision-systemone sends one text-only decision to an operator-configured endpoint.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-adapters/decision"
)

//go:embed adapter.json
var manifest []byte

const (
	maxRequestBytes  = 1 << 20
	maxResponseBytes = 2 << 20
)

func main() {
	if adapter.ReportReleaseVersion(os.Args) {
		return
	}
	if adapter.ProbeRequested(os.Args) {
		probe()
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	_ = adapter.WriteResponse(run(ctx, os.Stdin, decisionClient()))
}

func probe() {
	cfg, err := loadConfiguration()
	checks := []contract.ProbeCheck{{Name: contract.ProbeBackend, Passed: err == nil, Message: "operator decision configuration must be valid"}}
	if err == nil && cfg.credentialEnv != "" {
		_, err := cfg.credential(nil)
		checks = append(checks, contract.ProbeCheck{Name: contract.ProbeAuthentication, Passed: err == nil, Message: "operator credential must be available"})
	}
	adapter.RunProbe(checks...)
}

func decisionClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			DialContext:            dialer.DialContext,
			TLSHandshakeTimeout:    5 * time.Second,
			ResponseHeaderTimeout:  45 * time.Second,
			MaxResponseHeaderBytes: 32 << 10,
			DisableKeepAlives:      true,
			DisableCompression:     true,
			Proxy:                  func(*http.Request) (*url.URL, error) { return nil, nil },
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func run(ctx context.Context, stdin io.Reader, client *http.Client) contract.Result {
	raw, err := boundedRead(stdin, maxRequestBytes)
	if err != nil {
		return failure("decision executor request could not be read within the size limit")
	}
	if err := decision.ValidateJSON(raw); err != nil {
		return failure(err.Error())
	}
	req, err := adapter.ReadRequestFrom(bytes.NewReader(raw))
	if err != nil {
		return failure("invalid decision executor request")
	}
	if err := adapter.CheckRequestWithManifest(req, manifest); err != nil {
		return failure("incompatible decision executor request")
	}
	policy := req.Authorization
	if !req.HostExecutionAllowed || policy == nil || policy.Validate() != nil ||
		policy.Network != "allowed" || policy.Isolation != "native" {
		return failure("decision execution denied by operator policy")
	}
	cfg, err := loadConfiguration()
	if err != nil {
		return failure(err.Error())
	}
	provider := string(cfg.provider.Protocol)
	invocation, err := decision.PrepareRequest(raw, *req, map[string]decision.Provider{provider: cfg.provider})
	if err != nil {
		return failure("invalid or unauthorized decision invocation")
	}
	model := invocation.Model()
	if err := cfg.validateModel(model); err != nil {
		return failure(err.Error())
	}
	if !slices.Contains(policy.AllowedModels, model) && !slices.Contains(policy.AllowedModels, provider+"/"+model) {
		return failure("decision model denied by operator policy")
	}
	token, err := cfg.credential(req.Secrets)
	if err != nil {
		return failure(err.Error())
	}
	body, err := invocation.Encode()
	if err == nil && cfg.routing != nil {
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(body, &fields); err == nil {
			fields["provider"], err = json.Marshal(cfg.routing)
		}
		if err == nil {
			body, err = json.Marshal(fields)
		}
	}
	if err != nil || len(body) > maxRequestBytes {
		return failure("decision request could not be encoded within the size limit")
	}
	// Collect sensitive input strings that must not be reflected in provider metadata.
	// These include the token, explicit secrets, question instructions (sent to the
	// provider in the wire body), and the executor task name.
	sensitiveInputs := invocation.InputStrings()
	if req.Task != "" {
		sensitiveInputs = append(sensitiveInputs, req.Task)
	}
	return postDecision(ctx, client, cfg, invocation, body, token, req.Secrets, sensitiveInputs)
}

func postDecision(ctx context.Context, client *http.Client, cfg configuration, invocation *decision.Request, body []byte, token string, secrets map[string]string, sensitiveInputs []string) contract.Result {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.endpoint.String(), io.NopCloser(bytes.NewReader(body)))
	if err != nil {
		return failure("invalid decision HTTP request")
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return transportFailure(invocation, cfg.provider.Protocol, err)
	}
	defer resp.Body.Close()

	// Classify HTTP error responses before reading the body. Never persist the
	// full upstream error body. Availability is set only for confirmed auth/quota
	// failures that the coordinator should record for admission control.
	// Temporary throttling (429) must not set availability.
	switch resp.StatusCode {
	case http.StatusUnauthorized: // 401
		return classifiedFailure(invocation, cfg.provider.Protocol, "decision authentication failed",
			&contract.Availability{Reason: contract.AvailabilityAuthenticationFailed})
	case http.StatusForbidden: // 403
		// Access denial without reading the upstream body: not a confirmed global
		// auth or quota outcome, so do not emit availability (may be model-scoped).
		return failureWithAccounting(invocation, cfg.provider.Protocol, "decision access denied")
	case http.StatusNotFound: // 404
		// A 404 on the decisions endpoint most likely means the model is not
		// available, not a transient infra error. Fail without availability signal;
		// operator intervention is needed to correct the model configuration.
		return failureWithAccounting(invocation, cfg.provider.Protocol,
			fmt.Sprintf("decision endpoint returned HTTP %d", resp.StatusCode))
	case http.StatusBadRequest, // 400
		http.StatusRequestEntityTooLarge, // 413
		http.StatusUnsupportedMediaType,  // 415
		http.StatusUnprocessableEntity:   // 422
		// Invalid parameters or unsupported input: non-retryable client error.
		return failureWithAccounting(invocation, cfg.provider.Protocol,
			fmt.Sprintf("decision endpoint returned HTTP %d", resp.StatusCode))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// All other non-2xx responses (429, 408, 5xx, etc.) are transient or
		// unknown server-side failures. No availability signal; the coordinator
		// applies existing retry policy.
		return failureWithAccounting(invocation, cfg.provider.Protocol,
			fmt.Sprintf("decision endpoint returned HTTP %d", resp.StatusCode))
	}

	if resp.ContentLength > maxResponseBytes {
		return failureWithAccounting(invocation, cfg.provider.Protocol, "decision response exceeds the size limit")
	}
	raw, err := boundedRead(resp.Body, maxResponseBytes)
	if err != nil {
		if errors.Is(err, errSizeLimit) {
			return failureWithAccounting(invocation, cfg.provider.Protocol, "decision response exceeds the size limit")
		}
		return transportFailure(invocation, cfg.provider.Protocol, err)
	}

	// Parse usage from the raw response body before answer decoding. Usage is
	// captured even when answer decoding fails (e.g. malformed answers after a
	// valid inference that billed tokens). The raw body is not persisted.
	usage, usageErr := parseDecisionResponseUsage(raw, cfg.provider.Protocol)
	if usageErr != nil {
		// Malformed usage is treated as absent; we do not fail the invocation
		// for a usage parsing error since the answer may still be valid.
		usage = nil
	}

	result := invocation.ReadResult(bytes.NewReader(raw))
	if result.Error != "" {
		// Answer decoding failed. Report accounting with whatever usage was parsed
		// (which may be nil) and return a failure. This covers the case of a
		// valid inference that refused or returned a malformed answer after charging.
		acct := buildDecisionAccounting(invocation, "", "", usage, cfg.provider.Protocol)
		return contract.Result{Error: "invalid decision provider response", Accounting: acct}
	}
	output := result.Outputs[decision.OutputPort].(decision.Output)

	// Strip any provider-reported metadata fields (reportedModel, upstreamProvider,
	// requestId) that contain a credential or any sensitive input string (question
	// instructions, task). These fields are optional; callers must not rely on them
	// for correctness.
	metadataContainsSensitive := func(s string) bool {
		if containsCredential(s, token, secrets) {
			return true
		}
		for _, input := range sensitiveInputs {
			if input != "" && strings.Contains(s, input) {
				return true
			}
		}
		return false
	}
	if metadataContainsSensitive(output.ReportedModel) {
		output.ReportedModel = ""
	}
	if metadataContainsSensitive(output.UpstreamProvider) {
		output.UpstreamProvider = ""
	}
	if metadataContainsSensitive(output.RequestID) {
		output.RequestID = ""
	}
	// Bound output strings and reject any credential reflection in answers,
	// including in authored labels (choice keys, score legend, criteria values).
	answersEncoded, err := json.Marshal(output.Answers)
	var answersValue any
	if err != nil || contract.DecodeJSON(answersEncoded, &answersValue) != nil {
		return contract.Result{
			Error:      "invalid decision output",
			Accounting: buildDecisionAccounting(invocation, "", "", usage, cfg.provider.Protocol),
		}
	}
	if containsCredential(answersValue, token, secrets) {
		return contract.Result{
			Error:      "decision output contains a protected value",
			Accounting: buildDecisionAccounting(invocation, "", "", usage, cfg.provider.Protocol),
		}
	}
	encoded, err := json.Marshal(output)
	var value any
	if err != nil || contract.DecodeJSON(encoded, &value) != nil {
		return contract.Result{
			Error:      "invalid decision output",
			Accounting: buildDecisionAccounting(invocation, "", "", usage, cfg.provider.Protocol),
		}
	}
	result.Outputs[decision.OutputPort] = value

	// Build final per-attempt accounting from parsed usage and model metadata.
	// The reported model and upstream provider are taken from the sanitized output
	// (after credential/sensitive-input stripping).
	result.Accounting = buildDecisionAccounting(invocation, output.ReportedModel, output.UpstreamProvider, usage, cfg.provider.Protocol)
	return result
}

func containsCredential(value any, token string, secrets map[string]string) bool {
	switch value := value.(type) {
	case string:
		if token != "" && strings.Contains(value, token) {
			return true
		}
		for _, secret := range secrets {
			if secret != "" && strings.Contains(value, secret) {
				return true
			}
		}
	case map[string]any:
		for key, child := range value {
			if containsCredential(key, token, secrets) || containsCredential(child, token, secrets) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if containsCredential(child, token, secrets) {
				return true
			}
		}
	}
	return false
}

var errSizeLimit = errors.New("size limit exceeded")

func boundedRead(reader io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err == nil && int64(len(raw)) > limit {
		return nil, errSizeLimit
	}
	return raw, err
}

func transportFailure(invocation *decision.Request, protocol decision.Protocol, err error) contract.Result {
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		// Cancellation: accounting is unknown (request may have been submitted).
		acct := buildTimeoutAccounting(invocation, protocol, "request-cancelled")
		return contract.Result{Error: "decision request cancelled", Accounting: acct}
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		// Timeout: request may have been submitted and charged. No claim that the
		// provider did not process or charge; use unknown token coverage.
		acct := buildTimeoutAccounting(invocation, protocol, "timeout-after-submission")
		return contract.Result{Error: "decision endpoint timed out", Accounting: acct}
	default:
		acct := buildTimeoutAccounting(invocation, protocol, "transport-failure")
		return contract.Result{Error: "decision endpoint communication failed", Accounting: acct}
	}
}

// classifiedFailure builds a result with an availability signal and
// unknown-coverage accounting for confirmed auth/quota failures.
func classifiedFailure(invocation *decision.Request, protocol decision.Protocol, message string, availability *contract.Availability) contract.Result {
	acct := buildTimeoutAccounting(invocation, protocol, "confirmed-auth-failure")
	return contract.Result{Error: message, Availability: availability, Accounting: acct}
}

// failureWithAccounting builds a failure result with unknown-coverage accounting.
// Used for server errors, invalid responses, and other non-auth failures where
// token charges cannot be confirmed.
func failureWithAccounting(invocation *decision.Request, protocol decision.Protocol, message string) contract.Result {
	acct := buildTimeoutAccounting(invocation, protocol, "failed-attempt")
	return contract.Result{Error: message, Accounting: acct}
}

func failure(message string) contract.Result { return contract.Result{Error: message} }
