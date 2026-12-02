package environments

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

const sandboxOwnerMarkerPath = "/usr/local/share/muxlio/environment-owner"
const sandboxPreparedPath = "\"$HOME/.muxlio/environment-prepared\""

// SBXProvider implements Provider using the host's supported `sbx` CLI.
type SBXProvider struct {
	Binary string // defaults to "sbx"
}

func (p *SBXProvider) bin() string {
	if strings.TrimSpace(p.Binary) != "" {
		return p.Binary
	}
	return "sbx"
}

func (p RuntimeProfile) kitReferences() []string {
	kits := append([]string(nil), p.Kits...)
	if p.MuxlioKitPath != "" && !slices.Contains(kits, p.MuxlioKitPath) {
		kits = append(kits, p.MuxlioKitPath)
	}
	return kits
}

// CheckProfile checks the local backend and credentials without provisioning a sandbox.
func (p *SBXProvider) CheckProfile(ctx context.Context, profile RuntimeProfile) error {
	profile = profile.Normalized()
	if profile.SupervisorIsolation != state.SupervisorIsolationTrustedSandboxOnly {
		return fmt.Errorf("local Docker Sandbox provisioning supports trusted-sandbox-only supervisor isolation")
	}
	if profile.Network.AllowAllEgress {
		return fmt.Errorf("local Docker Sandbox provisioning cannot set a per-sandbox allow-all egress policy")
	}
	for _, executor := range profile.AllowedCapabilities {
		if workers.IsAgent(executor) && profile.ExecutorAuthorization[executor] == nil {
			return fmt.Errorf("managed executor %q requires an operator executorAuthorization policy", executor)
		}
	}
	if _, err := exec.LookPath(p.bin()); err != nil {
		return fmt.Errorf("Docker Sandbox CLI is unavailable: %w", err)
	}
	for executor, binding := range profile.ProviderCredentials {
		if binding.Mode != AuthModeProxyAPIKey {
			return fmt.Errorf("automated credential binding %q for %q has no verified local provisioning path", binding.Mode, executor)
		}
		out, err := exec.CommandContext(ctx, p.bin(), "--no-input", "secret", "ls", "--global", "--service", binding.Provider, "--quiet").Output()
		if err != nil || len(bytes.TrimSpace(out)) == 0 {
			return fmt.Errorf("Docker Sandbox has no available proxy credential for %q (%s)", executor, binding.Provider)
		}
	}
	return nil
}

