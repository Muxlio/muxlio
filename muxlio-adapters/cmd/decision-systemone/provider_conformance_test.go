package main

// Provider conformance tests qualify Ollama, TypeSafe, and OpenRouter within
// the same System One adapter using provider-specific fixtures and explicit
// configuration.
//
// Mock-based tests run in CI. Live tests are opt-in and skip when the
// endpoint or credentials are absent (set SYSTEMONE_LIVE_<PROVIDER>=1 to
// enable). Hosted provider support is documentation/mock qualified until an
// explicitly authorized live test passes.
//
// Gateway routing (OpenRouter):
// OpenRouter is an alpha endpoint (https://openrouter.ai/api/alpha/decisions)
// that routes to upstream providers. When DECISION_OPENROUTER_UPSTREAMS is
// configured, the adapter sends provider:{"only":[...],"allow_fallbacks":false}
// in the outbound request; without it, no routing object is sent and the
// gateway chooses the upstream. Data egress: state and question text pass
// through the OpenRouter gateway to the upstream provider.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-adapters/decision"
)

// tlsClientWithCert returns a client that trusts the given certificate.
func tlsClientWithCert(cert *x509.Certificate) *http.Client {
	c := decisionClient()
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	c.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
	return c
}

// --- Ollama fixture tests (real captures, plain HTTP loopback) ---

func TestOllamaFixtures(t *testing.T) {
	for _, tc := range []struct {
		name            string
		requestFixture  string
		responseFixture string
		model           string
		validate        func(*testing.T, map[string]any)
	}{
		{
			name:            "mixed questions",
			requestFixture:  "ollama-tev1-mixed.request.json",
			responseFixture: "ollama-tev1-mixed.response.json",
			model:           "tev1:4b-q4_K_M",
			validate: func(t *testing.T, out map[string]any) {
				t.Helper()
				// Ollama: no reportedModel, no requestId, no upstreamProvider
				if _, ok := out["reportedModel"]; ok {
					t.Errorf("Ollama must not expose reportedModel, got %v", out["reportedModel"])
				}
				if _, ok := out["requestId"]; ok {
					t.Errorf("Ollama must not expose requestId, got %v", out["requestId"])
				}
				if _, ok := out["upstreamProvider"]; ok {
					t.Errorf("Ollama must not expose upstreamProvider, got %v", out["upstreamProvider"])
				}
				answers := mustAnswers(t, out)
				if len(answers) != 3 {
					t.Fatalf("expected 3 answers, got %d", len(answers))
				}
				isBug := mustAnswer(t, answers, "is_bug")
				if isBug["type"] != "noul" {
					t.Errorf("is_bug type = %v, want noul", isBug["type"])
				}
				if n, ok := isBug["noul"].(json.Number); !ok || n.String() != "0.943885613462408" {
					t.Errorf("is_bug noul = %v, want 0.943885613462408", isBug["noul"])
				}
				category := mustAnswer(t, answers, "category")
				if category["choice"] != "bug" {
					t.Errorf("category choice = %v, want bug", category["choice"])
				}
				// Choice distributions preserved exactly from capture
				probs, ok := category["probabilities"].(map[string]any)
				if !ok || len(probs) != 4 {
					t.Errorf("expected 4 category probabilities, got %v", category["probabilities"])
				}
				severity := mustAnswer(t, answers, "severity")
				if severity["score"] == nil {
					t.Error("severity score missing")
				}
				// Score legend exactly as captured
				legend, ok := severity["legend"].(map[string]any)
				if !ok || legend["0"] != "Negligible" || legend["4"] != "Critical" {
					t.Errorf("score legend mismatch: %v", legend)
				}
				// Score distributions preserved from capture
				sp, ok := severity["probabilities"].(map[string]any)
				if !ok || len(sp) != 5 {
					t.Errorf("expected 5 severity probabilities, got %v", severity["probabilities"])
				}
			},
		},
		{
			name:            "single question (is_bug)",
			requestFixture:  "ollama-tev1-is_bug.request.json",
			responseFixture: "ollama-tev1-is_bug.response.json",
			model:           "tev1:4b-q4_K_M",
			validate: func(t *testing.T, out map[string]any) {
				t.Helper()
				answers := mustAnswers(t, out)
				if len(answers) != 1 {
					t.Fatalf("expected 1 answer, got %d", len(answers))
				}
				isBug := mustAnswer(t, answers, "is_bug")
				// Exact precision from capture (input_tokens=112, output_tokens=0)
				if n, ok := isBug["noul"].(json.Number); !ok || n.String() != "0.943885613462408" {
					t.Errorf("noul = %v, want 0.943885613462408", isBug["noul"])
				}
			},
		},
		{
			name:            "nonzero output tokens (documentation-derived)",
			requestFixture:  "ollama-tev1-is_bug.request.json",
			responseFixture: "ollama-nonzero-usage.documentation-derived.response.json",
			model:           "other-installed-model",
			validate: func(t *testing.T, out map[string]any) {
				t.Helper()
				// Ollama documents nonzero output_tokens with some models; valid per spec
				if out["requestedModel"] != "other-installed-model" {
					t.Errorf("requestedModel = %v, want other-installed-model", out["requestedModel"])
				}
				// Ollama documents model in response as request name, not independent proof
				if _, ok := out["reportedModel"]; ok {
					t.Errorf("Ollama must not expose reportedModel")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqData := readTestdataFile(t, tc.requestFixture)
			respData := readTestdataFile(t, tc.responseFixture)

			var received []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received, _ = io.ReadAll(r.Body)
				fmt.Fprint(w, respData)
			}))
			defer server.Close()

			configure(t, server.URL+"/v1/systemone")
			t.Setenv("DECISION_PROVIDER", "ollama")
			t.Setenv("DECISION_MODEL", tc.model)
			t.Setenv("DECISION_AUTH_MODE", "none")

			req := buildExecutorEnvelope(t, "ollama", reqData, tc.model)
			result := run(context.Background(), strings.NewReader(req), decisionClient())
			if result.Error != "" {
				t.Fatalf("execution failed: %s", result.Error)
			}

			checkWireFields(t, received, false)
			out := decisionOutput(t, result)
			checkOutputCommon(t, out, "ollama", tc.model)
			tc.validate(t, out)
		})
	}
}

