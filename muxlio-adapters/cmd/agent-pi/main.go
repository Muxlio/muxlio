package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

func main() {
	if adapter.ProbeRequested(os.Args) {
		adapter.RunProbe(runnerChecks(runner)...)
		return
	}
	req, err := adapter.ReadRequestWithManifest(manifest)
	if err != nil {
		adapter.Fail("agent-pi: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	_ = adapter.WriteResponse(execute(ctx, req))
}

func execute(ctx context.Context, req *adapter.Request) adapter.Response {
	fail := func(err error) adapter.Response {
		return adapter.Response{Outputs: map[string]any{}, Error: fmt.Sprintf("agent-pi: %v", err)}
	}
	if !req.HostExecutionAllowed {
		return fail(fmt.Errorf("host execution denied by worker policy"))
	}
	if err := adapter.CheckRunnerEnvironment(req, runner); err != nil {
		return fail(err)
	}
	if err := checkPolicy(req.Authorization); err != nil {
		summary := (*contract.AuthorizationPolicy)(nil).Summary()
		if req.Authorization != nil {
			summary = req.Authorization.Summary()
		}
		adapter.AppendLogChunk("stderr", summary)
		return fail(err)
	}
	args, err := invocationArgs(req.Authorization, req.Params)
	if err != nil {
		return fail(err)
	}
	workDir, err := adapter.WorkingDir(req)
	if err != nil {
		return fail(err)
	}
	for port, decl := range req.Outputs {
		name := decl.Path
		if name == "" {
			name = port
		}
		if err := adapter.ValidateOutputPath(req.WorkDir, name); err != nil {
			return fail(err)
		}
	}

	binary, err := exec.LookPath(runner)
	if err != nil {
		return fail(fmt.Errorf("Pi runner executable is missing from the worker PATH"))
	}
	args, err = adapter.AuthorizeRunner(req, binary, func(_ *contract.AuthorizationPolicy, version string) ([]string, error) {
		if version != supportedVersion {
			return nil, fmt.Errorf("Pi RPC requires Pi %s", supportedVersion)
		}
		return args, nil
	})
	if err != nil {
		return fail(err)
	}
	prompt, err := adapter.ComposePrompt(req)
	if err != nil {
		return fail(err)
	}
	cmd := exec.Command(binary, args...)
	cmd.Dir = workDir
	cmd.Env = adapter.CleanEnvForChild()
	result := runPiRPC(ctx, cmd, prompt)
	if result.err != nil {
		resp := fail(result.err)
		resp.Logs = result.diagnostics
		resp.Availability = result.availability
		resp.FirstOutputAt = result.firstOutputAt
		return resp
	}

	outputs, missing, outputErrors := adapter.CollectOutputs(req)
	if _, declared := req.Outputs["_text"]; !declared {
		outputs["_text"] = map[string]any{"mime": "text/plain", "data": result.text}
	}
	var message string
	if len(missing) > 0 {
		sort.Strings(missing)
		message = "agent-pi: Pi did not write expected output files: " + strings.Join(missing, ", ")
	}
	return adapter.Response{
		Outputs: outputs, OutputErrors: outputErrors, Error: message, Logs: result.diagnostics,
		TurnCompleted: true, FirstOutputAt: result.firstOutputAt,
	}
}
