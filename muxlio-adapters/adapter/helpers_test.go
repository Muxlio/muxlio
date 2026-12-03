package adapter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-adapters/contract"
)

func TestParseTokenUsageRejectsMixedValidAndInvalidCounts(t *testing.T) {
	for _, raw := range []string{
		`{"input_tokens":-1,"output_tokens":5}`,
		`{"inputTokens":100,"outputTokens":40,"cachedTokens":"many"}`,
	} {
		if got := ParseTokenUsage(json.RawMessage(raw)); got != nil {
			t.Fatalf("invalid usage field must make whole usage unavailable: %s -> %+v", raw, got)
		}
	}
}

func TestParseTokenUsageTreatsNullAsUnavailableField(t *testing.T) {
	got := ParseTokenUsage(json.RawMessage(`{"input_tokens":null,"output_tokens":5}`))
	if got == nil || got.Output != 5 {
		t.Fatalf("null field discarded reported usage: %+v", got)
	}
	if _, ok := got.ReportedInput(); ok {
		t.Fatalf("null input became reported: %+v", got)
	}
}

func TestParseTokenUsageUncachedInputIsMadeInclusive(t *testing.T) {
	got := ParseTokenUsage(json.RawMessage(`{"uncachedInputTokens":100,"outputTokens":40}`))
	if got == nil || got.Output != 40 {
		t.Fatalf("usage = %+v", got)
	}
	if _, ok := got.ReportedInput(); ok {
		t.Fatalf("uncached input without cache reads became inclusive input: %+v", got)
	}
}

func TestParseTokenUsagePreservesPartialFieldAvailability(t *testing.T) {
	got := ParseTokenUsage(json.RawMessage(`{"input_tokens":9}`))
	if got == nil || got.Input != 9 {
		t.Fatalf("partial usage = %+v", got)
	}
	if _, outOK := got.ReportedOutput(); outOK {
		t.Fatalf("missing output became reported zero: %+v", got)
	}
	if _, cachedOK := got.ReportedCached(); cachedOK {
		t.Fatalf("missing fields became reported zero: %+v", got)
	}
	canonical := CollectedTokenMeasures(got, "fixture")
	if canonical.Input.Collected == nil || canonical.Input.Collected.Value != "9" || canonical.Output.Collected != nil || canonical.CacheRead.Collected != nil || canonical.Total.Collected != nil {
		t.Fatalf("partial canonical measures=%+v", canonical)
	}
}

func TestParseTokenUsagePreservesUnavailableAndReportedZero(t *testing.T) {
	for _, raw := range []string{
		`{"input_tokens":null,"output_tokens":null,"cached_input_tokens":null}`,
		`{"input_tokens":-1,"output_tokens":1.5,"cached_input_tokens":"unknown"}`,
	} {
		if got := ParseTokenUsage(json.RawMessage(raw)); got != nil {
			t.Fatalf("invalid or unknown counts became usage: %+v", got)
		}
	}
	if got := ParseTokenUsage(nil); got != nil {
		t.Fatalf("missing usage = %+v, want nil", got)
	}
	if got := ParseTokenUsage(json.RawMessage(`{"other":1}`)); got != nil {
		t.Fatalf("unrecognized usage = %+v, want nil", got)
	}
	got := ParseTokenUsage(json.RawMessage(`{"input_tokens":0,"output_tokens":0,"cached_input_tokens":0}`))
	if got == nil || got.Input != 0 || got.Output != 0 || got.Cached != 0 {
		t.Fatalf("reported zero = %+v", got)
	}
}

func TestParseTokenUsageProviderSummaryFields(t *testing.T) {
	for _, raw := range []string{
		`{"uncachedInputTokens":88,"outputTokens":40,"cacheReadInputTokens":12}`,
		`{"input_tokens":100,"output_tokens":40,"cached":12,"input":88}`,
	} {
		got := ParseTokenUsage(json.RawMessage(raw))
		if got == nil || got.Input != 100 || got.Output != 40 || got.Cached != 12 {
			t.Fatalf("summary %s parsed as %+v", raw, got)
		}
	}
}