// --- TypeSafe fixture tests (documentation-derived, TLS) ---

func TestTypeSafeFixtures(t *testing.T) {
	for _, tc := range []struct {
		name            string
		requestFixture  string
		responseFixture string
		model           string
		validate        func(*testing.T, map[string]any)
	}{
		{
			name:            "mixed questions (documentation-derived)",
			requestFixture:  "typesafe-mixed.documentation-derived.request.json",
			responseFixture: "typesafe-mixed.documentation-derived.response.json",
			model:           "jev-latest",
			validate: func(t *testing.T, out map[string]any) {
				t.Helper()
				// TypeSafe returns serving model alias
				if out["reportedModel"] != "jev-latest-20261201" {
					t.Errorf("reportedModel = %v, want jev-latest-20261201", out["reportedModel"])
				}
				if _, ok := out["requestId"]; ok {
					t.Errorf("TypeSafe must not expose requestId, got %v", out["requestId"])
				}
				if _, ok := out["upstreamProvider"]; ok {
					t.Errorf("TypeSafe must not expose upstreamProvider, got %v", out["upstreamProvider"])
				}
				answers := mustAnswers(t, out)
				if len(answers) != 3 {
					t.Fatalf("expected 3 answers, got %d", len(answers))
				}
				// noul confidence present
				isBug := mustAnswer(t, answers, "is_bug")
				if isBug["confidence"] == nil {
					t.Error("TypeSafe is_bug should report confidence")
				}
				// Full distributions
				category := mustAnswer(t, answers, "category")
				probs, ok := category["probabilities"].(map[string]any)
				if !ok || len(probs) != 4 {
					t.Errorf("expected 4 category probabilities, got %v", category["probabilities"])
				}
				severity := mustAnswer(t, answers, "severity")
				sp, ok := severity["probabilities"].(map[string]any)
				if !ok || len(sp) != 5 {
					t.Errorf("expected 5 severity probabilities, got %v", severity["probabilities"])
				}
			},
		},
		{
			name:            "per-question refusal (documentation-derived)",
			requestFixture:  "typesafe-mixed.documentation-derived.request.json",
			responseFixture: "typesafe-refusal.documentation-derived.response.json",
			model:           "jev-latest",
			validate: func(t *testing.T, out map[string]any) {
				t.Helper()
				answers := mustAnswers(t, out)
				if len(answers) != 3 {
					t.Fatalf("expected 3 answers, got %d", len(answers))
				}
				// severity refused: only the type field, no score/legend/probabilities
				severity := mustAnswer(t, answers, "severity")
				if severity["type"] != "refusal" {
					t.Errorf("severity type = %v, want refusal", severity["type"])
				}
				if len(severity) != 1 {
					t.Errorf("refusal answer must have only type, got %v", severity)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqData := readTestdataFile(t, tc.requestFixture)
			respData := readTestdataFile(t, tc.responseFixture)

			var received []byte
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received, _ = io.ReadAll(r.Body)
				fmt.Fprint(w, respData)
			}))
			defer server.Close()

			configure(t, server.URL+"/v1/systemone")
			t.Setenv("DECISION_PROVIDER", "typesafe")
			t.Setenv("DECISION_MODEL", tc.model)
			t.Setenv("DECISION_AUTH_MODE", "none")

			req := buildExecutorEnvelope(t, "typesafe", reqData, tc.model)
			result := run(context.Background(), strings.NewReader(req), tlsClientWithCert(server.Certificate()))
			if result.Error != "" {
				t.Fatalf("execution failed: %s", result.Error)
			}

			checkWireFields(t, received, false)
			out := decisionOutput(t, result)
			checkOutputCommon(t, out, "typesafe", tc.model)
			tc.validate(t, out)
		})
	}
}

