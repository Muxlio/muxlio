package plan

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestEffectiveSessionSpecDefaults(t *testing.T) {
	maxIter := 3
	current := &Plan{
		IRVersion: CurrentIRVersion,
		Name:      "session-spec-test",
		Root:      "root",
		Subgraphs: map[string]Subgraph{
			"root": {
				Nodes: []Node{
					{ID: "single", Kind: KindExecute, Executor: "agent/any"},
					{
						ID:            "loop",
						Kind:          KindLoop,
						While:         &Expr{Op: "literal", Value: json.RawMessage(`true`)},
						MaxIterations: &maxIter,
						BodyRef:       "loop_body",
					},
				},
			},
			"loop_body": {
				Nodes: []Node{
					{ID: "repeat", Kind: KindExecute, Executor: "agent/any"},
					{ID: "fresh_step", Kind: KindExecute, Executor: "agent/any", SessionPolicy: SessionPolicyFresh},
					{ID: "cmd_step", Kind: KindExecute, Executor: "command"},
				},
			},
		},
	}

	currentLoops := LoopSubgraphs(current)
	singleSpec := EffectiveSessionSpec(current, "root", &current.Subgraphs["root"].Nodes[0], currentLoops)
	if singleSpec.Enabled {
		t.Fatalf("single non-loop step without explicit affinity should remain one-shot, got %+v", singleSpec)
	}

	repeatSpec := EffectiveSessionSpec(current, "loop_body", &current.Subgraphs["loop_body"].Nodes[0], currentLoops)
	if !repeatSpec.Enabled || repeatSpec.Policy != SessionPolicyReuse || repeatSpec.AffinityID != "node:loop_body:repeat" {
		t.Fatalf("expected implicit loop node affinity, got %+v", repeatSpec)
	}

	freshSpec := EffectiveSessionSpec(current, "loop_body", &current.Subgraphs["loop_body"].Nodes[1], currentLoops)
	if freshSpec.Enabled || freshSpec.Policy != SessionPolicyFresh {
		t.Fatalf("expected explicit fresh policy to opt out, got %+v", freshSpec)
	}

	cmdSpec := EffectiveSessionSpec(current, "loop_body", &current.Subgraphs["loop_body"].Nodes[2], currentLoops)
	if cmdSpec.Enabled {
		t.Fatalf("non-agent command step in loop without explicit affinity should remain stateless, got %+v", cmdSpec)
	}
}

func TestResolveSessionLogicalKeyIsolationAndReuse(t *testing.T) {
	// Loop iterations and branches within the same map item share the exact logical key.
	implKey := ResolveSessionLogicalKey("run_1", "root", []string{"map:each__0:item-a"}, "explicit:implementer")
	fixIter0 := ResolveSessionLogicalKey("run_1", "root", []string{"map:each__0:item-a", "loop:verify:0", "branch:verify__branch:true"}, "explicit:implementer")
	fixIter1 := ResolveSessionLogicalKey("run_1", "root", []string{"map:each__0:item-a", "loop:verify:1", "branch:verify__branch:true"}, "explicit:implementer")
	if implKey.Key != fixIter0.Key || implKey.Key != fixIter1.Key {
		t.Fatalf("expected implement and fix across loop iterations to share key:\n  impl=%s\n  fix0=%s\n  fix1=%s", implKey.Key, fixIter0.Key, fixIter1.Key)
	}

	// Reviewer in the same item gets a distinct key.
	reviewKey := ResolveSessionLogicalKey("run_1", "root", []string{"map:each__0:item-a"}, "explicit:reviewer")
	if reviewKey.Key == implKey.Key {
		t.Fatalf("reviewer must not share implementer key: %s", reviewKey.Key)
	}

	// Independent collection item gets a distinct key.
	itemBKey := ResolveSessionLogicalKey("run_1", "root", []string{"map:each__0:item-b"}, "explicit:implementer")
	if itemBKey.Key == implKey.Key {
		t.Fatalf("independent map items must not share key: %s", itemBKey.Key)
	}

	// Child invocation isolates namespace even with the same explicit affinity name.
	childKey := ResolveSessionLogicalKey("run_1", "root", []string{"map:each__0:item-a", "child:sub", "invoke:call1"}, "explicit:implementer")
	if childKey.Key == implKey.Key {
		t.Fatalf("child invocation must isolate session namespace: %s", childKey.Key)
	}

	// Different run (e.g. fork) isolates key.
	forkKey := ResolveSessionLogicalKey("run_2", "root", []string{"map:each__0:item-a"}, "explicit:implementer")
	if forkKey.Key == implKey.Key {
		t.Fatalf("distinct runs must not share logical key: %s", forkKey.Key)
	}
}