func TestParseTokenUsageNormalizesProviderKeys(t *testing.T) {
	got := ParseTokenUsage(json.RawMessage(`{"prompt_token_count":100,"candidates_token_count":40,"cached_content_token_count":12}`))
	if got == nil || got.Input != 100 || got.Output != 40 || got.Cached != 12 {
		t.Fatalf("normalized usage = %+v", got)
	}
}

func TestParseTokenUsageHandlesCamelCaseKeys(t *testing.T) {
	got := ParseTokenUsage(json.RawMessage(`{"inputTokens":100,"outputTokens":40,"cachedTokens":12}`))
	if got == nil || got.Input != 100 || got.Output != 40 || got.Cached != 12 {
		t.Fatalf("camelCase usage = %+v", got)
	}
}

func TestParseTokenUsageHandlesCursorMetadataCamelCase(t *testing.T) {
	got := ParseTokenUsage(json.RawMessage(`{"inputTokens":100,"outputTokens":40,"cacheReadTokens":12}`))
	if got == nil || got.Input != 100 || got.Output != 40 || got.Cached != 12 {
		t.Fatalf("Cursor metadata usage = %+v", got)
	}
}

func TestParseTokenUsageHandlesAntigravityUsage(t *testing.T) {
	got := ParseTokenUsage(json.RawMessage(`{"input_tokens":7171,"output_tokens":95,"thinking_tokens":90,"cache_read_tokens":40,"total_tokens":7266}`))
	if got == nil || got.Input != 7171 || got.Output != 95 || got.Cached != 40 {
		t.Fatalf("Antigravity usage = %+v", got)
	}
}

func TestParseTokenUsageHandlesProviderMetadataCamelCase(t *testing.T) {
	got := ParseTokenUsage(json.RawMessage(`{"promptTokenCount":100,"candidatesTokenCount":40,"cachedContentTokenCount":12}`))
	if got == nil || got.Input != 100 || got.Output != 40 || got.Cached != 12 {
		t.Fatalf("provider metadata usage = %+v", got)
	}
}

// ---- WorkingDir -------------------------------------------------------

func TestWorkingDirFallsBackToWorkspaceWhenNoInput(t *testing.T) {
	dir := t.TempDir()
	req := &Request{Workspace: dir, Inputs: map[string]any{}}
	got, err := WorkingDir(req)
	if err != nil {
		t.Fatal(err)
	}
	// EvalSymlinks may change the path; check it exists and is a directory.
	if info, err := os.Stat(got); err != nil || !info.IsDir() {
		t.Fatalf("expected existing dir, got %q err=%v", got, err)
	}
}

func TestWorkingDirUsesWorkspaceInputString(t *testing.T) {
	dir := t.TempDir()
	workspace := t.TempDir()
	req := &Request{
		Workspace: dir,
		Inputs:    map[string]any{"workspace": workspace},
	}
	got, err := WorkingDir(req)
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(workspace)
	if got != resolved {
		t.Errorf("got %q, want %q", got, resolved)
	}
}

func TestWorkingDirUsesWorkspaceInputMap(t *testing.T) {
	dir := t.TempDir()
	workspace := t.TempDir()
	req := &Request{
		Workspace: dir,
		Inputs: map[string]any{
			"workspace": map[string]any{"data": workspace},
		},
	}
	got, err := WorkingDir(req)
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(workspace)
	if got != resolved {
		t.Errorf("got %q, want %q", got, resolved)
	}
}

func TestWorkingDirIgnoresNonAbsoluteWorkspaceInput(t *testing.T) {
	dir := t.TempDir()
	req := &Request{
		Workspace: dir,
		Inputs:    map[string]any{"workspace": "relative/path"},
	}
	got, err := WorkingDir(req)
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(dir)
	if got != resolved {
		t.Errorf("expected fallback to workspace %q, got %q", resolved, got)
	}
}

// ---- CollectOutputs ---------------------------------------------------

