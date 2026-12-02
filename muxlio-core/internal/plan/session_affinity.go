package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/muxlio/muxlio-core/internal/workers"
)

const (
	SessionPolicyReuse    = "reuse"
	SessionPolicyRequired = "required"
	SessionPolicyFresh    = "fresh"
)

var sessionAffinityPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// ValidSessionAffinity reports whether id is a valid symbolic session affinity name.
func ValidSessionAffinity(id string) bool {
	return sessionAffinityPattern.MatchString(id)
}

// ValidSessionPolicy reports whether policy is a supported automatic session policy.
func ValidSessionPolicy(policy string) bool {
	switch policy {
	case "", SessionPolicyReuse, SessionPolicyRequired, SessionPolicyFresh:
		return true
	default:
		return false
	}
}

// SessionAffinitySpec describes the effective automatic session configuration for a node.
type SessionAffinitySpec struct {
	Enabled    bool
	Policy     string
	AffinityID string
	Explicit   bool
}

// LoopSubgraphs returns the set of subgraph names reachable from any loop body.
// Nodes inside these subgraphs may execute repeatedly within the same logical scope.
func LoopSubgraphs(p *Plan) map[string]bool {
	reachable := make(map[string]bool)
	if p == nil {
		return reachable
	}
	var mark func(string)
	mark = func(sgName string) {
		if sgName == "" || reachable[sgName] {
			return
		}
		sg, ok := p.Subgraphs[sgName]
		if !ok {
			return
		}
		reachable[sgName] = true
		for _, node := range sg.Nodes {
			switch node.Kind {
			case KindLoop, KindMap:
				mark(node.BodyRef)
			case KindBranch:
				mark(node.ThenRef)
				mark(node.ElseRef)
			}
		}
	}
	for _, sg := range p.Subgraphs {
		for _, node := range sg.Nodes {
			if node.Kind == KindLoop && node.BodyRef != "" {
				mark(node.BodyRef)
			}
		}
	}
	return reachable
}

func hasParamSessionID(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var params map[string]any
	if json.Unmarshal(raw, &params) != nil {
		return false
	}
	id, ok := params["sessionId"].(string)
	return ok && id != ""
}

// EffectiveSessionSpec resolves whether automatic session continuity applies to node.
// Plans reuse conversations for explicit sessionAffinity, explicit reuse/required
// policies, and repeated activations of loop-reachable agent execute nodes.
func EffectiveSessionSpec(p *Plan, sgName string, node *Node, loopReachable map[string]bool) SessionAffinitySpec {
	if node == nil || node.Kind != KindExecute || p == nil || p.IRVersion == "" {
		return SessionAffinitySpec{}
	}
	if node.Session != nil || node.SessionID != "" || node.RemoteTask != nil || hasParamSessionID(node.Params) {
		return SessionAffinitySpec{}
	}
	if node.SessionPolicy == SessionPolicyFresh {
		return SessionAffinitySpec{Policy: SessionPolicyFresh}
	}
	policy := node.SessionPolicy
	if policy == "" {
		policy = SessionPolicyReuse
	}
	if node.SessionAffinity != "" {
		return SessionAffinitySpec{
			Enabled:    true,
			Policy:     policy,
			AffinityID: "explicit:" + node.SessionAffinity,
			Explicit:   true,
		}
	}
	if node.SessionPolicy != "" || (loopReachable[sgName] && (workers.IsAgent(node.Executor) || workers.IsAnyAgent(node.Executor))) {
		return SessionAffinitySpec{
			Enabled:    true,
			Policy:     policy,
			AffinityID: "node:" + sgName + ":" + node.ID,
		}
	}
	return SessionAffinitySpec{}
}

// SessionLogicalKey identifies one logical conversation within a run.
// Implicit node affinities include loop sites and branch arms.
// Iteration and retry numbers, workers, and timestamps are excluded.
type SessionLogicalKey struct {
	RunID        string   `json:"runId"`
	Namespace    string   `json:"namespace"`
	ItemAncestry []string `json:"itemAncestry,omitempty"`
	AffinityID   string   `json:"affinityId"`
	Key          string   `json:"key"`
}

