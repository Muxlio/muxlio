package workers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const ProtectedExecutorPrefix = "protected/"

var (
	ErrInvalidProtectedProfile = errors.New("invalid protected executor profile")
	ErrProtectedTargetDenied   = errors.New("protected invocation target is not permitted by allowlist")
	ErrProtectedBypassDenied   = errors.New("direct invocation of protected executor without an authorized protected profile is forbidden")
	ErrUntrustedExecutable     = errors.New("protected executable failed path or digest verification")
)

// ProtectedTargetRule constrains external destination fields in typed proposals
// independently of JSON Schema validation (F12).
type ProtectedTargetRule struct {
	// Field is a dot-separated path in inputs (e.g. "proposal.target" or "endpoint").
	Field              string   `json:"field"`
	Required           bool     `json:"required,omitempty"`
	AllowedValues      []string `json:"allowedValues,omitempty"`
	AllowedHosts       []string `json:"allowedHosts,omitempty"`
	AllowedURLPrefixes []string `json:"allowedUrlPrefixes,omitempty"`
}

// ProtectedQuotaPolicy bounds invocation count and optional value units.
type ProtectedQuotaPolicy struct {
	MaxPerRun       int    `json:"maxPerRun,omitempty"`
	MaxPerPrincipal int    `json:"maxPerPrincipal,omitempty"`
	ValueField      string `json:"valueField,omitempty"`
	MaxValuePerRun  int64  `json:"maxValuePerRun,omitempty"`
}

// ProtectedApprovalPolicy requires exact-payload-digest and profile-revision
// bound approval through input_requests before dispatching a protected effect.
type ProtectedApprovalPolicy struct {
	Required       bool     `json:"required"`
	Permissions    []string `json:"permissions,omitempty"`
	ExpiresSeconds float64  `json:"expiresSeconds,omitempty"`
}

// ProtectedProfile is an operator-owned privileged operation definition (F12).
// Proposals supply typed data only; fixed adapter/executable, params, and
// secret handles come exclusively from this immutable operator profile.
type ProtectedProfile struct {
	Executor           string                   `json:"executor"`
	ExecutablePath     string                   `json:"executablePath,omitempty"`
	ExecutableSHA256   string                   `json:"executableSha256,omitempty"`
	FixedParams        json.RawMessage          `json:"fixedParams,omitempty"`
	SecretRefs         map[string]string        `json:"secretRefs,omitempty"`
	PlacementLabels    map[string]string        `json:"placementLabels,omitempty"`
	AllowedCallers     []string                 `json:"allowedCallers,omitempty"`
	AllowedPlanDigests []string                 `json:"allowedPlanDigests,omitempty"`
	AllowedWorkflowIDs []string                 `json:"allowedWorkflowIds,omitempty"`
	InputSchema        json.RawMessage          `json:"inputSchema"`
	TargetRules        []ProtectedTargetRule    `json:"targetRules,omitempty"`
	Quota              ProtectedQuotaPolicy     `json:"quota,omitempty"`
	Approval           *ProtectedApprovalPolicy `json:"approval,omitempty"`
	Effect             string                   `json:"effect,omitempty"`
	DirectBypassDenied *bool                    `json:"directBypassDenied,omitempty"`
}

func IsProtectedExecutorName(executor string) (string, bool) {
	if strings.HasPrefix(executor, ProtectedExecutorPrefix) {
		name := strings.TrimSpace(strings.TrimPrefix(executor, ProtectedExecutorPrefix))
		return name, name != ""
	}
	return "", false
}

