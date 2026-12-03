package workers

import (
	"errors"
	"fmt"
	"os"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/diagnostic"
)

type adapterManifest = contract.AdapterManifest

const (
	adapterCapabilityArtifacts  = contract.CapabilityArtifacts
	adapterCapabilityCancel     = contract.CapabilityCancel
	adapterCapabilityProgress   = contract.CapabilityProgress
	adapterCapabilitySession    = contract.CapabilitySession
	adapterCapabilityRemoteTask = contract.CapabilityRemoteTask
)

func loadAdapterManifest(scriptPath string) (*adapterManifest, error) {
	raw, err := os.ReadFile(scriptPath + ".json")
	if os.IsNotExist(err) {
		return contract.ParseManifest(nil)
	}
	if err != nil {
		return nil, fmt.Errorf("read adapter manifest: %w", err)
	}
	return contract.ParseManifest(raw)
}

// CheckAdapterCapabilities rejects unsupported features before starting the adapter.
func CheckAdapterCapabilities(req ExecuteRequest, manifest *adapterManifest) error {
	request := contract.Request{
		Executor: req.Executor, ExecutorVersion: req.ExecutorVersion, Environment: req.Environment,
		ContractVersion: req.ContractVersion, RequiredCapabilities: req.RequiredCapabilities,
		Action: req.Action, OperationAttemptID: req.OperationAttemptID, Effect: req.Effect, IdempotencyKey: req.IdempotencyKey,
		SessionInputs: req.SessionInputs, Session: req.Session, RemoteTask: req.RemoteTask, Params: req.Params, Outputs: req.Outputs,
	}
	err := request.Check(manifest)
	var unsupported *contract.UnsupportedCapabilityError
	if optionalSessionUnavailable(req, manifest) && errors.As(err, &unsupported) && unsupported.Capability == contract.CapabilitySession {
		request.Session = nil
		return request.Check(manifest)
	}
	return err
}

func optionalSessionUnavailable(req ExecuteRequest, manifest *adapterManifest) bool {
	return req.Session != nil && req.Session.Mode == "create" && req.Session.AllowStateless && !manifest.Supports(contract.CapabilitySession)
}

func incompatibleRequirements(req ExecuteRequest, manifest *adapterManifest, cause error) error {
	d := diagnostic.New("MUXLIO_INCOMPATIBLE_REQUIREMENTS", "runtime", cause.Error(), "Select an adapter whose descriptor satisfies the requested contract, versions, and capabilities, or correct the node requirements.")
	d.Requirements = map[string]any{
		"contractVersion": req.ContractVersion, "executorVersion": req.ExecutorVersion,
		"capabilities": req.RequiredCapabilities, "environment": req.Environment,
		"sessionRequested": req.Session != nil, "remoteTaskRequested": req.RemoteTask != nil,
	}
	d.Expected, d.Actual = d.Requirements, manifest
	d.Causes = []diagnostic.Diagnostic{diagnostic.New("MUXLIO_CAUSE", "runtime", cause.Error(), "")}
	return &d
}

// Descriptor exposes the shared contract to registration and coordinator clients.
func (s *ScriptExecutor) Descriptor(executor string) (*contract.AdapterManifest, error) {
	m, err := loadAdapterManifest(s.scriptPath(executor))
	if err != nil {
		return nil, err
	}
	if err := m.Check(executor, "", "", nil); err != nil {
		return nil, err
	}
	return m, nil
}
