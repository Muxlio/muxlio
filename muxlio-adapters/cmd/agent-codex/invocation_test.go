package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

func TestNativeInvocation(t *testing.T) {
	for _, version := range []string{"0.169.0", "999.0.0", "", "0.167.0", "0.167.2"} {
		for _, model := range []string{"", "explicit-model", "auto"} {
			args, err := invocationArgs(fixtureAuthorization(), version, model, "/scratch", "--prompt content")
			if err != nil {
				t.Fatal(err)
			}
			found := ""
			for i, arg := range args {
				if arg == "--model" {
					found = args[i+1]
				}
			}
			if found != model {
				t.Fatalf("model %q: %v", model, args)
			}
			if !strings.Contains(strings.Join(args, " "), "/scratch") {
				t.Fatal(args)
			}
		}
	}
}

func TestNativeDefaultsAndModelProvenance(t *testing.T) {
	binary := buildAgentCodex(t)
	for _, tc := range []struct{ model, diagnostic, hint string }{
		{"", "", ""}, {"explicit-model", "", ""},
		{"", "unknown option --headless", "compatible"},
		{"explicit-model", "authentication failed", "login"},
		{"", "permission denied", "operator authorization"},
		{"", "stdout:unknown option --headless", ""},
		{"explicit-model", "stdout:authentication failed", ""},
		{"", "stdout:permission denied", ""},
	} {
		model := tc.model
		t.Run("model="+model+tc.diagnostic, func(t *testing.T) {
			dir := t.TempDir()
			cli := filepath.Join(dir, "codex")
			script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 0.169.0; exit 0; fi\nprintf '%s\\n' \"$@\" > " + dir + "/args\ncat <<'EVENTS'\n{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}\nEVENTS\n"
			if tc.diagnostic != "" {
				redirect := " >&2"
				if strings.HasPrefix(tc.diagnostic, "stdout:") {
					redirect = ""
				}
				script += "echo '" + strings.TrimPrefix(tc.diagnostic, "stdout:") + "'" + redirect + "\nexit 1\n"
			}
			if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			params, _ := json.Marshal(map[string]string{"model": model})
			// Cover an entirely unconfigured adapter as well as an explicit empty model.
			if model == "" && tc.diagnostic == "" {
				params = nil
			}
			input, _ := json.Marshal(adapter.Request{Authorization: fixtureAuthorization(), Executor: "agent/codex", Workspace: dir, WorkDir: dir, Task: "noop", Params: params})
			cmd := exec.Command(binary)
			cmd.Env = append(os.Environ(), "PATH="+dir+":/bin:/usr/bin", "MUXLIO_TEST_UNUSED="+cli)
			cmd.Stdin = strings.NewReader(string(input))
			raw, err := cmd.Output()
			if err != nil {
				t.Fatalf("%v: %s", err, raw)
			}
			var response adapter.Response
			if err := json.Unmarshal(raw, &response); err != nil {
				t.Fatalf("%v: %s", err, raw)
			}
			if (tc.diagnostic != "") != (response.Error != "") {
				t.Fatalf("unexpected attempt error: %q", response.Error)
			}
			if strings.HasPrefix(tc.diagnostic, "stdout:") &&
				(response.Availability != nil || strings.Contains(response.Error, "verify login") || strings.Contains(response.Error, "CLI rejected an invocation flag")) {
				t.Fatalf("unexpected remediation from stdout: %+v", response)
			}
			if tc.hint != "" && !strings.Contains(response.Error, tc.hint) {
				t.Fatalf("missing guidance: %s", raw)
			}
			args, err := os.ReadFile(filepath.Join(dir, "args"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(args), "--model\n") != (model != "") {
				t.Fatalf("model %q: %s", model, args)
			}
			if response.Accounting == nil {
				t.Fatal("missing accounting")
			}
			for _, entry := range response.Accounting.Entries {
				if len(entry.Costs) != 0 {
					t.Fatalf("cost inferred without monetary evidence: %+v", entry)
				}
			}
			zeroReported := false
			for _, entry := range response.Accounting.Entries {
				if entry.Tokens != nil && entry.Tokens.Input.Collected != nil {
					zeroReported = entry.Tokens.Input.Collected.Value == "0"
				}
			}
			if !zeroReported {
				t.Fatalf("reported zero lost: %+v", response.Accounting)
			}
			var requested []string
			for _, m := range response.Accounting.Models {
				if m.Role == "requested" {
					requested = append(requested, m.ID)
					if m.Source != "adapter-params" {
						t.Fatal(m)
					}
				}
				if m.Role == "served" && m.ID == model {
					t.Fatal("request treated as served model")
				}
			}
			var want []string
			if model != "" {
				want = []string{model}
			}
			if !reflect.DeepEqual(requested, want) {
				t.Fatalf("requested=%v want=%v", requested, want)
			}
		})
	}
}

func TestNativeReadinessAcceptsUnpinnedVersionAndChecksLogin(t *testing.T) {
	cli := filepath.Join(t.TempDir(), "runner")
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 999.0.0; else echo 'not logged in'; fi\n"
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	checks := runnerChecks(cli, "status")
	var versionPassed, loginFailed bool
	for _, c := range checks {
		if c.Name == contract.ProbeVersion {
			versionPassed = c.Passed && c.Version == "999.0.0"
		}
		if c.Name == contract.ProbeAuthentication {
			loginFailed = !c.Passed && strings.Contains(c.Message, "login")
		}
	}
	if !versionPassed || !loginFailed {
		t.Fatalf("%+v", checks)
	}
}

func TestCodexAvailabilityUsesRunnerErrors(t *testing.T) {
	binary := buildAgentCodex(t)
	for _, tc := range []struct {
		name, event, reason string
	}{
		{"quota with misleading tool output", `{"type":"turn.failed","error":{"message":"You’ve hit your usage limit. Try again at 7:09 PM."}}`, contract.AvailabilityQuotaExhausted},
		{"authentication", `{"type":"error","message":"authentication failed"}`, contract.AvailabilityAuthenticationFailed},
		{"temporary throttle", `{"type":"error","message":"429 Too Many Requests"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 0.173.0; exit 0; fi\n" +
				"cat <<'EVENTS'\n" +
				`{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"authentication failed"}}` + "\n" +
				tc.event + "\nEVENTS\nexit 1\n"
			if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			input, err := json.Marshal(adapter.Request{Authorization: fixtureAuthorization(), Executor: "agent/codex", Workspace: dir, WorkDir: dir, Task: "noop"})
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(binary)
			cmd.Env = append(os.Environ(), "PATH="+dir+":/bin:/usr/bin")
			cmd.Stdin = strings.NewReader(string(input))
			raw, err := cmd.Output()
			if err != nil {
				t.Fatalf("%v: %s", err, raw)
			}
			var response adapter.Response
			if err := json.Unmarshal(raw, &response); err != nil {
				t.Fatal(err)
			}
			if response.Error == "" {
				t.Fatal("expected a failed attempt")
			}
			if tc.reason != contract.AvailabilityAuthenticationFailed && strings.Contains(response.Error, "verify login") {
				t.Fatalf("misleading login guidance: %s", response.Error)
			}
			if tc.reason == "" {
				if response.Availability != nil {
					t.Fatalf("unexpected block: %+v", response.Availability)
				}
				return
			}
			if response.Availability == nil || response.Availability.Reason != tc.reason || response.Availability.RetryAt != nil {
				t.Fatalf("expected %s without a reset timestamp, got %+v", tc.reason, response.Availability)
			}
		})
	}
}