// ResolveSessionLogicalKey derives the canonical logical key from the activation scope.
func ResolveSessionLogicalKey(runID, rootSubgraph string, scope []string, affinityID string) SessionLogicalKey {
	if rootSubgraph == "" {
		rootSubgraph = "root"
	}
	nsParts := []string{url.PathEscape(rootSubgraph)}
	var items []string
	implicit := strings.HasPrefix(affinityID, "node:")
	for _, part := range scope {
		switch {
		case strings.HasPrefix(part, "child:") || strings.HasPrefix(part, "invoke:"):
			nsParts = append(nsParts, url.PathEscape(part))
		case strings.HasPrefix(part, "map:"):
			items = append(items, url.PathEscape(part))
		case implicit && strings.HasPrefix(part, "loop:"):
			if i := strings.LastIndexByte(part, ':'); i >= len("loop:") {
				nsParts = append(nsParts, url.PathEscape(part[:i]))
			}
		case implicit && strings.HasPrefix(part, "branch:"):
			nsParts = append(nsParts, url.PathEscape(part))
		}
	}
	namespace := strings.Join(nsParts, "/")
	itemsJoined := strings.Join(items, "/")
	key := fmt.Sprintf(
		"v1|run=%s|ns=%s|items=%s|affinity=%s",
		url.PathEscape(runID),
		namespace,
		itemsJoined,
		url.PathEscape(affinityID),
	)
	return SessionLogicalKey{
		RunID:        runID,
		Namespace:    namespace,
		ItemAncestry: items,
		AffinityID:   affinityID,
		Key:          key,
	}
}

// SessionCompatibilityConfig captures non-secret configuration invariants for a session binding.
// Secret values are never accepted or hashed here; only opaque handles and revisions are included.
type SessionCompatibilityConfig struct {
	WorkspaceID          string                   `json:"workspaceId,omitempty"`
	WorkspaceMode        string                   `json:"workspaceMode"`
	WorkspaceDigest      string                   `json:"workspaceDigest,omitempty"`
	ExecutorVersion      string                   `json:"executorVersion,omitempty"`
	ContractVersion      string                   `json:"contractVersion,omitempty"`
	EnvironmentDigest    string                   `json:"environmentDigest,omitempty"`
	RequiredCapabilities map[string]string        `json:"requiredCapabilities,omitempty"`
	PlacementLabels      map[string]string        `json:"placementLabels,omitempty"`
	Model                string                   `json:"model,omitempty"`
	ParamsFingerprint    string                   `json:"paramsFingerprint,omitempty"`
	Policy               *workers.ExecutionPolicy `json:"executionPolicy,omitempty"`
	SecretRefs           map[string]string        `json:"secretRefs,omitempty"`
	AuthRevision         string                   `json:"authRevision,omitempty"`
}

// BuildSessionCompatibilityConfig constructs the non-secret compatibility descriptor for a request.
func BuildSessionCompatibilityConfig(req workers.ExecuteRequest, authRevision string) (SessionCompatibilityConfig, error) {
	mode := req.WorkspaceMode
	if mode == "" {
		mode = "snapshot"
	}
	envDigest := ""
	if req.Environment != nil {
		envDigest = req.Environment.Digest
	}
	model, paramsFP, err := fingerprintSessionParams(req.Params)
	if err != nil {
		return SessionCompatibilityConfig{}, err
	}
	var secretRefs map[string]string
	if len(req.SecretRefs) > 0 {
		secretRefs = make(map[string]string, len(req.SecretRefs))
		for k, v := range req.SecretRefs {
			secretRefs[k] = v
		}
	}
	var reqCaps map[string]string
	if len(req.RequiredCapabilities) > 0 {
		reqCaps = make(map[string]string, len(req.RequiredCapabilities))
		for k, v := range req.RequiredCapabilities {
			reqCaps[k] = v
		}
	}
	var labels map[string]string
	if len(req.PlacementLabels) > 0 {
		labels = make(map[string]string, len(req.PlacementLabels))
		for k, v := range req.PlacementLabels {
			labels[k] = v
		}
	}
	return SessionCompatibilityConfig{
		WorkspaceID:          req.WorkspaceID,
		WorkspaceMode:        mode,
		WorkspaceDigest:      req.WorkspaceDigest,
		ExecutorVersion:      req.ExecutorVersion,
		ContractVersion:      req.ContractVersion,
		EnvironmentDigest:    envDigest,
		RequiredCapabilities: reqCaps,
		PlacementLabels:      labels,
		Model:                model,
		ParamsFingerprint:    paramsFP,
		Policy:               req.Policy,
		SecretRefs:           secretRefs,
		AuthRevision:         authRevision,
	}, nil
}

