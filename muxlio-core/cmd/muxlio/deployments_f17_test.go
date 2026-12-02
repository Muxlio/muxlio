package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
)

func TestF17CLIManifestLocalCompilePathContainmentSecretRefAndApplyLifecycle(t *testing.T) {
	dir := t.TempDir()
	wfDir := filepath.Join(dir, "workflows")
	secDir := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(secDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Provision project-local tsx runner fixture (matching internal/authoring/authoring_test.go) so authoring.Compile runs offline.
	tsxDist := filepath.Join(dir, "node_modules", "tsx", "dist")
	if err := os.MkdirAll(tsxDist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules", "tsx", "package.json"), []byte(`{"version":"4.23.15"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tsxRunner := `import { pathToFileURL } from 'node:url'; if (process.env.MUXLIO_COMPILE !== '1') process.exit(2); await import('data:text/javascript,' + encodeURIComponent(process.argv[3]));`
	if err := os.WriteFile(filepath.Join(tsxDist, "cli.mjs"), []byte(tsxRunner), 0o600); err != nil {
		t.Fatal(err)
	}

	// Author a generic domain-neutral workflow (record-analysis) using @muxlio/sdk that compiles locally to irVersion "1.0".
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	sdkIndex := filepath.Join(repoRoot, "muxlio-sdk", "dist", "index.js")
	if _, statErr := os.Stat(sdkIndex); statErr != nil {
		t.Skipf("muxlio-sdk dist not built (%v)", statErr)
	}
	jsWorkflow := `import { workflow, task } from ` + jsonString(t, sdkIndex) + `;

export default workflow("record-analysis", {
  inputSchema: {
    type: "object",
    properties: { batchId: { type: "string" } },
    required: ["batchId"],
  },
  build: ({ step, input }) => {
    const res = step("analyze", task({ executor: "service/records", outputs: { summary: {} } }), {
      batchId: input.batchId,
    });
    return { summary: res.summary };
  },
});
`
	if err := os.WriteFile(filepath.Join(wfDir, "analysis.mjs"), []byte(jsWorkflow), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secDir, "trig.secret"), []byte("cli-trigger-secret-012345\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUXLIO_F17_SUB_SECRET", "cli-sub-secret-0123456789")

	// 1. Reject path escape outside manifest directory.
	escapeManifest := filepath.Join(dir, "escape.json")
	_ = os.WriteFile(escapeManifest, []byte(`{
		"version": "1",
		"name": "bad-escape",
		"workflows": [{"id": "wf", "source": "../outside.ts"}]
	}`), 0o644)
	if _, _, err := buildDeploymentWireBundle(escapeManifest, false); err == nil || !strings.Contains(err.Error(), "escapes manifest directory") {
		t.Fatalf("expected path containment error, got %v", err)
	}

	// 2. Reject plaintext secret embedded in manifest JSON.
	plaintextManifest := filepath.Join(dir, "plaintext.json")
	_ = os.WriteFile(plaintextManifest, []byte(`{
		"version": "1",
		"name": "bad-secret",
		"workflows": [{"id": "wf", "source": "workflows/analysis.mjs"}],
		"triggers": [{"id": "t1", "workflowId": "wf", "secret": "0123456789abcdef"}]
	}`), 0o644)
	if _, _, err := buildDeploymentWireBundle(plaintextManifest, false); err == nil || !strings.Contains(err.Error(), "must not embed plaintext secret") {
		t.Fatalf("expected plaintext secret rejection, got %v", err)
	}

	// 3. Valid manifest with TypeScript source + secretFile + secretEnv compiles locally with irVersion "1.0".
	manifestPath := filepath.Join(dir, "muxlio-automations.json")
	validManifest := `{
  "version": "1",
  "name": "analytics-ops",
  "workflows": [
    { "id": "record-analysis", "source": "workflows/analysis.mjs" }
  ],
  "schedules": [
    {
      "id": "hourly-batch",
      "workflowId": "record-analysis",
      "input": { "batchId": "scheduled" },
      "kind": "interval",
      "startAt": "2026-12-01T00:00:00Z",
      "intervalSeconds": 3600,
      "overlap": "skip",
      "maxCatchUp": 1
    }
  ],
  "triggers": [
    {
      "id": "batch-hook",
      "workflowId": "record-analysis",
      "secretFile": "secrets/trig.secret",
      "dedupMode": "event-id",
      "eventIdPointer": "/eventId",
      "inputMapping": { "batchId": "{{/batchId}}" }
    }
  ],
  "subscriptions": [
    {
      "id": "ops-events",
      "target": "https://example.com/ops",
      "payloadMode": "notification",
      "eventTypes": ["run.succeeded"],
      "secretEnv": "MUXLIO_F17_SUB_SECRET"
    }
  ]
}`
	if err := os.WriteFile(manifestPath, []byte(validManifest), 0o644); err != nil {
		t.Fatal(err)
	}

	// Offline CLI validate (no --server) succeeds and verifies irVersion == "1.0"!
	if code := cmdDeployments([]string{"validate", manifestPath, "--json"}, dir, true); code != 0 {
		t.Fatalf("offline validate failed with exit code %d", code)
	}
	bundleNoSec, _, err := buildDeploymentWireBundle(manifestPath, false)
	if err != nil {
		t.Fatal(err)
	}
	rawNoSec, _ := json.Marshal(bundleNoSec)
	if strings.Contains(string(rawNoSec), "cli-trigger-secret") || strings.Contains(string(rawNoSec), "cli-sub-secret") {
		t.Fatalf("diff/validate wire bundle must not include secret values: %s", rawNoSec)
	}
	if !strings.Contains(string(rawNoSec), `"irVersion":"1.0"`) {
		t.Fatalf("expected compiled plan irVersion 1.0, got %s", rawNoSec)
	}

	// 4. End-to-end CLI diff -> apply -> idempotent reapply -> status -> remove against live SQLite coordinator!
	store, err := sqlite.Open(filepath.Join(dir, "coord.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	srv := httptest.NewServer(api.WithAuth(api.NewRouter(store, nil), "admin-secret-token", "worker-token"))
	defer srv.Close()

	commonFlags := []string{"--server", srv.URL, "--token", "admin-secret-token", "--json"}

	if code := cmdDeployments(append([]string{"diff", manifestPath}, commonFlags...), dir, true); code != 0 {
		t.Fatalf("cli diff failed: %d", code)
	}
	if code := cmdDeployments(append([]string{"apply", manifestPath}, commonFlags...), dir, true); code != 0 {
		t.Fatalf("cli apply failed: %d", code)
	}
	dep1, err := store.GetDeployment("analytics-ops")
	if err != nil || dep1.Revision != 1 || dep1.State != "active" {
		t.Fatalf("unexpected deployment after apply: %+v err=%v", dep1, err)
	}
	if trig1, err := store.GetTrigger("batch-hook"); err != nil || !trig1.Enabled {
		t.Fatalf("expected deployed trigger enabled by default: %+v err=%v", trig1, err)
	}
	if sub1, err := store.GetSubscription("ops-events"); err != nil || !sub1.Enabled {
		t.Fatalf("expected deployed subscription enabled by default: %+v err=%v", sub1, err)
	}
	// Reapply is idempotent (revision stays 1).
	if code := cmdDeployments(append([]string{"apply", manifestPath}, commonFlags...), dir, true); code != 0 {
		t.Fatalf("cli reapply failed: %d", code)
	}
	dep2, _ := store.GetDeployment("analytics-ops")
	if dep2.Revision != 1 {
		t.Fatalf("expected idempotent reapply to keep revision 1, got %d", dep2.Revision)
	}
	if code := cmdDeployments(append([]string{"status", "analytics-ops"}, commonFlags...), dir, true); code != 0 {
		t.Fatalf("cli status failed: %d", code)
	}
	if code := cmdDeployments(append([]string{"remove", "analytics-ops"}, commonFlags...), dir, true); code != 0 {
		t.Fatalf("cli remove failed: %d", code)
	}
	dep3, _ := store.GetDeployment("analytics-ops")
	if dep3.State != "archived" {
		t.Fatalf("expected archived state after cli remove, got %+v", dep3)
	}
}