func TestCollectOutputsScalarJSON(t *testing.T) {
	dir := t.TempDir()
	// Write a JSON boolean (the "passed" output from verify).
	if err := os.WriteFile(filepath.Join(dir, "passed"), []byte("true"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := &Request{
		WorkDir: dir,
		Outputs: map[string]OutputDecl{
			"passed": {Mime: "application/json"}, // scalar: no Path
		},
	}
	outputs, missing, _ := CollectOutputs(req)
	if len(missing) != 0 {
		t.Fatalf("unexpected missing: %v", missing)
	}
	if outputs["passed"] != true {
		t.Errorf("passed = %v, want true", outputs["passed"])
	}
}

func TestCollectOutputsScalarString(t *testing.T) {
	dir := t.TempDir()
	// Write a JSON-encoded string (the "path" output from prepare).
	if err := os.WriteFile(filepath.Join(dir, "path"), []byte(`"/srv/muxlio"`), 0o644); err != nil {
		t.Fatal(err)
	}
	req := &Request{
		WorkDir: dir,
		Outputs: map[string]OutputDecl{
			"path": {Mime: "application/json"}, // scalar: no Path
		},
	}
	outputs, missing, _ := CollectOutputs(req)
	if len(missing) != 0 {
		t.Fatalf("unexpected missing: %v", missing)
	}
	if outputs["path"] != "/srv/muxlio" {
		t.Errorf("path = %v, want /srv/muxlio", outputs["path"])
	}
}

func TestCollectOutputsArtifactReturnedAsMap(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("# Notes\nDone."), 0o644); err != nil {
		t.Fatal(err)
	}
	req := &Request{
		WorkDir: dir,
		Outputs: map[string]OutputDecl{
			"notes": {Mime: "text/markdown", Path: "notes.md"}, // artifact: has Path
		},
	}
	outputs, missing, _ := CollectOutputs(req)
	if len(missing) != 0 {
		t.Fatalf("unexpected missing: %v", missing)
	}
	m, ok := outputs["notes"].(map[string]any)
	if !ok {
		t.Fatalf("notes output is not a map: %T", outputs["notes"])
	}
	if m["data"] != "# Notes\nDone." {
		t.Errorf("notes data = %q", m["data"])
	}
}

func TestCollectOutputsMissingFile(t *testing.T) {
	dir := t.TempDir()
	req := &Request{
		WorkDir: dir,
		Outputs: map[string]OutputDecl{
			"report": {Mime: "text/markdown", Path: "report.md"},
		},
	}
	_, missing, _ := CollectOutputs(req)
	if len(missing) != 1 || missing[0] != "report" {
		t.Errorf("expected [report] missing, got %v", missing)
	}
}

// ---- InputContent -----------------------------------------------------

func TestInputContentString(t *testing.T) {
	content, ok := InputContent(t.TempDir(), "hello world")
	if !ok || content != "hello world" {
		t.Errorf("got %q %v", content, ok)
	}
}

func TestInputContentMapData(t *testing.T) {
	content, ok := InputContent(t.TempDir(), map[string]any{"data": "inline text", "mime": "text/plain"})
	if !ok || content != "inline text" {
		t.Errorf("got %q %v", content, ok)
	}
}

func TestInputContentMapPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "review.md")
	if err := os.WriteFile(path, []byte("looks good"), 0o644); err != nil {
		t.Fatal(err)
	}
	content, ok := InputContent(dir, map[string]any{"path": path, "mime": "text/markdown"})
	if !ok || content != "looks good" {
		t.Errorf("got %q %v", content, ok)
	}
}

