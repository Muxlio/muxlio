package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
)

const requestJSON = `{
  "executor":"decision-systemone","executorVersion":"1","hostExecutionAllowed":true,
  "authorization":{"mode":"restricted","network":"allowed","isolation":"native","allowedModels":["test-model","override"]},
  "workspace":"/unused","task":"private task","inputs":{"state":{"value":9007199254740993}},
  "params":{"provider":"typesafe","questions":{"check":{"type":"noul","instructions":"private instructions"}}},
  "outputs":{"decision":{"mime":"application/json"}}
}`

const answerJSON = `{"answers":{"check":{"type":"noul","noul":0.1234567890123456789}}}`

func configure(t *testing.T, endpoint string) {
	t.Helper()
	for key, value := range map[string]string{
		"DECISION_PROVIDER": "typesafe", "DECISION_ENDPOINT": endpoint, "DECISION_MODEL": "test-model",
		"DECISION_AUTH_MODE": "none", "DECISION_CREDENTIAL_ENV": "", "DECISION_OPENROUTER_ROUTING": "",
		"DECISION_OPENROUTER_UPSTREAMS": "",
	} {
		t.Setenv(key, value)
	}
}

func invoke(request string, client *http.Client) contract.Result {
	return run(context.Background(), strings.NewReader(request), client)
}

func TestExecutable(t *testing.T) {
	if os.Getenv("SYSTEMONE_TEST_EXECUTABLE") == "1" {
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
		os.Exit(0)
	}

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, answerJSON)
	}))
	defer server.Close()
	configure(t, server.URL+"/decisions")
	t.Setenv("SYSTEMONE_TEST_EXECUTABLE", "1")
	execute := func(input string, args ...string) []byte {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestExecutable$", "--"}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("executable: %v\n%s", err, output)
		}
		return output
	}
	duplicate := strings.Replace(requestJSON, `"value":9007199254740993`, `"value":1,"value":2`, 1)
	for _, input := range []string{duplicate, requestJSON + "{}"} {
		var result contract.Result
		if out := execute(input); json.Unmarshal(out, &result) != nil || result.Error == "" {
			t.Fatalf("expected failed result, got %s", out)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("invalid stdin reached the provider")
	}
	if _, err := contract.ParseProbeResult(execute("", "--muxlio-probe")); err != nil || requests.Load() != 0 {
		t.Fatalf("probe contacted provider or did not emit evidence: %v", err)
	}
	var result contract.Result
	if out := execute(requestJSON); json.Unmarshal(out, &result) != nil || result.Error != "" || requests.Load() != 1 {
		t.Fatalf("expected one successful POST, got %s", out)
	}
}

func TestPOSTWithVerifiedTLS(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var fields map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
			t.Error(err)
		}
		if r.Method != "POST" || r.URL.Path != "/decisions" || len(fields) != 4 ||
			string(fields["state"]) != `"{\"value\":9007199254740993}"` || string(fields["model"]) != `"override"` ||
			fields["questions"] == nil || string(fields["provider"]) != `{"only":["vendor"],"allow_fallbacks":false}` ||
			r.Header.Get("Authorization") != "Bearer private-token" {
			t.Error("unexpected provider request")
		}
		fmt.Fprint(w, `{"model":"private-token","provider":"private instructions","id":"private task",`+answerJSON[1:])
	}))
	defer server.Close()
	configure(t, server.URL+"/decisions")
	t.Setenv("DECISION_PROVIDER", "openrouter")
	t.Setenv("DECISION_AUTH_MODE", "bearer")
	t.Setenv("DECISION_CREDENTIAL_ENV", "SYSTEMONE_TEST_TOKEN")
	t.Setenv("SYSTEMONE_TEST_TOKEN", "private-token")
	t.Setenv("DECISION_OPENROUTER_UPSTREAMS", `["vendor"]`)
	input := strings.Replace(requestJSON, `"provider":"typesafe"`, `"provider":"openrouter","model":"override"`, 1)

	if result := invoke(input, decisionClient()); result.Error == "" || requests.Load() != 0 {
		t.Fatal("untrusted TLS certificate accepted")
	}
	client := decisionClient()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
	result := invoke(input, client)
	output, err := json.Marshal(result)
	if err != nil || result.Error != "" || requests.Load() != 1 ||
		!bytes.Contains(output, []byte(`0.1234567890123456789`)) || bytes.Contains(output, []byte("private")) {
		t.Fatalf("unexpected sanitized output: %s (%v)", output, err)
	}
}