// --- OpenRouter fixture tests (documentation-derived, TLS) ---

func TestOpenRouterFixtures(t *testing.T) {
	for _, tc := range []struct {
		name            string
		requestFixture  string
		responseFixture string
		model           string
		validate        func(*testing.T, map[string]any)
	}{
		{
			name:            "mixed questions unrestricted (documentation-derived)",
			requestFixture:  "openrouter-mixed-unrestricted.documentation-derived.request.json",
			responseFixture: "openrouter-mixed.documentation-derived.response.json",
			model:           "typesafe/jev-1.14",
			validate: func(t *testing.T, out map[string]any) {
				t.Helper()
				// OpenRouter gateway metadata
				if out["reportedModel"] != "typesafe/jev-1.14" {
					t.Errorf("reportedModel = %v, want typesafe/jev-1.14", out["reportedModel"])
				}
				if out["requestId"] != "gen-dec-01JDOCEXAMPLE" {
					t.Errorf("requestId = %v, want gen-dec-01JDOCEXAMPLE", out["requestId"])
				}
				if out["upstreamProvider"] != "TypeSafe" {
					t.Errorf("upstreamProvider = %v, want TypeSafe", out["upstreamProvider"])
				}
				answers := mustAnswers(t, out)
				// Optional distributions: OpenRouter may omit them
				category := mustAnswer(t, answers, "category")
				if _, ok := category["probabilities"]; ok {
					t.Errorf("category probabilities should be omitted, got %v", category["probabilities"])
				}
				isBug := mustAnswer(t, answers, "is_bug")
				if isBug["confidence"] == nil {
					t.Error("confidence should be present")
				}
				// per-question refusal
				safety := mustAnswer(t, answers, "safety_check")
				if safety["type"] != "refusal" || len(safety) != 1 {
					t.Errorf("safety_check = %v, want refusal-only", safety)
				}
			},
		},
		{
			name:            "null upstream provider metadata (documentation-derived)",
			requestFixture:  "openrouter-mixed-unrestricted.documentation-derived.request.json",
			responseFixture: "openrouter-distributions-null-provider.documentation-derived.response.json",
			model:           "typesafe/jev-1.14",
			validate: func(t *testing.T, out map[string]any) {
				t.Helper()
				// Null provider field in response: upstreamProvider omitted from output
				if _, ok := out["upstreamProvider"]; ok {
					t.Errorf("upstreamProvider must be omitted when null, got %v", out["upstreamProvider"])
				}
				if out["requestId"] != "gen-dec-01JDOCDIST" {
					t.Errorf("requestId = %v, want gen-dec-01JDOCDIST", out["requestId"])
				}
				// Full distributions present in this fixture
				answers := mustAnswers(t, out)
				category := mustAnswer(t, answers, "category")
				probs, ok := category["probabilities"].(map[string]any)
				if !ok || len(probs) != 4 {
					t.Errorf("expected 4 category probabilities, got %v", category["probabilities"])
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqData := readTestdataFile(t, tc.requestFixture)
			respData := readTestdataFile(t, tc.responseFixture)

			var received []byte
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received, _ = io.ReadAll(r.Body)
				fmt.Fprint(w, respData)
			}))
			defer server.Close()

			configure(t, server.URL+"/api/alpha/decisions")
			t.Setenv("DECISION_PROVIDER", "openrouter")
			t.Setenv("DECISION_MODEL", tc.model)
			t.Setenv("DECISION_AUTH_MODE", "none")

			req := buildExecutorEnvelope(t, "openrouter", reqData, tc.model)
			result := run(context.Background(), strings.NewReader(req), tlsClientWithCert(server.Certificate()))
			if result.Error != "" {
				t.Fatalf("execution failed: %s", result.Error)
			}

			checkWireFields(t, received, false)
			out := decisionOutput(t, result)
			checkOutputCommon(t, out, "openrouter", tc.model)
			tc.validate(t, out)
		})
	}
}

