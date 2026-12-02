package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/schedule"
	"github.com/muxlio/muxlio-core/internal/subscription"
	"github.com/muxlio/muxlio-core/internal/trigger"
)

var cliDeploymentNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

type manifestWorkflowFileEntry struct {
	ID     string          `json:"id"`
	Source string          `json:"source,omitempty"`
	Plan   json.RawMessage `json:"plan,omitempty"`
}

type manifestTriggerFileEntry struct {
	trigger.Trigger
	Enabled    *bool  `json:"enabled,omitempty"`
	Secret     string `json:"secret,omitempty"`
	SecretFile string `json:"secretFile,omitempty"`
	SecretEnv  string `json:"secretEnv,omitempty"`
}

type manifestSubscriptionFileEntry struct {
	subscription.Subscription
	Enabled    *bool  `json:"enabled,omitempty"`
	Secret     string `json:"secret,omitempty"`
	SecretFile string `json:"secretFile,omitempty"`
	SecretEnv  string `json:"secretEnv,omitempty"`
}

type automationManifestFile struct {
	Version       string                          `json:"version"`
	Name          string                          `json:"name"`
	Workflows     []manifestWorkflowFileEntry     `json:"workflows,omitempty"`
	Schedules     []schedule.Definition           `json:"schedules,omitempty"`
	Triggers      []manifestTriggerFileEntry      `json:"triggers,omitempty"`
	Subscriptions []manifestSubscriptionFileEntry `json:"subscriptions,omitempty"`
}

func resolveContainedManifestPath(manifestDir, rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", errors.New("empty path")
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("manifest source path %q must be relative to the manifest directory", rel)
	}
	absDir, err := filepath.Abs(manifestDir)
	if err != nil {
		return "", err
	}
	realDir := absDir
	if eval, eErr := filepath.EvalSymlinks(absDir); eErr == nil {
		realDir = eval
	}
	joined := filepath.Join(realDir, rel)
	cleanTarget := filepath.Clean(joined)
	if evalTarget, eErr := filepath.EvalSymlinks(cleanTarget); eErr == nil {
		cleanTarget = evalTarget
	}
	relCheck, err := filepath.Rel(realDir, cleanTarget)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes manifest directory %q", rel, manifestDir)
	}
	return cleanTarget, nil
}

func resolveManifestSecret(manifestDir, secretFile, secretEnv string, requireValue bool) (secretVal, secretRef string, err error) {
	secretFile = strings.TrimSpace(secretFile)
	secretEnv = strings.TrimSpace(secretEnv)
	if secretFile != "" && secretEnv != "" {
		return "", "", errors.New("specify at most one of secretFile or secretEnv")
	}
	if secretEnv != "" {
		secretRef = "env:" + secretEnv
		if !requireValue {
			return "", secretRef, nil
		}
		val := strings.TrimRight(os.Getenv(secretEnv), "\r\n")
		if val == "" {
			return "", secretRef, fmt.Errorf("environment variable %q is empty or unset", secretEnv)
		}
		return val, secretRef, nil
	}
	if secretFile != "" {
		secretRef = "file:" + filepath.Base(secretFile)
		var target string
		if filepath.IsAbs(secretFile) {
			target = filepath.Clean(secretFile)
		} else {
			var cErr error
			target, cErr = resolveContainedManifestPath(manifestDir, secretFile)
			if cErr != nil {
				return "", secretRef, cErr
			}
		}
		if !requireValue {
			return "", secretRef, nil
		}
		b, rErr := os.ReadFile(target)
		if rErr != nil {
			return "", secretRef, rErr
		}
		val := strings.TrimRight(string(b), "\r\n")
		if val == "" {
			return "", secretRef, fmt.Errorf("secret file %q is empty", secretFile)
		}
		return val, secretRef, nil
	}
	return "", "", nil
}