// An image-layer marker travels with the create operation and survives reboots.
func prepareOwnershipKit(marker string) (string, func(), error) {
	decoded, err := hex.DecodeString(marker)
	if err != nil || len(decoded) != 32 {
		return "", nil, fmt.Errorf("invalid Docker Sandbox ownership proof")
	}
	dir, err := os.MkdirTemp("", "muxlio-ownership-kit-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	descriptor := fmt.Sprintf(`# syntax=docker/sandbox-kit:3
schemaVersion: "3"
kind: mixin
displayName: muxlio-environment-owner
description: Muxlio managed environment ownership
build: |
  # syntax=docker/dockerfile:1
  FROM scratch
  COPY --chmod=0444 <<'EOF' %s
  %s
  EOF
`, sandboxOwnerMarkerPath, marker)
	if err := os.WriteFile(filepath.Join(dir, "kit.yaml"), []byte(descriptor), 0o600); err != nil {
		cleanup()
		return "", nil, err
	}
	return dir, cleanup, nil
}

func (p *SBXProvider) Inspect(ctx context.Context, sandboxName string) (*ProviderResource, error) {
	cmd := exec.CommandContext(ctx, p.bin(), "exec", sandboxName, "sh", "-c", "cat "+sandboxOwnerMarkerPath+" 2>/dev/null || printf '__UNOWNED__'")
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "not found") || strings.Contains(msg, "no such") || strings.Contains(msg, "does not exist") {
			return nil, nil
		}
		return nil, fmt.Errorf("sbx inspect %q: %w (%s)", sandboxName, err, strings.TrimSpace(string(out)))
	}
	marker := strings.TrimSpace(string(out))
	if marker == "__UNOWNED__" {
		marker = ""
	}
	return &ProviderResource{
		ResourceID:      "sbx:" + sandboxName,
		SandboxName:     sandboxName,
		OwnershipMarker: marker,
		Running:         true,
	}, nil
}

func (p *SBXProvider) Create(ctx context.Context, spec CreateSpec) (ProviderResource, error) {
	norm := spec.Profile.Normalized()
	existing, err := p.Inspect(ctx, spec.SandboxName)
	if err != nil {
		return ProviderResource{}, err
	}
	if existing != nil && existing.OwnershipMarker != spec.OwnershipMarker {
		return ProviderResource{}, fmt.Errorf("%w: sandbox %q exists without matching ownership marker", ErrForeignSandbox, spec.SandboxName)
	}

	wsPath := spec.SandboxWorkspacePath
	if wsPath == "" {
		wsPath = norm.SourceMaterialization.WorkspaceRoot
	}

	if existing == nil {
		kit, cleanup, err := prepareOwnershipKit(spec.OwnershipMarker)
		if err != nil {
			return ProviderResource{}, err
		}
		defer cleanup()
		args := []string{"--no-input", "create"}
		if spec.SourceMode == SourceModeClone {
			if spec.HostSourcePath == "" {
				return ProviderResource{}, fmt.Errorf("clone source mode requires an authorized host source path")
			}
			args = append(args, "--clone")
		}
		args = append(args, "--name", spec.SandboxName, norm.BaseWorkload)
		if spec.SourceMode == SourceModeClone {
			args = append(args, spec.HostSourcePath)
		}
		for _, kit := range norm.kitReferences() {
			args = append(args, "--kit", kit)
		}
		args = append(args, "--kit", kit)
		if out, cErr := exec.CommandContext(ctx, p.bin(), args...).CombinedOutput(); cErr != nil {
			return ProviderResource{}, fmt.Errorf("sbx create %q: %w (%s)", spec.SandboxName, cErr, strings.TrimSpace(string(out)))
		}
		created, err := p.Inspect(ctx, spec.SandboxName)
		if err != nil {
			return ProviderResource{}, err
		}
		if created == nil || created.OwnershipMarker != spec.OwnershipMarker {
			return ProviderResource{}, fmt.Errorf("%w: ownership proof missing after sandbox creation", ErrForeignSandbox)
		}
	}

	out, err := exec.CommandContext(ctx, p.bin(), "exec", spec.SandboxName, "sh", "-c", "if test -f "+sandboxPreparedPath+"; then cat "+sandboxPreparedPath+"; fi").CombinedOutput()
	if err != nil {
		return ProviderResource{}, fmt.Errorf("sbx inspect workspace readiness: %w", err)
	}
	preparedPath := strings.TrimSpace(string(out))
	if filepath.IsAbs(preparedPath) {
		wsPath = preparedPath
	} else {
		endpoint, _ := url.Parse(norm.Network.CoordinatorEndpoint)
		hostPort := endpoint.Host
		if strings.HasPrefix(hostPort, "host.docker.internal:") {
			hostPort = "localhost:" + strings.TrimPrefix(hostPort, "host.docker.internal:")
		}
		for _, host := range append([]string{hostPort}, norm.Network.AllowedHosts...) {
			out, err := exec.CommandContext(ctx, p.bin(), "--no-input", "policy", "allow", "network", "--sandbox", spec.SandboxName, host).CombinedOutput()
			if err != nil {
				return ProviderResource{}, fmt.Errorf("sbx sandbox network policy for %q: %w (%s)", host, err, strings.TrimSpace(string(out)))
			}
		}

		// Materialize workspace for empty or snapshot modes (domain-neutral, no Git required).
		if spec.SourceMode == SourceModeClone {
			out, gErr := exec.CommandContext(ctx, p.bin(), "exec", spec.SandboxName, "git", "rev-parse", "--show-toplevel").CombinedOutput()
			wsPath = strings.TrimSpace(string(out))
			if gErr != nil || !filepath.IsAbs(wsPath) {
				return ProviderResource{}, fmt.Errorf("sbx could not locate the authorized cloned workspace")
			}
		} else {
			if out, mErr := exec.CommandContext(ctx, p.bin(), "exec", spec.SandboxName, "mkdir", "-p", wsPath).CombinedOutput(); mErr != nil {
				return ProviderResource{}, fmt.Errorf("sbx mkdir workspace: %w (%s)", mErr, strings.TrimSpace(string(out)))
			}
			if spec.SourceMode == SourceModeSnapshot && spec.HostSourcePath != "" {
				tarBuf, tErr := archiveDirectoryTar(spec.HostSourcePath)
				if tErr != nil {
					return ProviderResource{}, fmt.Errorf("snapshot archive: %w", tErr)
				}
				extractCmd := exec.CommandContext(ctx, p.bin(), "exec", "-i", spec.SandboxName, "tar", "-xf", "-", "-C", wsPath)
				extractCmd.Stdin = bytes.NewReader(tarBuf)
				if out, eErr := extractCmd.CombinedOutput(); eErr != nil {
					return ProviderResource{}, fmt.Errorf("sbx extract snapshot: %w (%s)", eErr, strings.TrimSpace(string(out)))
				}
			}
		}
		prepared := exec.CommandContext(ctx, p.bin(), "exec", "-i", spec.SandboxName, "sh", "-c", `set -e; umask 077; mkdir -p "$HOME/.muxlio"; cat > `+sandboxPreparedPath+`.tmp; mv `+sandboxPreparedPath+`.tmp `+sandboxPreparedPath)
		prepared.Stdin = strings.NewReader(wsPath + "\n")
		if out, err := prepared.CombinedOutput(); err != nil {
			return ProviderResource{}, fmt.Errorf("sbx record prepared workspace: %w (%s)", err, strings.TrimSpace(string(out)))
		}
	}

	// Write worker config.json (zero secrets, proxy-managed placeholders only) and single-use F07 bootstrap token.
	prep, err := BuildPreparationPlan(spec.ProfileName, norm)
	if err != nil {
		return ProviderResource{}, err
	}
	var workerDoc map[string]any
	_ = json.Unmarshal(prep.WorkerConfigJSON, &workerDoc)
	if workerDoc == nil {
		workerDoc = map[string]any{}
	}
	if spec.EnvironmentID != "" && spec.WorkerID != "" && wsPath != "" {
		workerDoc["workspaces"] = map[string]any{
			"__env_ws__:" + spec.EnvironmentID: map[string]any{
				"workerId": spec.WorkerID,
				"path":     wsPath,
			},
		}
	}
	cfgBytes, _ := json.MarshalIndent(workerDoc, "", "  ")
	writeCfg := exec.CommandContext(ctx, p.bin(), "exec", "-i", spec.SandboxName, "sh", "-c", `umask 077; mkdir -p "$HOME/.muxlio"; cat > "$HOME/.muxlio/config.json"`)
	writeCfg.Stdin = bytes.NewReader(cfgBytes)
	if out, wErr := writeCfg.CombinedOutput(); wErr != nil {
		return ProviderResource{}, fmt.Errorf("sbx write worker config: %w (%s)", wErr, strings.TrimSpace(string(out)))
	}

	if spec.BootstrapToken != "" {
		writeTok := exec.CommandContext(ctx, p.bin(), "exec", "-i", spec.SandboxName, "sh", "-c", `umask 077; cat > "$HOME/.muxlio/bootstrap-token"`)
		writeTok.Stdin = strings.NewReader(spec.BootstrapToken + "\n")
		if out, tErr := writeTok.CombinedOutput(); tErr != nil {
			return ProviderResource{}, fmt.Errorf("sbx write bootstrap token: %w (%s)", tErr, strings.TrimSpace(string(out)))
		}
		caps := strings.Join(norm.AllowedCapabilities, ",")
		startScript := `MUXLIO_ENVIRONMENT_ID="$1" nohup "${MUXLIO_BIN:-$HOME/.muxlio/bin/muxlio}" worker start --coordinator "$2" --worker-id "$3" --data-dir "$HOME/.muxlio" --adapters "${MUXLIO_ADAPTERS:-$HOME/.muxlio/adapters}" --bootstrap-token-file "$HOME/.muxlio/bootstrap-token" --capabilities "$4" >/tmp/muxlio-worker.log 2>&1 &`
		if out, sErr := exec.CommandContext(ctx, p.bin(), "exec", spec.SandboxName, "sh", "-c", startScript, "muxlio-worker",
			spec.EnvironmentID, norm.Network.CoordinatorEndpoint, spec.WorkerID, caps).CombinedOutput(); sErr != nil {
			return ProviderResource{}, fmt.Errorf("sbx start worker: %w (%s)", sErr, strings.TrimSpace(string(out)))
		}
	}

	return ProviderResource{
		ResourceID:      "sbx:" + spec.SandboxName,
		SandboxName:     spec.SandboxName,
		OwnershipMarker: spec.OwnershipMarker,
		WorkspacePath:   wsPath,
		Running:         true,
	}, nil
}

func (p *SBXProvider) Destroy(ctx context.Context, sandboxName, expectedOwnershipMarker string) error {
	existing, err := p.Inspect(ctx, sandboxName)
	if err != nil {
		return err
	}
	if existing == nil {
		return nil
	}
	if expectedOwnershipMarker == "" || existing.OwnershipMarker != expectedOwnershipMarker {
		return fmt.Errorf("%w: sandbox %q ownership marker mismatch", ErrForeignSandbox, sandboxName)
	}
	out, err := exec.CommandContext(ctx, p.bin(), "rm", "-f", sandboxName).CombinedOutput()
	if err != nil {
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "not found") || strings.Contains(msg, "no such") {
			return nil
		}
		return fmt.Errorf("sbx rm %q: %w (%s)", sandboxName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func archiveDirectoryTar(srcDir string) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if d.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if d.Type().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			f.Close()
			if copyErr != nil {
				return copyErr
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