func TestDenialBeforeNetwork(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()
	for _, tc := range []struct {
		name, old, replacement string
		env                    map[string]string
	}{
		{name: "missing explicit allow", old: `"hostExecutionAllowed":true`, replacement: `"hostExecutionAllowed":false`},
		{name: "missing authorization", old: `"authorization":{`, replacement: `"ignored":{`},
		{name: "worker network denial", old: `"network":"allowed"`, replacement: `"network":"none"`},
		{name: "required isolation", old: `"isolation":"native"`, replacement: `"isolation":"required"`},
		{name: "default model denied", old: `"test-model","override"`, replacement: `"override"`},
		{name: "override denied", old: `"provider":"typesafe"`, replacement: `"provider":"typesafe","model":"denied"`},
		{name: "provider mismatch", old: `"provider":"typesafe"`, replacement: `"provider":"ollama"`},
		{name: "workflow routing", old: `"provider":"typesafe"`, replacement: `"provider":"typesafe","only":["other"]`},
		{name: "workflow endpoint", old: `"provider":"typesafe"`, replacement: `"provider":"typesafe","endpoint":"https://other.invalid"`},
		{name: "unsupported capability", old: `"executorVersion":"1"`, replacement: `"requiredCapabilities":{"usage":"1"}`},
		{name: "missing credential", env: map[string]string{"DECISION_AUTH_MODE": "bearer"}},
		{name: "hosted Ollama", env: map[string]string{"DECISION_PROVIDER": "ollama", "DECISION_ENDPOINT": "https://example.invalid/decisions"}},
		{name: "Ollama cloud alias", env: map[string]string{"DECISION_PROVIDER": "ollama", "DECISION_MODEL": "test-model:cloud"}},
		{name: "routing on a non-gateway profile", env: map[string]string{"DECISION_OPENROUTER_ROUTING": `{"only":["vendor"]}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configure(t, server.URL+"/decisions")
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			input := strings.Replace(requestJSON, tc.old, tc.replacement, 1)
			if result := invoke(input, decisionClient()); result.Error == "" || requests.Load() != 0 {
				t.Fatal("denied invocation attempted network or succeeded")
			}
		})
	}
}

func TestMaliciousEndpoint(t *testing.T) {
	for _, raw := range []string{
		"http://example.invalid/decisions", "http://localhost/decisions", "http://127.0.0.1.evil/decisions",
		"http://127.0.0.1:99999/decisions", "http://127.0.0.1:/decisions", "https://example.invalid",
		"https://private-token@example.invalid/decisions", "https://example.invalid/decisions?",
		"https://example.invalid/decisions#", "https://example.invalid/decisions?private-token",
	} {
		configure(t, raw)
		if _, err := loadConfiguration(); err == nil || strings.Contains(err.Error(), "private-token") {
			t.Fatalf("unsafe endpoint accepted or exposed: %v", err)
		}
	}
}

func TestNoRedirectOrProxy(t *testing.T) {
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
	}))
	defer proxy.Close()
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		t.Setenv(key, proxy.URL)
	}
	t.Setenv("NO_PROXY", "")
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		http.Redirect(w, r, proxy.URL+"/private-token", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	configure(t, server.URL+"/decisions")
	client := decisionClient()
	if client.Transport.(*http.Transport).Proxy == nil {
		t.Fatal("transport must disable ambient proxies")
	}
	result := invoke(requestJSON, client)
	if result.Error != "decision endpoint returned HTTP 307" || posts.Load() != 1 || proxyHits.Load() != 0 {
		t.Fatalf("unexpected redirect or proxy behavior: %+v", result)
	}
}

func TestResponseFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"authentication", 401, "private-token private instructions", "decision authentication failed"},
		{"temporary rate limit", 429, "private-token", "decision endpoint returned HTTP 429"},
		{"malformed", 200, `{"error":"private-token"}`, "invalid decision provider response"},
		{"oversize", 200, strings.Repeat("x", maxResponseBytes+1), "decision response exceeds the size limit"},
		{"reflected credential in answer", 200, `{"answers":{"check":{"type":"choice","choice":"private-token","probabilities":{"private-token":1,"other":0}}}}`, "decision output contains a protected value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer private-token" {
					t.Error("request secret slot was not used")
				}
				w.WriteHeader(tc.status)
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			configure(t, server.URL+"/decisions")
			t.Setenv("DECISION_AUTH_MODE", "bearer")
			input := strings.Replace(requestJSON, `"workspace":"/unused"`, `"secrets":{"decision_api_key":"private-token"}`, 1)
			if tc.name == "reflected credential in answer" {
				input = strings.Replace(input, `"type":"noul"`, `"type":"choice","criteria":{"private-token":"one","other":"two"}`, 1)
			}
			result := invoke(input, decisionClient())
			if result.Error != tc.want || result.Outputs != nil || (result.Availability != nil) != (tc.status == 401) {
				t.Fatalf("unexpected failure: %+v", result)
			}
		})
	}
}

func TestBoundsAndCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer server.Close()
	configure(t, server.URL+"/decisions")
	client := decisionClient()
	client.Transport.(*http.Transport).ResponseHeaderTimeout = 30 * time.Millisecond
	if result := invoke(strings.Repeat("x", maxRequestBytes+1), client); result.Error == "" || len(started) != 0 {
		t.Fatal("oversize stdin was accepted or dispatched")
	}
	t.Setenv("DECISION_PROVIDER", "ollama")
	local := strings.Replace(requestJSON, `"provider":"typesafe"`, `"provider":"ollama"`, 1)
	oversize := strings.Replace(local, `{"value":9007199254740993}`, `"`+strings.Repeat("x", 64<<10)+`"`, 1)
	if result := invoke(oversize, client); result.Error == "" || len(started) != 0 {
		t.Fatal("Ollama limit was exceeded or dispatched")
	}
	t.Setenv("DECISION_PROVIDER", "typesafe")
	if result := invoke(requestJSON, client); result.Error != "decision endpoint timed out" {
		t.Fatalf("unexpected deadline result: %+v", result)
	}
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan contract.Result, 1)
	go func() { finished <- run(ctx, strings.NewReader(requestJSON), decisionClient()) }()
	select {
	case <-started:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("request did not start")
	}
	select {
	case result := <-finished:
		if result.Error != "decision request cancelled" {
			t.Fatalf("unexpected cancellation result: %+v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request did not observe cancellation")
	}
}