// buildDeploymentWireBundle validates the local manifest, compiles all TypeScript
// or JSON workflow sources locally, verifies offline schemas/digests, and builds
// the wire payload for /v1/deployments/{validate,diff,apply}.
func buildDeploymentWireBundle(manifestPath string, resolveSecrets bool) (map[string]any, *automationManifestFile, error) {
	absManifest, err := filepath.Abs(manifestPath)
	if err != nil {
		return nil, nil, err
	}
	manifestDir := filepath.Dir(absManifest)
	rawBytes, err := os.ReadFile(absManifest)
	if err != nil {
		return nil, nil, err
	}
	var mf automationManifestFile
	dec := json.NewDecoder(bytes.NewReader(rawBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&mf); err != nil || dec.Decode(new(any)) != io.EOF {
		return nil, nil, fmt.Errorf("invalid manifest JSON: %w", err)
	}
	if mf.Version != "1" {
		return nil, nil, fmt.Errorf("unsupported manifest version %q (expected \"1\")", mf.Version)
	}
	mf.Name = strings.TrimSpace(mf.Name)
	if !cliDeploymentNameRe.MatchString(mf.Name) {
		return nil, nil, fmt.Errorf("invalid deployment name %q", mf.Name)
	}

	compiledPlans := make(map[string]*plan.Plan, len(mf.Workflows))
	compiledByDigest := make(map[string]*plan.Plan, len(mf.Workflows))
	wireWorkflows := make([]map[string]any, 0, len(mf.Workflows))
	seenWF := make(map[string]bool, len(mf.Workflows))

	for _, wf := range mf.Workflows {
		id := strings.TrimSpace(wf.ID)
		if !cliDeploymentNameRe.MatchString(id) {
			return nil, nil, fmt.Errorf("invalid workflow id %q", wf.ID)
		}
		if seenWF[id] {
			return nil, nil, fmt.Errorf("duplicate workflow id %q", id)
		}
		seenWF[id] = true
		if strings.TrimSpace(wf.Source) != "" && len(wf.Plan) > 0 {
			return nil, nil, fmt.Errorf("workflow %q cannot specify both source and inline plan", id)
		}
		var loaded *plan.Plan
		if strings.TrimSpace(wf.Source) != "" {
			srcPath, cErr := resolveContainedManifestPath(manifestDir, wf.Source)
			if cErr != nil {
				return nil, nil, fmt.Errorf("workflow %q: %w", id, cErr)
			}
			p, lErr := loadPlan(srcPath)
			if lErr != nil {
				return nil, nil, fmt.Errorf("workflow %q compile failed: %w", id, lErr)
			}
			loaded = p
		} else if len(wf.Plan) > 0 {
			var p plan.Plan
			if err := json.Unmarshal(wf.Plan, &p); err != nil {
				return nil, nil, fmt.Errorf("workflow %q plan JSON: %w", id, err)
			}
			loaded = &p
		} else {
			return nil, nil, fmt.Errorf("workflow %q requires source or plan", id)
		}

		digest, err := loaded.ComputeDigest()
		if err != nil {
			return nil, nil, fmt.Errorf("workflow %q digest: %w", id, err)
		}
		if errs := plan.Validate(loaded); plan.HasErrors(errs) {
			return nil, nil, fmt.Errorf("workflow %q validation failed: %v", id, errs)
		}
		canonicalBytes, err := json.Marshal(loaded)
		if err != nil {
			return nil, nil, err
		}
		compiledPlans[id] = loaded
		compiledByDigest[digest] = loaded
		wireWorkflows = append(wireWorkflows, map[string]any{
			"id":   id,
			"plan": json.RawMessage(canonicalBytes),
		})
	}

	seenSched := make(map[string]bool, len(mf.Schedules))
	for _, sc := range mf.Schedules {
		id := strings.TrimSpace(sc.ID)
		if id == "" {
			return nil, nil, errors.New("schedule id is required")
		}
		if seenSched[id] {
			return nil, nil, fmt.Errorf("duplicate schedule id %q", id)
		}
		seenSched[id] = true
		if sc.WorkflowID == "" && sc.WorkflowDigest == "" {
			return nil, nil, fmt.Errorf("schedule %q requires workflowId or workflowDigest", id)
		}
		if p := compiledPlans[sc.WorkflowID]; p != nil {
			scCheck := sc
			if scCheck.WorkflowDigest == "" {
				scCheck.WorkflowDigest = p.Digest
			}
			if err := plan.ValidateSchedule(scCheck, p); err != nil {
				return nil, nil, fmt.Errorf("schedule %q: %w", id, err)
			}
		} else if p := compiledByDigest[sc.WorkflowDigest]; p != nil {
			if err := plan.ValidateSchedule(sc, p); err != nil {
				return nil, nil, fmt.Errorf("schedule %q: %w", id, err)
			}
		} else if err := sc.Validate(); err != nil {
			return nil, nil, fmt.Errorf("schedule %q: %w", id, err)
		}
	}

	seenTrig := make(map[string]bool, len(mf.Triggers))
	wireTriggers := make([]map[string]any, 0, len(mf.Triggers))
	for _, tw := range mf.Triggers {
		id := strings.TrimSpace(tw.ID)
		if id == "" {
			return nil, nil, errors.New("trigger id is required")
		}
		if seenTrig[id] {
			return nil, nil, fmt.Errorf("duplicate trigger id %q", id)
		}
		seenTrig[id] = true
		if tw.Secret != "" {
			return nil, nil, fmt.Errorf("trigger %q must not embed plaintext secret in manifest; use secretFile or secretEnv", id)
		}
		secVal, secRef, sErr := resolveManifestSecret(manifestDir, tw.SecretFile, tw.SecretEnv, resolveSecrets)
		if sErr != nil {
			return nil, nil, fmt.Errorf("trigger %q secret: %w", id, sErr)
		}
		check := tw.Trigger
		check.ID = id
		check.ManagedBy = mf.Name
		if secVal != "" {
			check.Secret = secVal
		} else {
			check.Secret = "0000000000000000"
		}
		if check.WorkflowDigest == "" && check.WorkflowID != "" {
			if p := compiledPlans[check.WorkflowID]; p != nil {
				check.WorkflowDigest = p.Digest
			}
		}
		if err := check.Normalize(); err != nil {
			return nil, nil, fmt.Errorf("trigger %q: %w", id, err)
		}
		rawTrig, err := json.Marshal(tw.Trigger)
		if err != nil {
			return nil, nil, err
		}
		var trigMap map[string]any
		_ = json.Unmarshal(rawTrig, &trigMap)
		trigMap["id"] = id
		if tw.Enabled != nil {
			trigMap["enabled"] = *tw.Enabled
		} else {
			delete(trigMap, "enabled")
		}
		if secRef != "" {
			trigMap["secretRef"] = secRef
		}
		if resolveSecrets && secVal != "" {
			trigMap["secret"] = secVal
		}
		wireTriggers = append(wireTriggers, trigMap)
	}

	seenSub := make(map[string]bool, len(mf.Subscriptions))
	wireSubs := make([]map[string]any, 0, len(mf.Subscriptions))
	for _, sw := range mf.Subscriptions {
		id := strings.TrimSpace(sw.ID)
		if id == "" {
			return nil, nil, errors.New("subscription id is required")
		}
		if seenSub[id] {
			return nil, nil, fmt.Errorf("duplicate subscription id %q", id)
		}
		seenSub[id] = true
		if sw.Secret != "" {
			return nil, nil, fmt.Errorf("subscription %q must not embed plaintext secret in manifest; use secretFile or secretEnv", id)
		}
		secVal, secRef, sErr := resolveManifestSecret(manifestDir, sw.SecretFile, sw.SecretEnv, resolveSecrets)
		if sErr != nil {
			return nil, nil, fmt.Errorf("subscription %q secret: %w", id, sErr)
		}
		check := sw.Subscription
		check.ID = id
		check.ManagedBy = mf.Name
		if secVal != "" {
			check.Secret = secVal
		} else {
			check.Secret = "0000000000000000"
		}
		if err := check.Normalize(); err != nil {
			return nil, nil, fmt.Errorf("subscription %q: %w", id, err)
		}
		rawSub, err := json.Marshal(sw.Subscription)
		if err != nil {
			return nil, nil, err
		}
		var subMap map[string]any
		_ = json.Unmarshal(rawSub, &subMap)
		subMap["id"] = id
		if sw.Enabled != nil {
			subMap["enabled"] = *sw.Enabled
		} else {
			delete(subMap, "enabled")
		}
		if secRef != "" {
			subMap["secretRef"] = secRef
		}
		if resolveSecrets && secVal != "" {
			subMap["secret"] = secVal
		}
		wireSubs = append(wireSubs, subMap)
	}

	bundle := map[string]any{
		"version":       mf.Version,
		"name":          mf.Name,
		"workflows":     wireWorkflows,
		"schedules":     mf.Schedules,
		"triggers":      wireTriggers,
		"subscriptions": wireSubs,
	}
	return bundle, &mf, nil
}

// cmdDeployments implements F17 declarative automation commands:
// muxlio deployments <validate|diff|apply|status|list|remove> ...
func cmdDeployments(args []string, dataDir string, jsonOut bool) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: muxlio deployments <validate|diff|apply|status|list|remove> [options]")
		return 2
	}
	subcmd := args[0]
	fs := flag.NewFlagSet("deployments "+subcmd, flag.ContinueOnError)
	server := fs.String("server", os.Getenv("MUXLIO_SERVER"), "coordinator URL or profile name")
	tokenFlag := fs.String("token", "", "bearer authentication token")
	tokenFile := fs.String("token-file", "", "file containing bearer authentication token")
	expectedRev := fs.Int64("expected-revision", 0, "expected deployment revision for CAS")
	force := fs.Bool("force", false, "override ownership conflicts or out-of-band manual drift")
	rotateSecrets := fs.Bool("rotate-secrets", false, "rotate trigger/subscription secrets during apply")
	graceSecs := fs.Int("grace-seconds", 0, "trigger secret rotation grace window in seconds")
	missedPolicy := fs.String("missed-fire-policy", "", "missed fire policy on schedule update (skip|catch_up)")
	cancelPending := fs.Bool("cancel-pending", false, "cancel pending subscription deliveries on update/remove")
	jsonFlag := fs.Bool("json", jsonOut, "emit JSON output")
	if err := fs.Parse(reorderArgs(args[1:])); err != nil {
		return 2
	}

	if subcmd == "validate" && strings.TrimSpace(*server) == "" {
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: muxlio deployments validate <manifest.json> [--server URL]")
			return 2
		}
		bundle, mf, err := buildDeploymentWireBundle(fs.Arg(0), false)
		if err != nil {
			if *jsonFlag {
				out, _ := json.Marshal(map[string]any{"valid": false, "error": err.Error()})
				fmt.Println(string(out))
			} else {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
			}
			return 1
		}
		if *jsonFlag {
			out, _ := json.MarshalIndent(map[string]any{
				"valid":         true,
				"name":          mf.Name,
				"workflows":     len(mf.Workflows),
				"schedules":     len(mf.Schedules),
				"triggers":      len(mf.Triggers),
				"subscriptions": len(mf.Subscriptions),
			}, "", "  ")
			fmt.Println(string(out))
		} else {
			_ = bundle
			fmt.Printf("valid deployment manifest %q (%d workflows, %d schedules, %d triggers, %d subscriptions)\n",
				mf.Name, len(mf.Workflows), len(mf.Schedules), len(mf.Triggers), len(mf.Subscriptions))
		}
		return 0
	}

	serverURL, token, err := resolveClientServer(*server, dataDir, *tokenFlag, *tokenFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}

	method := http.MethodGet
	path := "/v1/deployments"
	var bodyBytes []byte

	switch subcmd {
	case "list":
		// GET /v1/deployments
	case "status":
		if fs.NArg() > 1 {
			fmt.Fprintln(os.Stderr, "usage: muxlio deployments status [name] [--server URL]")
			return 2
		}
		if fs.NArg() == 1 {
			path = "/v1/deployments/" + url.PathEscape(fs.Arg(0))
		}
	case "validate", "diff", "apply":
		if fs.NArg() != 1 {
			fmt.Fprintf(os.Stderr, "usage: muxlio deployments %s <manifest.json> --server URL\n", subcmd)
			return 2
		}
		bundle, _, bErr := buildDeploymentWireBundle(fs.Arg(0), subcmd == "apply")
		if bErr != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", bErr)
			return 1
		}
		if *expectedRev > 0 {
			bundle["expectedRevision"] = *expectedRev
		}
		if *force {
			bundle["force"] = true
		}
		if *rotateSecrets {
			bundle["rotateSecrets"] = true
		}
		if *graceSecs > 0 {
			bundle["graceSeconds"] = *graceSecs
		}
		if *missedPolicy != "" {
			bundle["missedFirePolicy"] = *missedPolicy
		}
		if *cancelPending {
			bundle["cancelPending"] = true
		}
		method = http.MethodPost
		path = "/v1/deployments/" + subcmd
		bodyBytes, _ = json.Marshal(bundle)

	case "remove":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: muxlio deployments remove <name> --server URL [--force]")
			return 2
		}
		method = http.MethodPost
		path = "/v1/deployments/" + url.PathEscape(fs.Arg(0)) + "/remove"
		payload := map[string]any{}
		if *expectedRev > 0 {
			payload["expectedRevision"] = *expectedRev
		}
		if *force {
			payload["force"] = true
		}
		if *cancelPending {
			payload["cancelPending"] = true
		}
		bodyBytes, _ = json.Marshal(payload)

	default:
		fmt.Fprintf(os.Stderr, "unknown deployments subcommand %q\n", subcmd)
		return 2
	}

	var reader io.Reader
	if bodyBytes != nil {
		reader = bytes.NewReader(bodyBytes)
	}
	req, err := http.NewRequest(method, strings.TrimRight(serverURL, "/")+path, reader)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if bodyBytes != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		if len(respBody) > 0 {
			fmt.Fprintln(os.Stderr, strings.TrimSpace(string(respBody)))
		} else {
			fmt.Fprintf(os.Stderr, "HTTP %d\n", resp.StatusCode)
		}
		return 1
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, respBody, "", "  ") == nil {
		fmt.Println(pretty.String())
	} else {
		fmt.Println(string(respBody))
	}
	return 0
}