func TestValidateSessionAffinities(t *testing.T) {
	t.Run("rejects a bare session ID in plan JSON", func(t *testing.T) {
		var p Plan
		err := json.Unmarshal([]byte(`{"subgraphs":{"root":{"nodes":[{"id":"step","kind":"execute","executor":"agent/example","sessionId":"bare-id"}]}}}`), &p)
		if err == nil {
			t.Fatal("plan decoder accepted a bare session ID")
		}
	})
	t.Run("rejects conflict with an explicit session handle", func(t *testing.T) {
		p := &Plan{
			IRVersion: CurrentIRVersion,
			Name:      "conflict",
			Root:      "root",
			Subgraphs: map[string]Subgraph{
				"root": {Nodes: []Node{
					{
						ID:              "a",
						Kind:            KindExecute,
						Executor:        "agent/codex",
						SessionAffinity: "implementer",
						Session:         &contract.SessionRequest{Mode: "create"},
					},
					{
						ID:            "b",
						Kind:          KindExecute,
						Executor:      "agent/codex",
						SessionPolicy: SessionPolicyReuse,
						Session:       &contract.SessionRequest{Mode: "create"},
					},
				}},
			},
		}
		errs := Validate(p)
		if !hasCode(errs, "MUXLIO_SESSION_CONFLICT") {
			t.Fatalf("expected MUXLIO_SESSION_CONFLICT, got %+v", errs)
		}
	})

	t.Run("rejects unordered sibling steps sharing sessionAffinity", func(t *testing.T) {
		p := &Plan{
			IRVersion: CurrentIRVersion,
			Name:      "unordered",
			Root:      "root",
			Subgraphs: map[string]Subgraph{
				"root": {Nodes: []Node{
					{ID: "first", Kind: KindExecute, Executor: "agent/any", SessionAffinity: "writer", Outputs: map[string]OutputDecl{"out": {Path: "a.txt"}}},
					{ID: "second", Kind: KindExecute, Executor: "agent/any", SessionAffinity: "writer", Outputs: map[string]OutputDecl{"out": {Path: "b.txt"}}},
				}},
			},
		}
		errs := Validate(p)
		if !hasCode(errs, "MUXLIO_AMBIGUOUS_SESSION_ORDER") {
			t.Fatalf("expected MUXLIO_AMBIGUOUS_SESSION_ORDER, got %+v", errs)
		}
	})

	t.Run("accepts ordered steps sharing sessionAffinity", func(t *testing.T) {
		p := &Plan{
			IRVersion: CurrentIRVersion,
			Name:      "ordered",
			Root:      "root",
			Subgraphs: map[string]Subgraph{
				"root": {Nodes: []Node{
					{ID: "first", Kind: KindExecute, Executor: "agent/any", SessionAffinity: "writer", Outputs: map[string]OutputDecl{"out": {Path: "a.txt"}}},
					{
						ID:              "second",
						Kind:            KindExecute,
						Executor:        "agent/any",
						SessionAffinity: "writer",
						Inputs:          map[string]Binding{"__after_0": {Ref: &ValueRef{Node: "first", Port: "out"}}},
						Outputs:         map[string]OutputDecl{"out": {Path: "b.txt"}},
					},
				}},
			},
		}
		errs := ErrorsOnly(Validate(p))
		if len(errs) != 0 {
			t.Fatalf("expected ordered sessionAffinity to validate cleanly, got %+v", errs)
		}
	})

	t.Run("rejects incompatible executors or models on shared sessionAffinity", func(t *testing.T) {
		p := &Plan{
			IRVersion: CurrentIRVersion,
			Name:      "incompatible",
			Root:      "root",
			Subgraphs: map[string]Subgraph{
				"root": {Nodes: []Node{
					{ID: "first", Kind: KindExecute, Executor: "agent/codex", SessionAffinity: "writer", Params: json.RawMessage(`{"model":"gpt-5"}`), Outputs: map[string]OutputDecl{"out": {Path: "a.txt"}}},
					{
						ID:              "second",
						Kind:            KindExecute,
						Executor:        "agent/claude",
						SessionAffinity: "writer",
						Params:          json.RawMessage(`{"model":"sonnet"}`),
						Inputs:          map[string]Binding{"__after_0": {Ref: &ValueRef{Node: "first", Port: "out"}}},
					},
				}},
			},
		}
		errs := Validate(p)
		if !hasCode(errs, "MUXLIO_SESSION_INCOMPATIBLE") {
			t.Fatalf("expected MUXLIO_SESSION_INCOMPATIBLE, got %+v", errs)
		}
	})
}