// Fingerprint computes a deterministic SHA-256 digest of the non-secret compatibility config.
func (c SessionCompatibilityConfig) Fingerprint() (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	var v any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	canon, err := canonicalJSON(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func fingerprintSessionParams(raw json.RawMessage) (model string, digest string, err error) {
	if len(raw) == 0 {
		return "", "", nil
	}
	var parsed map[string]any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		// Non-object params are hashed verbatim in canonical form.
		var anyVal any
		dec2 := json.NewDecoder(strings.NewReader(string(raw)))
		dec2.UseNumber()
		if err2 := dec2.Decode(&anyVal); err2 != nil {
			return "", "", err2
		}
		canon, err2 := canonicalJSON(anyVal)
		if err2 != nil {
			return "", "", err2
		}
		sum := sha256.Sum256(canon)
		return "", "sha256:" + hex.EncodeToString(sum[:]), nil
	}
	if m, ok := parsed["model"].(string); ok {
		model = m
	}
	canon, err := canonicalJSON(parsed)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(canon)
	return model, "sha256:" + hex.EncodeToString(sum[:]), nil
}

func validateSessionAffinities(p *Plan) []ValidationError {
	var errs []ValidationError
	if p == nil {
		return nil
	}

	sgNames := sortedKeys(p.Subgraphs)
	for _, sgName := range sgNames {
		sg := p.Subgraphs[sgName]
		for _, node := range sg.Nodes {
			if node.Kind != KindExecute {
				continue
			}
			if node.SessionAffinity != "" && !ValidSessionAffinity(node.SessionAffinity) {
				errs = append(errs, ValidationError{
					Code:     "MUXLIO_BAD_SESSION_AFFINITY",
					Severity: "error",
					Phase:    "plan",
					Subgraph: sgName,
					NodeID:   node.ID,
					Message:  fmt.Sprintf("invalid sessionAffinity %q", node.SessionAffinity),
					Fix:      "Use 1..128 ASCII letters, digits, '.', '_', ':', or '-' starting with an alphanumeric character.",
				})
			}
			if !ValidSessionPolicy(node.SessionPolicy) {
				errs = append(errs, ValidationError{
					Code:     "MUXLIO_BAD_SESSION_POLICY",
					Severity: "error",
					Phase:    "plan",
					Subgraph: sgName,
					NodeID:   node.ID,
					Message:  fmt.Sprintf("invalid sessionPolicy %q", node.SessionPolicy),
					Fix:      `Set sessionPolicy to "reuse", "required", or "fresh", or omit it.`,
				})
			}
			hasExplicitLegacy := node.Session != nil || node.SessionID != "" || node.RemoteTask != nil || hasParamSessionID(node.Params)
			if (node.SessionAffinity != "" || node.SessionPolicy != "") && hasExplicitLegacy {
				errs = append(errs, ValidationError{
					Code:     "MUXLIO_SESSION_CONFLICT",
					Severity: "error",
					Phase:    "plan",
					Subgraph: sgName,
					NodeID:   node.ID,
					Message:  "automatic sessionAffinity/sessionPolicy cannot be combined with explicit session, sessionId, or remoteTask",
					Fix:      "Use either automatic sessionAffinity/sessionPolicy or an explicit session/remoteTask request, not both.",
				})
			}
			if node.SessionAffinity != "" && node.SessionPolicy == SessionPolicyFresh {
				errs = append(errs, ValidationError{
					Code:     "MUXLIO_SESSION_CONFLICT",
					Severity: "error",
					Phase:    "plan",
					Subgraph: sgName,
					NodeID:   node.ID,
					Message:  `sessionAffinity cannot be combined with sessionPolicy "fresh"`,
					Fix:      `Remove sessionAffinity when opting into stateless "fresh" execution, or use "reuse"/"required".`,
				})
			}
		}

		// Detect ambiguous unordered sibling calls to the same mutating conversation.
		errs = append(errs, validateSubgraphSessionOrder(p, sgName, sg)...)
	}

	// Detect static executor/configuration incompatibility across nodes sharing sessionAffinity.
	errs = append(errs, validateCrossNodeSessionCompatibility(p)...)
	return errs
}

func affinitiesInSameScope(p *Plan, node Node, visited map[string]bool) map[string]bool {
	out := make(map[string]bool)
	if node.Kind == KindExecute && node.SessionAffinity != "" {
		out[node.SessionAffinity] = true
	}
	var nested []string
	switch node.Kind {
	case KindBranch:
		nested = []string{node.ThenRef, node.ElseRef}
	case KindLoop:
		nested = []string{node.BodyRef}
	}
	for _, ref := range nested {
		if ref == "" || visited[ref] {
			continue
		}
		sg, ok := p.Subgraphs[ref]
		if !ok {
			continue
		}
		visited[ref] = true
		for _, child := range sg.Nodes {
			for aff := range affinitiesInSameScope(p, child, visited) {
				out[aff] = true
			}
		}
		delete(visited, ref)
	}
	return out
}

func localNodeDependencies(node Node, localIDs map[string]bool) map[string]bool {
	deps := make(map[string]bool)
	var visitExpr func(*Expr)
	visitExpr = func(e *Expr) {
		if e == nil {
			return
		}
		if e.Op == "ref" && e.Node != "" && localIDs[e.Node] {
			deps[e.Node] = true
		}
		visitExpr(e.Expr)
		visitExpr(e.Left)
		visitExpr(e.Right)
		for _, sub := range e.Fields {
			visitExpr(sub)
		}
		for _, sub := range e.Elements {
			visitExpr(sub)
		}
	}
	for _, b := range node.Inputs {
		if b.Ref != nil && localIDs[b.Ref.Node] {
			deps[b.Ref.Node] = true
		}
		visitExpr(b.Expr)
	}
	visitExpr(node.Items)
	visitExpr(node.Key)
	visitExpr(node.Condition)
	visitExpr(node.While)
	visitExpr(node.InitState)
	delete(deps, node.ID)
	return deps
}

func validateSubgraphSessionOrder(p *Plan, sgName string, sg Subgraph) []ValidationError {
	var errs []ValidationError
	localIDs := make(map[string]bool, len(sg.Nodes))
	for _, n := range sg.Nodes {
		if n.ID != "" {
			localIDs[n.ID] = true
		}
	}
	directDeps := make(map[string]map[string]bool, len(sg.Nodes))
	for _, n := range sg.Nodes {
		directDeps[n.ID] = localNodeDependencies(n, localIDs)
	}
	dependsOn := func(target, prerequisite string) bool {
		seen := make(map[string]bool)
		stack := make([]string, 0, len(directDeps[target]))
		for dep := range directDeps[target] {
			stack = append(stack, dep)
		}
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if cur == prerequisite {
				return true
			}
			if seen[cur] {
				continue
			}
			seen[cur] = true
			for prev := range directDeps[cur] {
				stack = append(stack, prev)
			}
		}
		return false
	}

	affinities := make([]map[string]bool, len(sg.Nodes))
	for i, n := range sg.Nodes {
		affinities[i] = affinitiesInSameScope(p, n, map[string]bool{sgName: true})
	}
	for i := 0; i < len(sg.Nodes); i++ {
		for j := i + 1; j < len(sg.Nodes); j++ {
			a, b := sg.Nodes[i], sg.Nodes[j]
			if a.ID == "" || b.ID == "" {
				continue
			}
			var shared []string
			for aff := range affinities[i] {
				if affinities[j][aff] {
					shared = append(shared, aff)
				}
			}
			sort.Strings(shared)
			for _, aff := range shared {
				if !dependsOn(a.ID, b.ID) && !dependsOn(b.ID, a.ID) {
					errs = append(errs, ValidationError{
						Code:     "MUXLIO_AMBIGUOUS_SESSION_ORDER",
						Severity: "error",
						Phase:    "plan",
						Subgraph: sgName,
						NodeID:   b.ID,
						Message:  fmt.Sprintf("nodes %q and %q share sessionAffinity %q in subgraph %q without an explicit execution order", a.ID, b.ID, aff, sgName),
						Fix:      "Connect the steps through an output binding or an explicit dependency so conversation turns have a deterministic order.",
					})
				}
			}
		}
	}
	return errs
}