func TestInputContentConfinesPathsToWorkDir(t *testing.T) {
	workDir, outside := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(workDir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{secret, filepath.Join(workDir, "link"), filepath.Join(workDir, "..", filepath.Base(outside), "secret")} {
		if content, ok := InputContent(workDir, map[string]any{"path": path, "mime": "text/plain"}); ok {
			t.Fatalf("read outside work directory via %s: %q", path, content)
		}
	}
	large := filepath.Join(workDir, "large")
	if err := os.WriteFile(large, make([]byte, MaxCaptureBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := InputContent(workDir, map[string]any{"path": large, "mime": "text/plain"}); ok {
		t.Fatal("oversized input was inlined")
	}
}

func TestInputContentEmpty(t *testing.T) {
	dir := t.TempDir()
	if _, ok := InputContent(dir, ""); ok {
		t.Error("empty string should return false")
	}
	if _, ok := InputContent(dir, map[string]any{}); ok {
		t.Error("empty map should return false")
	}
	if _, ok := InputContent(dir, 42); ok {
		t.Error("int should return false")
	}
}

// ---- ComposePrompt ----------------------------------------------------

func TestComposePromptContainsTask(t *testing.T) {
	req := &Request{
		Task:    "Do the thing.",
		WorkDir: "/tmp/work",
	}
	p, err := ComposePrompt(req)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(p, "Do the thing.") {
		t.Error("prompt missing task text")
	}
	if !contains(p, "/tmp/work") {
		t.Error("prompt missing workDir")
	}
}

func TestComposePromptExpandsFeature(t *testing.T) {
	req := &Request{
		Task:    "Implement feature.",
		WorkDir: "/tmp/work",
		Inputs: map[string]any{
			"feature": map[string]any{
				"id":      "001",
				"feature": "Add pause/resume",
				"context": "Persist loop state.",
			},
		},
	}
	p, err := ComposePrompt(req)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(p, "Add pause/resume") {
		t.Error("prompt missing feature description")
	}
	if !contains(p, "Persist loop state.") {
		t.Error("prompt missing feature context")
	}
}

func TestComposePromptInlinesArtifactInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "notes.md")
	if err := os.WriteFile(path, []byte("Implementation notes here"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := &Request{
		Task:    "Review the implementation.",
		WorkDir: dir,
		Inputs: map[string]any{
			"notes": map[string]any{"path": path, "mime": "text/markdown"},
		},
	}
	p, err := ComposePrompt(req)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(p, "Implementation notes here") {
		t.Error("prompt missing inlined notes content")
	}
}

func TestComposePromptPreservesStructuredAndScalarInputs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.txt")
	if err := os.WriteFile(path, []byte("file bytes must not replace domain fields"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := &Request{
		Task: "Inspect the supplied item.", WorkDir: t.TempDir(),
		Inputs: map[string]any{
			"item":     map[string]any{"id": "fixture", "path": path, "kind": "sample", "data": "domain value"},
			"failures": map[string]any{"passed": false, "exitCode": 7, "stderr": "check failed"},
			"approved": false,
			"count":    0,
			"targets":  []any{"one", "two"},
		},
	}
	prompt, err := ComposePrompt(req)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range req.Inputs {
		encoded, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if !contains(prompt, "--- "+name+" ---\n"+string(encoded)) {
			t.Errorf("input %q was omitted or truncated: %s", name, prompt)
		}
	}
	if contains(prompt, "file bytes must not replace domain fields") {
		t.Fatal("structured input path was mistaken for an artifact")
	}
}

func TestComposePromptListsOutputFiles(t *testing.T) {
	req := &Request{
		Task:    "Do work.",
		WorkDir: "/tmp/work",
		Outputs: map[string]OutputDecl{
			"notes":  {Mime: "text/markdown", Path: "notes.md"}, // artifact
			"passed": {Mime: "application/json"},                // scalar
		},
	}
	p, err := ComposePrompt(req)
	if err != nil {
		t.Fatal(err)
	}
	// Artifact output listed with full path
	if !contains(p, "/tmp/work/notes.md") {
		t.Error("prompt missing artifact output path")
	}
	// Scalar output listed under its port name with JSON guidance
	if !contains(p, "/tmp/work/passed") {
		t.Error("prompt missing scalar output path")
	}
	if !contains(p, "JSON value") {
		t.Error("prompt missing JSON value guidance for scalar output")
	}
	// Scalar and artifact sections are separated
	if !contains(p, "Scalar outputs") {
		t.Error("prompt missing Scalar outputs section")
	}
	if !contains(p, "File artifact outputs") {
		t.Error("prompt missing File artifact outputs section")
	}
}

func TestComposePromptIncludesOutputSchemas(t *testing.T) {
	dossierSchema := json.RawMessage(`{"type":"object","required":["dossier"],"properties":{"dossier":{"type":"string"},"nested":{"type":"object","properties":{"ok":{"type":"boolean"}}}}}`)
	req := &Request{
		Task:    "Build a dossier.",
		WorkDir: "/tmp/work",
		Outputs: map[string]OutputDecl{
			"zeta":    {Mime: "application/json"},
			"dossier": {Mime: "application/json", Schema: dossierSchema},
			"report":  {Mime: "text/markdown", Path: "report.md"},
			"empty":   {Mime: "application/json", Schema: json.RawMessage(`{}`)},
			"absent":  {Mime: "application/json"},
		},
	}
	p, err := ComposePrompt(req)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(p, `port "dossier" → /tmp/work/dossier`) {
		t.Fatalf("missing dossier port path: %s", p)
	}
	if !contains(p, `"required":["dossier"]`) || !contains(p, `"nested"`) {
		t.Fatalf("missing authored schema: %s", p)
	}
	if !contains(p, "not a field inside the JSON value") {
		t.Fatal("missing port-vs-field guidance")
	}
	if !contains(p, `port "report" → /tmp/work/report.md`) {
		t.Fatal("missing file artifact path")
	}
	dossierIdx := strings.Index(p, `port "dossier"`)
	emptyIdx := strings.Index(p, `port "empty"`)
	zetaIdx := strings.Index(p, `port "zeta"`)
	if !(dossierIdx < emptyIdx && emptyIdx < zetaIdx) {
		t.Fatalf("scalar ports not sorted: dossier=%d empty=%d zeta=%d", dossierIdx, emptyIdx, zetaIdx)
	}
	remote := DescribeOutputs(req, false)
	if contains(remote, "/tmp/work") {
		t.Fatal("remote description must not invent local paths")
	}
	if !contains(remote, `"required":["dossier"]`) {
		t.Fatal("remote description must include schema")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 ||
		func() bool {
			for i := 0; i <= len(s)-len(sub); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
			return false
		}())
}

func TestCollectOutputsRejectsProseAsJSONAndPreservesArtifacts(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"approval", "message", "notes.md"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("looks good"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	outputs, missing, invalid := CollectOutputs(&Request{WorkDir: dir, Outputs: map[string]OutputDecl{
		"approval": {Schema: json.RawMessage(`{"type":"boolean"}`)},
		"message":  {Schema: json.RawMessage(`{"type":"string"}`)},
		"absent":   {Schema: json.RawMessage(`{"type":"boolean"}`)},
		"notes":    {Path: "notes.md", Mime: "text/markdown"},
	}})
	if len(missing) != 0 || len(invalid) != 3 || invalid["approval"] == "" || invalid["message"] == "" || invalid["absent"] == "" {
		t.Fatalf("missing=%v invalid=%v", missing, invalid)
	}
	if outputs["approval"] != "looks good" || outputs["notes"].(map[string]any)["data"] != "looks good" {
		t.Fatalf("lost inspectable content: %v", outputs)
	}
}

func TestComposePromptCacheFriendlyPrefixAndResumeDelta(t *testing.T) {
	dir1 := filepath.Join(t.TempDir(), "attempt-1-random-scratch")
	dir2 := filepath.Join(t.TempDir(), "attempt-2-random-scratch")
	if err := os.MkdirAll(dir1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}

	req1 := &Request{
		Task:    "Implement durable logic carefully.",
		WorkDir: dir1,
		NodeID:  "implement_step",
		Inputs: map[string]any{
			"spec": "Large specification text that remains constant across turns.",
			"zeta": map[string]any{"stable": true},
		},
		Outputs: map[string]OutputDecl{
			"summary": {Mime: "application/json"},
		},
	}
	req1Copy := *req1
	req1Copy.WorkDir = dir2
	req1Copy.Inputs = map[string]any{
		"zeta": map[string]any{"stable": true},
		"spec": "Large specification text that remains constant across turns.",
	}

	p1, err := ComposePrompt(req1)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := ComposePrompt(&req1Copy)
	if err != nil {
		t.Fatal(err)
	}

	// Everything up to the scratch Workspace rule must be byte-for-byte identical
	// regardless of input map iteration order or random scratch directory name.
	cut1 := strings.Index(p1, "\n\nWorkspace rule:")
	cut2 := strings.Index(p2, "\n\nWorkspace rule:")
	if cut1 <= 0 || cut1 != cut2 || p1[:cut1] != p2[:cut2] {
		t.Fatalf("prompt prefix is not deterministic across scratch directories:\np1=%q\np2=%q", p1, p2)
	}
	if strings.Index(p1, "Node ID:") < cut1 {
		t.Fatalf("audit Node ID appeared ahead of stable prefix: %q", p1)
	}

	priorDigests := ComputeInputDigests(dir1, req1.Inputs)
	resumeReq := &Request{
		Task:    "Address review feedback.",
		WorkDir: dir2,
		NodeID:  "fix_step",
		Inputs: map[string]any{
			"spec":     "Large specification text that remains constant across turns.",
			"zeta":     map[string]any{"stable": true},
			"feedback": "Fix edge case in validation.",
		},
		Outputs: map[string]OutputDecl{
			"summary": {Mime: "application/json"},
		},
		Session: &contract.SessionRequest{
			Mode:              "resume",
			TurnNumber:        2,
			PriorInputDigests: priorDigests,
		},
	}
	resumedPrompt, err := ComposePrompt(resumeReq)
	if err != nil {
		t.Fatal(err)
	}
	if contains(resumedPrompt, "Large specification text that remains constant across turns.") {
		t.Fatalf("unchanged input was re-inlined verbatim on resumed turn: %q", resumedPrompt)
	}
	if !contains(resumedPrompt, "Fix edge case in validation.") {
		t.Fatalf("changed feedback input missing from resumed prompt: %q", resumedPrompt)
	}
	if !contains(resumedPrompt, "Unchanged inputs retained in session context: spec, zeta") {
		t.Fatalf("unchanged input summary missing from resumed prompt: %q", resumedPrompt)
	}
	if !contains(resumedPrompt, dir2+"/summary") {
		t.Fatalf("updated scratch output contract missing from resumed prompt: %q", resumedPrompt)
	}
}

func TestComposePromptComparesCoordinatorJSONDigests(t *testing.T) {
	// SHA-256 digests of the coordinator's JSON encodings of "stable" and 123.
	req := &Request{
		Inputs:  map[string]any{"stable": "stable", "changed": "123"},
		WorkDir: t.TempDir(),
		Session: &contract.SessionRequest{
			Mode: "resume",
			PriorInputDigests: map[string]string{
				"stable":  "sha256:fc5955c8599edf7d5badc9a7243a3930592b567d700cd6b9c27d750b386f5046",
				"changed": "sha256:a665a45920422f9d417e4867efdc4fb8a04a1f3fff1fa07e998e86f7f7a27ae3",
			},
		},
	}
	prompt, err := ComposePrompt(req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "--- changed ---\n123") ||
		!strings.Contains(prompt, "Unchanged inputs retained in session context: stable") ||
		strings.Contains(prompt, "--- stable ---") {
		t.Fatalf("resume prompt did not distinguish stable text from a changed JSON type: %s", prompt)
	}
}

func TestComposePromptKeepsCurrentHandoffPathsOnResume(t *testing.T) {
	dir := t.TempDir()
	value := strings.Repeat("x", MaxInlineInputBytes+1)
	path := filepath.Join(dir, "current-artifact")
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
	inputs := map[string]any{
		"large":    value,
		"feature":  value,
		"artifact": map[string]any{"path": path, "mime": "text/plain", "digest": "sha256:fixture"},
	}
	req := &Request{
		Inputs: inputs, WorkDir: dir,
		Session: &contract.SessionRequest{Mode: "resume", PriorInputDigests: ComputeInputDigests(dir, inputs)},
	}
	prompt, err := ComposePrompt(req)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{path, filepath.Join(dir, "handoff", "large-"), filepath.Join(dir, "handoff", "feature-")} {
		if !strings.Contains(prompt, want) {
			t.Errorf("current file reference %s missing from prompt: %s", want, prompt)
		}
	}
}

func TestComposePromptRestatesInputPreviouslyHandedOffByAggregateBudget(t *testing.T) {
	value := strings.Repeat("x", MaxInlineInputBytes)
	prior := map[string]any{"a": value, "b": value, "c": value, "d": value, "z": "small stable value"}
	priorDir := t.TempDir()
	priorDigests := ComputeInputDigests(priorDir, prior)
	firstPrompt, err := ComposePrompt(&Request{Inputs: prior, WorkDir: priorDir})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(firstPrompt, "--- z ---\nNOT inlined.") {
		t.Fatal("fixture did not exhaust the prior turn's inline budget")
	}
	prompt, err := ComposePrompt(&Request{
		Inputs: map[string]any{"z": "small stable value"}, WorkDir: t.TempDir(),
		Session: &contract.SessionRequest{Mode: "resume", PriorInputDigests: priorDigests},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "--- z ---\nsmall stable value") {
		t.Fatalf("resume prompt omitted content previously supplied only by path: %s", prompt)
	}
}