// TestOpenRouterOutboundRouting asserts exact outbound JSON for restricted and
// unrestricted calls, and zero HTTP requests on invalid policy or workflow override.
func TestOpenRouterOutboundRouting(t *testing.T) {
	respData := readTestdataFile(t, "openrouter-mixed.documentation-derived.response.json")
	reqData := readTestdataFile(t, "openrouter-mixed-unrestricted.documentation-derived.request.json")

	newTLSServer := func(t *testing.T, capture *[]byte) (*httptest.Server, *http.Client) {
		t.Helper()
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			*capture, _ = io.ReadAll(r.Body)
			fmt.Fprint(w, respData)
		}))
		t.Cleanup(server.Close)
		return server, tlsClientWithCert(server.Certificate())
	}

	t.Run("unrestricted omits routing object", func(t *testing.T) {
		var received []byte
		server, client := newTLSServer(t, &received)
		configure(t, server.URL+"/api/alpha/decisions")
		t.Setenv("DECISION_PROVIDER", "openrouter")
		t.Setenv("DECISION_MODEL", "typesafe/jev-1.14")
		t.Setenv("DECISION_AUTH_MODE", "none")
		// No DECISION_OPENROUTER_UPSTREAMS

		req := buildExecutorEnvelope(t, "openrouter", reqData, "typesafe/jev-1.14")
		result := run(context.Background(), strings.NewReader(req), client)
		if result.Error != "" {
			t.Fatalf("unrestricted failed: %s", result.Error)
		}

		var fields map[string]json.RawMessage
		if err := json.Unmarshal(received, &fields); err != nil {
			t.Fatalf("invalid wire body: %v", err)
		}
		if _, ok := fields["provider"]; ok {
			t.Errorf("unrestricted request must not include provider routing, got %s", fields["provider"])
		}
	})

	t.Run("restricted sends exact routing", func(t *testing.T) {
		var received []byte
		server, client := newTLSServer(t, &received)
		configure(t, server.URL+"/api/alpha/decisions")
		t.Setenv("DECISION_PROVIDER", "openrouter")
		t.Setenv("DECISION_MODEL", "typesafe/jev-1.14")
		t.Setenv("DECISION_AUTH_MODE", "none")
		t.Setenv("DECISION_OPENROUTER_UPSTREAMS", `["typesafe"]`)

		req := buildExecutorEnvelope(t, "openrouter", reqData, "typesafe/jev-1.14")
		result := run(context.Background(), strings.NewReader(req), client)
		if result.Error != "" {
			t.Fatalf("restricted failed: %s", result.Error)
		}

		var fields map[string]json.RawMessage
		if err := json.Unmarshal(received, &fields); err != nil {
			t.Fatalf("invalid wire body: %v", err)
		}
		want := `{"only":["typesafe"],"allow_fallbacks":false}`
		if string(fields["provider"]) != want {
			t.Errorf("provider routing = %s, want %s", fields["provider"], want)
		}
	})

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, req *string)
	}{
		{
			name: "empty upstreams array",
			setup: func(t *testing.T, req *string) {
				t.Setenv("DECISION_OPENROUTER_UPSTREAMS", `[]`)
			},
		},
		{
			name: "invalid upstreams JSON",
			setup: func(t *testing.T, req *string) {
				t.Setenv("DECISION_OPENROUTER_UPSTREAMS", `not-json`)
			},
		},
		{
			name: "workflow routing override rejected",
			setup: func(t *testing.T, req *string) {
				// Inject "only" into params: workflow routing override must be rejected
				*req = strings.Replace(*req, `"provider":"openrouter"`,
					`"provider":"openrouter","only":["typesafe"]`, 1)
			},
		},
	} {
		t.Run("zero requests on "+tc.name, func(t *testing.T) {
			var hitCount int
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hitCount++
				fmt.Fprint(w, respData)
			}))
			defer server.Close()

			configure(t, server.URL+"/api/alpha/decisions")
			t.Setenv("DECISION_PROVIDER", "openrouter")
			t.Setenv("DECISION_MODEL", "typesafe/jev-1.14")
			t.Setenv("DECISION_AUTH_MODE", "none")

			req := buildExecutorEnvelope(t, "openrouter", reqData, "typesafe/jev-1.14")
			if tc.setup != nil {
				tc.setup(t, &req)
			}

			result := run(context.Background(), strings.NewReader(req), tlsClientWithCert(server.Certificate()))
			if result.Error == "" {
				t.Error("expected failure, got success")
			}
			if hitCount != 0 {
				t.Errorf("expected zero HTTP requests on %s, got %d", tc.name, hitCount)
			}
		})
	}
}

