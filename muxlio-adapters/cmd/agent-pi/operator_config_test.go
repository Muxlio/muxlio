package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-adapters/contract"
)

func TestOperatorModelSelectionAllowsConfiguredProviders(t *testing.T) {
	cli, _ := piFakeCLI(t, "adapter")
	auth := fixtureAuthorization()
	auth.AllowedModels = []string{"fixture/fixture-model", "remote/open-weights"}
	for _, params := range []string{
		`{"provider":"fixture","model":"fixture-model"}`,
		`{"provider":"remote","model":"open-weights"}`,
	} {
		resp := runPiAdapter(t, func(r *contract.Request) {
			r.Authorization = auth
			r.Params = json.RawMessage(params)
		}, filepath.Dir(cli))
		if resp.Error != "" {
			t.Fatalf("params=%s error=%q", params, resp.Error)
		}
		if !strings.Contains(resp.Logs, "Pi configured model fixture/fixture-model") {
			t.Fatalf("missing model evidence in logs: %q", resp.Logs)
		}
	}
}

func TestOperatorModelSelectionRejectsUnknownWithoutFallback(t *testing.T) {
	cli, _ := piFakeCLI(t, "adapter")
	auth := fixtureAuthorization()
	auth.AllowedModels = []string{"fixture/fixture-model"}
	resp := runPiAdapter(t, func(r *contract.Request) {
		r.Authorization = auth
		r.Params = json.RawMessage(`{"provider":"cloud","model":"gpt-unknown"}`)
	}, filepath.Dir(cli))
	if resp.Error == "" || !strings.Contains(resp.Error, "denied") {
		t.Fatalf("unknown selection must fail closed: %+v", resp)
	}
}

func TestSecretsOmittedFromDiagnostics(t *testing.T) {
	cli, _ := piFakeCLI(t, "adapter")
	const secret = "operator-super-secret-credential"
	resp := runPiAdapter(t, func(r *contract.Request) {
		r.Authorization = fixtureAuthorization()
		r.Secrets = map[string]string{"token": secret}
	}, filepath.Dir(cli))
	blob := resp.Error + resp.Logs
	if strings.Contains(blob, secret) {
		t.Fatalf("secret leaked into response: %+v", resp)
	}
}