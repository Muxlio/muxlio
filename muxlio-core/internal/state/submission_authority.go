package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

var (
	ErrPrincipalRevoked = errors.New("submitting principal or grant has been revoked")
	ErrAuthorityDenied  = errors.New("operation exceeds operator submission or execution authority")
)

// ExecutionAuthority defines the operator-approved submission and execution
// ceiling for a non-admin principal, AccessGrant, or automation.
// Workflow-requested policies may narrow this ceiling, never expand it.
type ExecutionAuthority struct {
	GrantID                string   `json:"grantId,omitempty"`
	AllowedWorkflowIDs     []string `json:"allowedWorkflowIds,omitempty"`
	AllowedPlanDigests     []string `json:"allowedPlanDigests,omitempty"`
	AllowedWorkspaces      []string `json:"allowedWorkspaces,omitempty"`
	AllowedEnvProfiles     []string `json:"allowedEnvironmentProfiles,omitempty"`
	AllowedCapabilities    []string `json:"allowedCapabilities,omitempty"`
	AllowedSecretHandles   []string `json:"allowedSecretHandles,omitempty"`
	AllowedArtifactDigests []string `json:"allowedArtifactDigests,omitempty"`
	AllowedProfiles        []string `json:"allowedProtectedProfiles,omitempty"`
	MaxTrust               string   `json:"maxTrust,omitempty"`      // "restricted" or "trusted-native"
	MaxNetwork             string   `json:"maxNetwork,omitempty"`    // "none" or "host"
	MaxFilesystem          string   `json:"maxFilesystem,omitempty"` // "scratch", "workspace-read-only", "workspace-write"
}

func dedupSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

// Normalized returns a canonicalized copy of ExecutionAuthority for deterministic
// hashing and comparison.
func (a ExecutionAuthority) Normalized() ExecutionAuthority {
	return ExecutionAuthority{
		GrantID:                strings.TrimSpace(a.GrantID),
		AllowedWorkflowIDs:     dedupSortedStrings(a.AllowedWorkflowIDs),
		AllowedPlanDigests:     dedupSortedStrings(a.AllowedPlanDigests),
		AllowedWorkspaces:      dedupSortedStrings(a.AllowedWorkspaces),
		AllowedEnvProfiles:     dedupSortedStrings(a.AllowedEnvProfiles),
		AllowedCapabilities:    dedupSortedStrings(a.AllowedCapabilities),
		AllowedSecretHandles:   dedupSortedStrings(a.AllowedSecretHandles),
		AllowedArtifactDigests: dedupSortedStrings(a.AllowedArtifactDigests),
		AllowedProfiles:        dedupSortedStrings(a.AllowedProfiles),
		MaxTrust:               strings.TrimSpace(a.MaxTrust),
		MaxNetwork:             strings.TrimSpace(a.MaxNetwork),
		MaxFilesystem:          strings.TrimSpace(a.MaxFilesystem),
	}
}

// Narrow keeps a pinned authority within the current operator grant.
func (a ExecutionAuthority) Narrow(ceiling ExecutionAuthority) (ExecutionAuthority, error) {
	intersect := func(requested, allowed []string) []string {
		set := make(map[string]bool, len(allowed))
		for _, value := range allowed {
			set[value] = true
		}
		var result []string
		for _, value := range requested {
			if set[value] {
				result = append(result, value)
			}
		}
		return result
	}
	a, ceiling = a.Normalized(), ceiling.Normalized()
	a.GrantID = ceiling.GrantID
	a.AllowedWorkflowIDs = intersect(a.AllowedWorkflowIDs, ceiling.AllowedWorkflowIDs)
	a.AllowedPlanDigests = intersect(a.AllowedPlanDigests, ceiling.AllowedPlanDigests)
	a.AllowedWorkspaces = intersect(a.AllowedWorkspaces, ceiling.AllowedWorkspaces)
	a.AllowedEnvProfiles = intersect(a.AllowedEnvProfiles, ceiling.AllowedEnvProfiles)
	a.AllowedCapabilities = intersect(a.AllowedCapabilities, ceiling.AllowedCapabilities)
	a.AllowedSecretHandles = intersect(a.AllowedSecretHandles, ceiling.AllowedSecretHandles)
	a.AllowedArtifactDigests = intersect(a.AllowedArtifactDigests, ceiling.AllowedArtifactDigests)
	a.AllowedProfiles = intersect(a.AllowedProfiles, ceiling.AllowedProfiles)
	for _, policy := range []struct {
		value *string
		max   string
		order []string
	}{
		{&a.MaxTrust, ceiling.MaxTrust, []string{"restricted", "trusted-native", ""}},
		{&a.MaxNetwork, ceiling.MaxNetwork, []string{"none", "host", ""}},
		{&a.MaxFilesystem, ceiling.MaxFilesystem, []string{"scratch", "workspace-read-only", "workspace-write", ""}},
	} {
		rank := make(map[string]int, len(policy.order))
		for i, value := range policy.order {
			rank[value] = i
		}
		req, reqOK := rank[*policy.value]
		maximum, maxOK := rank[policy.max]
		if !reqOK || !maxOK {
			return ExecutionAuthority{}, ErrAuthorityDenied
		}
		if req > maximum {
			*policy.value = policy.max
		}
	}
	return a, nil
}