func validateCrossNodeSessionCompatibility(p *Plan) []ValidationError {
	type scopedNode struct {
		sgName string
		node   Node
	}
	var groupOrder []string
	groups := make(map[string][]scopedNode)

	var walk func(sgName, scopeID string, stack map[string]bool)
	walk = func(sgName, scopeID string, stack map[string]bool) {
		if stack[sgName] {
			return
		}
		sg, ok := p.Subgraphs[sgName]
		if !ok {
			return
		}
		stack[sgName] = true
		for _, node := range sg.Nodes {
			switch node.Kind {
			case KindExecute:
				if node.SessionAffinity != "" {
					key := scopeID + "|" + node.SessionAffinity
					if _, exists := groups[key]; !exists {
						groupOrder = append(groupOrder, key)
					}
					groups[key] = append(groups[key], scopedNode{sgName: sgName, node: node})
				}
			case KindBranch:
				if node.ThenRef != "" {
					walk(node.ThenRef, scopeID, stack)
				}
				if node.ElseRef != "" {
					walk(node.ElseRef, scopeID, stack)
				}
			case KindLoop:
				if node.BodyRef != "" {
					walk(node.BodyRef, scopeID, stack)
				}
			case KindMap:
				if node.BodyRef != "" {
					walk(node.BodyRef, scopeID+"/map:"+node.ID, stack)
				}
			case KindChild:
				if node.ChildRef != "" {
					walk(node.ChildRef, scopeID+"/child:"+node.ChildRef+":"+node.ID, stack)
				}
			}
		}
		delete(stack, sgName)
	}
	root := p.Root
	if root == "" {
		root = "root"
	}
	walk(root, "root", make(map[string]bool))

	var errs []ValidationError
	for _, key := range groupOrder {
		entries := groups[key]
		var pinnedExec string
		var pinnedFP string
		var firstNodeID string
		for _, entry := range entries {
			n := entry.node
			if n.Executor != "" && !workers.IsAnyAgent(n.Executor) {
				if pinnedExec == "" {
					pinnedExec = n.Executor
				} else if pinnedExec != n.Executor {
					errs = append(errs, ValidationError{
						Code:     "MUXLIO_SESSION_INCOMPATIBLE",
						Severity: "error",
						Phase:    "plan",
						Subgraph: entry.sgName,
						NodeID:   n.ID,
						Message:  fmt.Sprintf("incompatible executors %q and %q sharing sessionAffinity %q", pinnedExec, n.Executor, n.SessionAffinity),
						Fix:      "Use the same executor (or agent/any) or assign distinct sessionAffinity names.",
					})
				}
			}
			var execCfg struct {
				Policy     *workers.ExecutionPolicy `json:"executionPolicy"`
				SecretRefs map[string]string        `json:"secretRefs"`
			}
			if len(n.Params) > 0 {
				_ = json.Unmarshal(n.Params, &execCfg)
			}
			cfg, err := BuildSessionCompatibilityConfig(workers.ExecuteRequest{
				WorkspaceID:          p.WorkspaceID,
				WorkspaceMode:        n.WorkspaceMode,
				WorkspaceDigest:      p.WorkspaceDigest,
				ExecutorVersion:      n.ExecutorVersion,
				ContractVersion:      n.ContractVersion,
				Environment:          n.Environment,
				RequiredCapabilities: n.RequiredCapabilities,
				PlacementLabels:      n.PlacementLabels,
				Params:               n.Params,
				Policy:               execCfg.Policy,
				SecretRefs:           execCfg.SecretRefs,
			}, "")
			if err != nil {
				continue
			}
			fp, err := cfg.Fingerprint()
			if err != nil {
				continue
			}
			if pinnedFP == "" {
				pinnedFP = fp
				firstNodeID = n.ID
			} else if pinnedFP != fp {
				errs = append(errs, ValidationError{
					Code:     "MUXLIO_SESSION_INCOMPATIBLE",
					Severity: "error",
					Phase:    "plan",
					Subgraph: entry.sgName,
					NodeID:   n.ID,
					Message:  fmt.Sprintf("node %q has configuration incompatible with %q for sessionAffinity %q", n.ID, firstNodeID, n.SessionAffinity),
					Fix:      "Keep workspaceMode, model, environment, secretRefs, and executionPolicy identical across steps sharing a sessionAffinity, or use separate sessionAffinity names.",
				})
			}
		}
	}
	return errs
}