func (p ProtectedProfile) Normalized() ProtectedProfile {
	out := p
	out.Executor = strings.TrimSpace(out.Executor)
	out.ExecutablePath = strings.TrimSpace(out.ExecutablePath)
	out.ExecutableSHA256 = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(out.ExecutableSHA256), "sha256:")))
	out.Effect = strings.TrimSpace(out.Effect)
	if out.Effect == "" {
		out.Effect = "reconcilable"
	}
	dedup := func(items []string) []string {
		seen := map[string]bool{}
		var res []string
		for _, v := range items {
			v = strings.TrimSpace(v)
			if v != "" && !seen[v] {
				seen[v] = true
				res = append(res, v)
			}
		}
		sort.Strings(res)
		return res
	}
	out.AllowedCallers = dedup(out.AllowedCallers)
	out.AllowedPlanDigests = dedup(out.AllowedPlanDigests)
	out.AllowedWorkflowIDs = dedup(out.AllowedWorkflowIDs)
	if len(out.SecretRefs) > 0 {
		sr := make(map[string]string, len(out.SecretRefs))
		for k, v := range out.SecretRefs {
			if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
				sr[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		out.SecretRefs = sr
	}
	if len(out.PlacementLabels) > 0 {
		pl := make(map[string]string, len(out.PlacementLabels))
		for k, v := range out.PlacementLabels {
			if strings.TrimSpace(k) != "" {
				pl[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		out.PlacementLabels = pl
	}
	return out
}

func (p ProtectedProfile) DeniesDirectBypass() bool {
	if p.DirectBypassDenied == nil {
		return true
	}
	return *p.DirectBypassDenied
}

func (p ProtectedProfile) Validate(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, "/\\ \t\n") {
		return fmt.Errorf("%w: invalid profile name %q", ErrInvalidProtectedProfile, name)
	}
	n := p.Normalized()
	if !n.DeniesDirectBypass() {
		return fmt.Errorf("%w: protected executor %q must block direct invocation", ErrInvalidProtectedProfile, name)
	}
	if n.Executor == "" || IsAnyAgent(n.Executor) || IsAgent(n.Executor) || n.Executor == "command" {
		return fmt.Errorf("%w: profile %q must bind a dedicated concrete non-agent executor (not %q)", ErrInvalidProtectedProfile, name, n.Executor)
	}
	if n.ExecutablePath != "" {
		if !filepath.IsAbs(n.ExecutablePath) || filepath.Clean(n.ExecutablePath) != n.ExecutablePath {
			return fmt.Errorf("%w: profile %q executablePath must be a clean absolute path", ErrInvalidProtectedProfile, name)
		}
	}
	if n.ExecutableSHA256 != "" {
		if digest, err := hex.DecodeString(n.ExecutableSHA256); err != nil || len(digest) != sha256.Size {
			return fmt.Errorf("%w: profile %q executableSha256 must be a 64-hex SHA-256 digest", ErrInvalidProtectedProfile, name)
		}
	}
	if len(n.InputSchema) == 0 || !json.Valid(n.InputSchema) {
		return fmt.Errorf("%w: profile %q requires a valid JSON inputSchema", ErrInvalidProtectedProfile, name)
	}
	if len(n.FixedParams) > 0 && !json.Valid(n.FixedParams) {
		return fmt.Errorf("%w: profile %q fixedParams must be valid JSON", ErrInvalidProtectedProfile, name)
	}
	for i, rule := range n.TargetRules {
		if strings.TrimSpace(rule.Field) == "" {
			return fmt.Errorf("%w: profile %q targetRules[%d] requires field", ErrInvalidProtectedProfile, name, i)
		}
		if len(rule.AllowedValues) == 0 && len(rule.AllowedHosts) == 0 && len(rule.AllowedURLPrefixes) == 0 {
			return fmt.Errorf("%w: profile %q targetRules[%d] (%s) must declare allowedValues, allowedHosts, or allowedUrlPrefixes", ErrInvalidProtectedProfile, name, i, rule.Field)
		}
	}
	if n.Quota.MaxPerRun < 0 || n.Quota.MaxPerPrincipal < 0 || n.Quota.MaxValuePerRun < 0 {
		return fmt.Errorf("%w: profile %q quota limits must be non-negative", ErrInvalidProtectedProfile, name)
	}
	if n.Quota.MaxValuePerRun > 0 && strings.TrimSpace(n.Quota.ValueField) == "" {
		return fmt.Errorf("%w: profile %q quota.maxValuePerRun requires quota.valueField", ErrInvalidProtectedProfile, name)
	}
	if n.Approval != nil && n.Approval.Required && !(n.Approval.ExpiresSeconds > 0 && n.Approval.ExpiresSeconds <= 86400) {
		return fmt.Errorf("%w: profile %q requires approval.expiresSeconds between 0 and 86400", ErrInvalidProtectedProfile, name)
	}
	return nil
}

func ValidateProtectedProfiles(profiles map[string]ProtectedProfile) error {
	for name, prof := range profiles {
		if err := prof.Validate(name); err != nil {
			return err
		}
	}
	return nil
}

func (p ProtectedProfile) Revision() string {
	raw, _ := json.Marshal(p.Normalized())
	sum := sha256.Sum256(raw)
	return "protprof:sha256:" + hex.EncodeToString(sum[:16])
}

func lookupNestedInputField(inputs map[string]any, dotPath string) (any, bool) {
	parts := strings.Split(strings.TrimSpace(dotPath), ".")
	var cur any = inputs
	for _, part := range parts {
		if part == "" {
			return nil, false
		}
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := obj[part]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// ValidateTargetRules enforces external target allowlists on typed inputs before
// any credentials are bound or quotas/approvals are processed.
func (p ProtectedProfile) ValidateTargetRules(inputs map[string]any) error {
	n := p.Normalized()
	for _, rule := range n.TargetRules {
		val, found := lookupNestedInputField(inputs, rule.Field)
		if !found || val == nil {
			if rule.Required {
				return fmt.Errorf("%w: required target field %q is missing", ErrProtectedTargetDenied, rule.Field)
			}
			continue
		}
		strVal, ok := val.(string)
		if !ok {
			return fmt.Errorf("%w: target field %q must be a string", ErrProtectedTargetDenied, rule.Field)
		}
		strVal = strings.TrimSpace(strVal)
		if strVal == "" {
			return fmt.Errorf("%w: target field %q must not be empty", ErrProtectedTargetDenied, rule.Field)
		}
		if len(rule.AllowedValues) > 0 {
			matched := false
			for _, allowed := range rule.AllowedValues {
				if strVal == allowed {
					matched = true
					break
				}
			}
			if !matched {
				return fmt.Errorf("%w: field %q value %q is not in allowlist", ErrProtectedTargetDenied, rule.Field, strVal)
			}
		}
		if len(rule.AllowedHosts) > 0 || len(rule.AllowedURLPrefixes) > 0 {
			u, err := url.Parse(strVal)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
				return fmt.Errorf("%w: field %q must be a clean HTTP(S) URL without userinfo", ErrProtectedTargetDenied, rule.Field)
			}
			cleanPath := filepath.ToSlash(filepath.Clean("/" + u.Path))
			if strings.Contains(u.RawPath, "..") || strings.Contains(u.Path, "..") {
				return fmt.Errorf("%w: field %q URL path must not contain traversal segments", ErrProtectedTargetDenied, rule.Field)
			}
			if len(rule.AllowedHosts) > 0 {
				hostMatched := false
				host := strings.ToLower(u.Hostname())
				for _, ah := range rule.AllowedHosts {
					if host == strings.ToLower(strings.TrimSpace(ah)) {
						hostMatched = true
						break
					}
				}
				if !hostMatched {
					return fmt.Errorf("%w: field %q host %q is not in allowedHosts", ErrProtectedTargetDenied, rule.Field, u.Hostname())
				}
			}
			if len(rule.AllowedURLPrefixes) > 0 {
				normalizedTarget := u.Scheme + "://" + strings.ToLower(u.Host) + cleanPath
				prefixMatched := false
				for _, pfx := range rule.AllowedURLPrefixes {
					pu, pErr := url.Parse(strings.TrimSpace(pfx))
					if pErr != nil {
						continue
					}
					normPfx := pu.Scheme + "://" + strings.ToLower(pu.Host) + filepath.ToSlash(filepath.Clean("/"+pu.Path))
					if normalizedTarget == normPfx || strings.HasPrefix(normalizedTarget, strings.TrimSuffix(normPfx, "/")+"/") {
						prefixMatched = true
						break
					}
				}
				if !prefixMatched {
					return fmt.Errorf("%w: field %q URL %q does not match allowedUrlPrefixes", ErrProtectedTargetDenied, rule.Field, strVal)
				}
			}
		}
	}
	return nil
}

// ExtractQuotaValue extracts an integer quota unit value from inputs when ValueField is set.
func (p ProtectedProfile) ExtractQuotaValue(inputs map[string]any) (int64, error) {
	field := strings.TrimSpace(p.Quota.ValueField)
	if field == "" {
		return 1, nil
	}
	val, found := lookupNestedInputField(inputs, field)
	if !found || val == nil {
		return 0, fmt.Errorf("missing required quota value field %q", field)
	}
	switch v := val.(type) {
	case int:
		if v < 0 {
			return 0, fmt.Errorf("quota value field %q must be non-negative", field)
		}
		return int64(v), nil
	case int64:
		if v < 0 {
			return 0, fmt.Errorf("quota value field %q must be non-negative", field)
		}
		return v, nil
	case float64:
		if v < 0 || math.Trunc(v) != v {
			return 0, fmt.Errorf("quota value field %q must be a non-negative integer", field)
		}
		return int64(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil || n < 0 {
			return 0, fmt.Errorf("quota value field %q must be a non-negative integer", field)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("quota value field %q must be an integer", field)
	}
}

// VerifyTrustedExecutable verifies that execPath is an absolute regular executable
// file NOT located inside any mutable workspace directory, and matches expectedSHA256.
func VerifyTrustedExecutable(execPath, expectedSHA256 string, workspacePaths []string) (string, error) {
	clean := filepath.Clean(strings.TrimSpace(execPath))
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("%w: path %q must be absolute", ErrUntrustedExecutable, execPath)
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("%w: resolving %q: %v", ErrUntrustedExecutable, clean, err)
	}
	for _, ws := range workspacePaths {
		ws = strings.TrimSpace(ws)
		if ws == "" {
			continue
		}
		wsClean := filepath.Clean(ws)
		if wsReal, rErr := filepath.EvalSymlinks(wsClean); rErr == nil {
			wsClean = wsReal
		}
		if resolved == wsClean || strings.HasPrefix(resolved, wsClean+string(filepath.Separator)) {
			return "", fmt.Errorf("%w: executable %q resides inside mutable workspace %q", ErrUntrustedExecutable, resolved, wsClean)
		}
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%w: %q is not a regular executable file", ErrUntrustedExecutable, resolved)
	}
	expected := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(expectedSHA256), "sha256:")))
	if expected != "" {
		f, err := os.Open(resolved)
		if err != nil {
			return "", fmt.Errorf("%w: opening %q: %v", ErrUntrustedExecutable, resolved, err)
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, f)
		f.Close()
		if copyErr != nil {
			return "", fmt.Errorf("%w: hashing %q: %v", ErrUntrustedExecutable, resolved, copyErr)
		}
		got := hex.EncodeToString(h.Sum(nil))
		if got != expected {
			return "", fmt.Errorf("%w: executable %q SHA-256 mismatch (got %s, want %s)", ErrUntrustedExecutable, resolved, got, expected)
		}
	}
	return resolved, nil
}