// PermitsWorkflowDigest reports whether digest is in AllowedPlanDigests.
func (a *ExecutionAuthority) PermitsWorkflowDigest(digest string) bool {
	if a == nil || digest == "" {
		return false
	}
	for _, d := range a.AllowedPlanDigests {
		if strings.TrimSpace(d) == digest {
			return true
		}
	}
	return false
}

// PermitsWorkflowID reports whether id is in AllowedWorkflowIDs.
func (a *ExecutionAuthority) PermitsWorkflowID(id string) bool {
	if a == nil || id == "" {
		return false
	}
	for _, allowed := range a.AllowedWorkflowIDs {
		if strings.TrimSpace(allowed) == id {
			return true
		}
	}
	return false
}

// PermitsProtectedProfile reports whether profile is in AllowedProfiles.
func (a *ExecutionAuthority) PermitsProtectedProfile(profile string) bool {
	if a == nil || profile == "" {
		return false
	}
	for _, allowed := range a.AllowedProfiles {
		if strings.TrimSpace(allowed) == profile {
			return true
		}
	}
	return false
}

// PermitsWorkspace reports whether workspaceID is in AllowedWorkspaces.
func (a *ExecutionAuthority) PermitsWorkspace(workspaceID string) bool {
	if workspaceID == "" {
		return true
	}
	if a == nil {
		return false
	}
	for _, ws := range a.AllowedWorkspaces {
		if strings.TrimSpace(ws) == workspaceID {
			return true
		}
	}
	return false
}

// PermitsEnvironmentProfile reports whether profile is in AllowedEnvProfiles.
func (a *ExecutionAuthority) PermitsEnvironmentProfile(profile string) bool {
	if profile == "" {
		return true
	}
	if a == nil {
		return false
	}
	for _, p := range a.AllowedEnvProfiles {
		if strings.TrimSpace(p) == profile {
			return true
		}
	}
	return false
}

// ComputeAuthRevision derives a deterministic non-secret authorization revision
// pinned on durable runs, attempts, and session compatibility fingerprints.
func ComputeAuthRevision(callerID string, isAdmin bool, auth *ExecutionAuthority) string {
	type payload struct {
		CallerID  string              `json:"callerId"`
		IsAdmin   bool                `json:"isAdmin"`
		Authority *ExecutionAuthority `json:"authority,omitempty"`
	}
	var norm *ExecutionAuthority
	if auth != nil {
		n := auth.Normalized()
		norm = &n
	}
	raw, _ := json.Marshal(payload{
		CallerID:  strings.TrimSpace(callerID),
		IsAdmin:   isAdmin,
		Authority: norm,
	})
	sum := sha256.Sum256(raw)
	return "authrev:sha256:" + hex.EncodeToString(sum[:16])
}

// PrincipalRevocation records an operator revocation of a callerId or grantId.
type PrincipalRevocation struct {
	PrincipalID string    `json:"principalId"`
	ActorID     string    `json:"actorId,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	RevokedAt   time.Time `json:"revokedAt"`
}

// PrincipalAuthorityStore persists operator revocations across restarts.
type PrincipalAuthorityStore interface {
	RevokePrincipal(principalID, actorID, reason string, now time.Time) error
	IsPrincipalRevoked(principalID string) (bool, error)
	ListPrincipalRevocations() ([]PrincipalRevocation, error)
}