// TestOpenRouterUpstreamsParsing validates DECISION_OPENROUTER_UPSTREAMS parsing.
func TestOpenRouterUpstreamsParsing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		value    string
		wantFail bool
	}{
		{"valid single", `["typesafe"]`, false},
		{"valid multiple", `["typesafe","anthropic","openai"]`, false},
		{"empty array", `[]`, true},
		{"not array", `{"only":["typesafe"]}`, true},
		{"null element", `["typesafe",null]`, true},
		{"blank element", `["typesafe",""]`, true},
		{"whitespace element", `["typesafe"," "]`, true},
		{"duplicate", `["typesafe","typesafe"]`, true},
		{"invalid slug too long", `["` + strings.Repeat("x", 129) + `"]`, true},
		{"not JSON", `[typesafe]`, true},
		{"oversize document", strings.Repeat(" ", 16<<10) + `["typesafe"]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			respData := `{"answers":{"check":{"type":"noul","noul":0.5}}}`
			reqData := `{"model":"test-model","state":"text","questions":{"check":{"type":"noul","instructions":"Check"}}}`

			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, respData)
			}))
			defer server.Close()

			configure(t, server.URL+"/api/alpha/decisions")
			t.Setenv("DECISION_PROVIDER", "openrouter")
			t.Setenv("DECISION_MODEL", "test-model")
			t.Setenv("DECISION_AUTH_MODE", "none")
			t.Setenv("DECISION_OPENROUTER_UPSTREAMS", tc.value)

			req := buildExecutorEnvelope(t, "openrouter", reqData, "test-model")
			result := run(context.Background(), strings.NewReader(req), tlsClientWithCert(server.Certificate()))

			if tc.wantFail && result.Error == "" {
				t.Error("expected failure, got success")
			}
			if !tc.wantFail && result.Error != "" {
				t.Errorf("unexpected failure: %s", result.Error)
			}
		})
	}
}

// --- Live integration tests (opt-in, skip when not configured) ---

func TestOllamaLiveIntegration(t *testing.T) {
	if os.Getenv("SYSTEMONE_LIVE_OLLAMA") == "" {
		t.Skip("skipping live Ollama test (set SYSTEMONE_LIVE_OLLAMA=1 to enable)")
	}

	endpoint := os.Getenv("SYSTEMONE_OLLAMA_ENDPOINT")
	if endpoint == "" {
		endpoint = "http://127.0.0.1:11434/v1/systemone"
	}
	model := os.Getenv("SYSTEMONE_OLLAMA_MODEL")
	if model == "" {
		model = "tev1:4b-q4_K_M"
	}

	configure(t, endpoint)
	t.Setenv("DECISION_PROVIDER", "ollama")
	t.Setenv("DECISION_MODEL", model)
	t.Setenv("DECISION_AUTH_MODE", "none")

	reqData := `{"model":"` + model + `","state":"The application crashes when exporting a report.","questions":{"is_bug":{"type":"noul","instructions":"Does this describe a software defect?"}}}`
	req := buildExecutorEnvelope(t, "ollama", reqData, model)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result := run(ctx, strings.NewReader(req), decisionClient())
	if result.Error != "" {
		t.Fatalf("live Ollama request failed: %s", result.Error)
	}

	out := decisionOutput(t, result)
	checkOutputCommon(t, out, "ollama", model)
	isBug := mustAnswer(t, mustAnswers(t, out), "is_bug")
	if isBug["type"] != "noul" || isBug["noul"] == nil {
		t.Errorf("unexpected is_bug answer: %v", isBug)
	}
	if _, ok := out["reportedModel"]; ok {
		t.Errorf("Ollama live: reportedModel must not be exposed")
	}
}

func TestTypeSafeLiveIntegration(t *testing.T) {
	// Hosted support is documentation/mock qualified until an explicitly authorized live test passes.
	if os.Getenv("SYSTEMONE_LIVE_TYPESAFE") == "" {
		t.Skip("skipping live TypeSafe test (set SYSTEMONE_LIVE_TYPESAFE=1 and SYSTEMONE_TYPESAFE_KEY=... to enable)")
	}
	apiKey := os.Getenv("SYSTEMONE_TYPESAFE_KEY")
	if apiKey == "" {
		t.Fatal("SYSTEMONE_TYPESAFE_KEY required for live TypeSafe test")
	}

	endpoint := "https://api.typesafe.ai/v1/systemone"
	model := "jev-latest"

	configure(t, endpoint)
	t.Setenv("DECISION_PROVIDER", "typesafe")
	t.Setenv("DECISION_MODEL", model)
	t.Setenv("DECISION_AUTH_MODE", "bearer")
	t.Setenv("DECISION_CREDENTIAL_ENV", "SYSTEMONE_TYPESAFE_KEY")

	reqData := `{"model":"` + model + `","state":"The application crashes when exporting a report.","questions":{"is_bug":{"type":"noul","instructions":"Does this describe a software defect?"}}}`
	req := buildExecutorEnvelope(t, "typesafe", reqData, model)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result := run(ctx, strings.NewReader(req), decisionClient())
	if result.Error != "" {
		t.Fatalf("live TypeSafe request failed: %s", result.Error)
	}

	out := decisionOutput(t, result)
	checkOutputCommon(t, out, "typesafe", model)
	if out["reportedModel"] == nil {
		t.Error("TypeSafe live: reportedModel should be reported")
	}
}

func TestOpenRouterLiveIntegration(t *testing.T) {
	// Hosted support is documentation/mock qualified until an explicitly authorized live test passes.
	if os.Getenv("SYSTEMONE_LIVE_OPENROUTER") == "" {
		t.Skip("skipping live OpenRouter test (set SYSTEMONE_LIVE_OPENROUTER=1 and SYSTEMONE_OPENROUTER_KEY=... to enable)")
	}
	apiKey := os.Getenv("SYSTEMONE_OPENROUTER_KEY")
	if apiKey == "" {
		t.Fatal("SYSTEMONE_OPENROUTER_KEY required for live OpenRouter test")
	}

	// OpenRouter uses the documented alpha endpoint (not /api/v1/systemone)
	endpoint := "https://openrouter.ai/api/alpha/decisions"
	model := "typesafe/jev-1.14"

	configure(t, endpoint)
	t.Setenv("DECISION_PROVIDER", "openrouter")
	t.Setenv("DECISION_MODEL", model)
	t.Setenv("DECISION_AUTH_MODE", "bearer")
	t.Setenv("DECISION_CREDENTIAL_ENV", "SYSTEMONE_OPENROUTER_KEY")

	reqData := `{"model":"` + model + `","state":"The application crashes when exporting a report.","questions":{"is_bug":{"type":"noul","instructions":"Does this describe a software defect?"}}}`
	req := buildExecutorEnvelope(t, "openrouter", reqData, model)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result := run(ctx, strings.NewReader(req), decisionClient())
	if result.Error != "" {
		t.Fatalf("live OpenRouter request failed: %s", result.Error)
	}

	out := decisionOutput(t, result)
	checkOutputCommon(t, out, "openrouter", model)
	if out["reportedModel"] == nil {
		t.Error("OpenRouter live: reportedModel should be reported")
	}
	if out["requestId"] == nil {
		t.Error("OpenRouter live: requestId should be reported")
	}
}

// --- Test helpers ---

// readTestdataFile reads a file from the testdata directory.
func readTestdataFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// buildExecutorEnvelope wraps a provider wire request (model/state/questions)
// into the adapter executor envelope. Structured state is passed as-is to
// avoid unintended multimodal parts.
func buildExecutorEnvelope(t *testing.T, providerName, wireRequest, model string) string {
	t.Helper()
	var wireFields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(wireRequest), &wireFields); err != nil {
		t.Fatalf("invalid wire request JSON: %v\n%s", err, wireRequest)
	}
	if wireFields["state"] == nil {
		t.Fatal("wire request missing state field")
	}

	envelope := map[string]any{
		"executor":             "decision-systemone",
		"executorVersion":      "1",
		"contractVersion":      "1",
		"hostExecutionAllowed": true,
		"authorization": map[string]any{
			"mode":          "restricted",
			"network":       "allowed",
			"isolation":     "native",
			"allowedModels": []string{model},
		},
		"workspace": "/workspace",
		"task":      "fixture-test",
		"inputs":    map[string]json.RawMessage{"state": wireFields["state"]},
		"params": map[string]any{
			"provider":  providerName,
			"questions": json.RawMessage(wireFields["questions"]),
		},
		"outputs": map[string]any{
			"decision": map[string]string{"mime": "application/json"},
		},
	}

	data, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// checkWireFields verifies the outbound wire body has the required fields.
// If expectRouting is true, it checks that provider routing is present.
func checkWireFields(t *testing.T, body []byte, expectRouting bool) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatalf("invalid wire request body: %v\n%s", err, body)
	}
	for _, f := range []string{"state", "model", "questions"} {
		if fields[f] == nil {
			t.Errorf("wire request missing %q", f)
		}
	}
	if expectRouting {
		if fields["provider"] == nil {
			t.Error("expected provider routing in wire request, got none")
		}
	} else {
		if _, ok := fields["provider"]; ok {
			t.Errorf("unexpected provider routing in wire request: %s", fields["provider"])
		}
	}
}

// decisionOutput extracts and type-asserts the decision output from a result.
func decisionOutput(t *testing.T, result contract.Result) map[string]any {
	t.Helper()
	if result.Outputs == nil {
		t.Fatal("result has no outputs")
	}
	out, ok := result.Outputs[decision.OutputPort].(map[string]any)
	if !ok {
		t.Fatalf("decision output type = %T, want map[string]any", result.Outputs[decision.OutputPort])
	}
	return out
}

// checkOutputCommon verifies the invariant fields of every decision output.
func checkOutputCommon(t *testing.T, out map[string]any, provider, model string) {
	t.Helper()
	if out["version"] != "1" {
		t.Errorf("version = %v, want 1", out["version"])
	}
	if out["provider"] != provider {
		t.Errorf("provider = %v, want %s", out["provider"], provider)
	}
	if out["requestedModel"] != model {
		t.Errorf("requestedModel = %v, want %s", out["requestedModel"], model)
	}
	if out["answers"] == nil {
		t.Error("missing answers")
	}
}

// mustAnswers extracts the answers map from an output.
func mustAnswers(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	answers, ok := out["answers"].(map[string]any)
	if !ok {
		t.Fatalf("answers type = %T, want map[string]any", out["answers"])
	}
	return answers
}

// mustAnswer extracts a named answer from an answers map.
func mustAnswer(t *testing.T, answers map[string]any, name string) map[string]any {
	t.Helper()
	a, ok := answers[name].(map[string]any)
	if !ok {
		t.Fatalf("answer %q type = %T, want map[string]any", name, answers[name])
	}
	return a
}