func TestSessionCompatibilityFingerprintNeverIncludesSecretValues(t *testing.T) {
	req := workers.ExecuteRequest{
		WorkspaceID:   "project-a",
		WorkspaceMode: "shared-write",
		Params:        json.RawMessage(`{"model":"gpt-5"}`),
		SecretRefs:    map[string]string{"apiKey": "operator-handle-1"},
		Secrets:       map[string]string{"apiKey": "sk-super-secret-value-never-hash"},
	}
	cfg1, err := BuildSessionCompatibilityConfig(req, "rev-1")
	if err != nil {
		t.Fatal(err)
	}
	fp1, err := cfg1.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	rawCfg, _ := json.Marshal(cfg1)
	if strings.Contains(string(rawCfg), "sk-super-secret-value-never-hash") {
		t.Fatalf("secret value leaked into compatibility config: %s", rawCfg)
	}

	// Changing raw secret value without changing opaque handle/revision does not alter fingerprint;
	// changing authRevision or handle MUST alter fingerprint.
	req.Secrets = map[string]string{"apiKey": "sk-rotated-value"}
	cfgSameHandle, _ := BuildSessionCompatibilityConfig(req, "rev-1")
	fpSameHandle, _ := cfgSameHandle.Fingerprint()
	if fp1 != fpSameHandle {
		t.Fatalf("expected fingerprint to depend on opaque handle/revision, not secret value")
	}

	cfgNewRev, _ := BuildSessionCompatibilityConfig(req, "rev-2")
	fpNewRev, _ := cfgNewRev.Fingerprint()
	if fp1 == fpNewRev {
		t.Fatalf("expected authRevision change to invalidate compatibility fingerprint")
	}
}

func hasCode(errs []ValidationError, code string) bool {
	for _, err := range errs {
		if err.Code == code {
			return true
		}
	}
	return false
}

func TestImplicitSessionAffinityIsScopedToLoopSite(t *testing.T) {
	const affinity = "node:body:step"
	first := ResolveSessionLogicalKey("run", "root", []string{"loop:first:0"}, affinity)
	next := ResolveSessionLogicalKey("run", "root", []string{"loop:first:1"}, affinity)
	other := ResolveSessionLogicalKey("run", "root", []string{"loop:second:0"}, affinity)
	if first.Key != next.Key || first.Key == other.Key {
		t.Fatalf("expected reuse within one loop and isolation across sites: %q, %q, %q", first.Key, next.Key, other.Key)
	}
}
