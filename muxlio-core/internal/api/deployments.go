package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/deployment"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/schedule"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/subscription"
	"github.com/muxlio/muxlio-core/internal/trigger"
)

var deploymentNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

type deploymentWorkflowWire struct {
	ID     string          `json:"id"`
	Source string          `json:"source,omitempty"`
	Plan   json.RawMessage `json:"plan"`
}

type deploymentTriggerWire struct {
	trigger.Trigger
	Secret    string `json:"secret,omitempty"`
	Enabled   *bool  `json:"enabled,omitempty"`
	SecretRef string `json:"secretRef,omitempty"`
}

type deploymentSubscriptionWire struct {
	subscription.Subscription
	Secret    string `json:"secret,omitempty"`
	Enabled   *bool  `json:"enabled,omitempty"`
	SecretRef string `json:"secretRef,omitempty"`
}

type deploymentBundleRequest struct {
	Version          string                       `json:"version"`
	Name             string                       `json:"name"`
	ExpectedRevision int64                        `json:"expectedRevision,omitempty"`
	Force            bool                         `json:"force,omitempty"`
	RotateSecrets    bool                         `json:"rotateSecrets,omitempty"`
	GraceSeconds     int                          `json:"graceSeconds,omitempty"`
	MissedFirePolicy string                       `json:"missedFirePolicy,omitempty"`
	CancelPending    bool                         `json:"cancelPending,omitempty"`
	Workflows        []deploymentWorkflowWire     `json:"workflows,omitempty"`
	Schedules        []schedule.Definition        `json:"schedules,omitempty"`
	Triggers         []deploymentTriggerWire      `json:"triggers,omitempty"`
	Subscriptions    []deploymentSubscriptionWire `json:"subscriptions,omitempty"`
}

type deploymentResourceChange struct {
	Kind             string `json:"kind"`
	ID               string `json:"id"`
	Action           string `json:"action"` // "create", "update", "noop", "archive", "conflict"
	CurrentRevision  int64  `json:"currentRevision,omitempty"`
	RecordedRevision int64  `json:"recordedRevision,omitempty"`
	ManagedBy        string `json:"managedBy,omitempty"`
	Drifted          bool   `json:"drifted,omitempty"`
	ConflictReason   string `json:"conflictReason,omitempty"`
	ContentHash      string `json:"contentHash,omitempty"`
}

type deploymentDiffSummary struct {
	Create   int `json:"create"`
	Update   int `json:"update"`
	Noop     int `json:"noop"`
	Archive  int `json:"archive"`
	Conflict int `json:"conflict"`
}

// stagedDeploymentStore overlays workflows declared in the bundle onto the live
// store so schedules and triggers in the same manifest can reference newly
// declared workflow IDs and digests during validation/diff/apply staging.
type stagedDeploymentStore struct {
	state.Store
	named    map[string]state.NamedWorkflow
	versions map[string][]byte
}

func (s *stagedDeploymentStore) GetNamedWorkflow(id string) (state.NamedWorkflow, error) {
	if nw, ok := s.named[id]; ok {
		return nw, nil
	}
	return s.Store.GetNamedWorkflow(id)
}

func (s *stagedDeploymentStore) GetWorkflowVersion(digest string) ([]byte, error) {
	if raw, ok := s.versions[digest]; ok {
		return raw, nil
	}
	return s.Store.GetWorkflowVersion(digest)
}

func hashCanonicalSpec(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func scheduleComparableHash(d schedule.Definition) (string, error) {
	cp := d
	cp.Revision = 0
	cp.Archived = false
	cp.ArchivedAt = nil
	return hashCanonicalSpec(cp)
}

func triggerComparableHash(t trigger.Trigger) (string, error) {
	cp := t
	cp.Revision = 0
	cp.Archived = false
	cp.ArchivedAt = nil
	cp.Secret = ""
	cp.PreviousSecret = ""
	cp.PreviousSecretUntil = nil
	return hashCanonicalSpec(cp)
}

func subscriptionComparableHash(s subscription.Subscription) (string, error) {
	cp := s
	cp.Revision = 0
	cp.Archived = false
	cp.ArchivedAt = nil
	cp.Secret = ""
	return hashCanonicalSpec(cp)
}

type evaluatedDeployment struct {
	atomic   deployment.AtomicApply
	changes  []deploymentResourceChange
	summary  deploymentDiffSummary
	noop     bool
	existing *state.DeploymentRecord
}

func evaluateDeploymentBundle(
	w http.ResponseWriter,
	store state.Store,
	depStore deployment.Store,
	runner Runner,
	caller Caller,
	req deploymentBundleRequest,
	isApply bool,
) (*evaluatedDeployment, bool) {
	if req.Version != "1" {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "manifest version must be \"1\"")
		return nil, false
	}
	req.Name = strings.TrimSpace(req.Name)
	if !deploymentNamePattern.MatchString(req.Name) {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "invalid deployment name")
		return nil, false
	}

	// Check existing deployment record & recorded resource refs.
	var existingRec *state.DeploymentRecord
	prevRefs := make(map[string]state.ManagedResourceRef)
	if rec, err := depStore.GetDeployment(req.Name); err == nil {
		existingRec = &rec
		if req.ExpectedRevision > 0 && rec.Revision != req.ExpectedRevision && !req.Force {
			writeError(w, http.StatusConflict, CodeAutomationRevisionConflict, fmt.Sprintf("deployment %q is at revision %d, expected %d", req.Name, rec.Revision, req.ExpectedRevision))
			return nil, false
		}
		for _, r := range rec.Resources {
			prevRefs[r.Kind+":"+r.ID] = r
		}
	} else if req.ExpectedRevision > 0 && !req.Force {
		writeError(w, http.StatusConflict, CodeAutomationRevisionConflict, fmt.Sprintf("deployment %q does not exist (expected revision %d)", req.Name, req.ExpectedRevision))
		return nil, false
	}

	schedAdmin, _ := store.(schedule.AdminStore)
	trigStore, _ := store.(trigger.Store)
	subStore, _ := store.(subscription.Store)

	staged := &stagedDeploymentStore{
		Store:    store,
		named:    make(map[string]state.NamedWorkflow, len(req.Workflows)),
		versions: make(map[string][]byte, len(req.Workflows)),
	}

	var changes []deploymentResourceChange
	var summary deploymentDiffSummary
	addChange := func(ch deploymentResourceChange) {
		switch ch.Action {
		case "create":
			summary.Create++
		case "update":
			summary.Update++
		case "noop":
			summary.Noop++
		case "archive":
			summary.Archive++
		case "conflict":
			summary.Conflict++
		}
		changes = append(changes, ch)
	}

	// 1. Stage & validate workflows (never compile source on the coordinator!).
	seenWF := make(map[string]bool, len(req.Workflows))
	var wfOps []deployment.WorkflowOp
	var sanitizedWorkflows []map[string]any
	for _, wf := range req.Workflows {
		wfID := strings.TrimSpace(wf.ID)
		if !deploymentNamePattern.MatchString(wfID) {
			writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("invalid workflow id %q", wf.ID))
			return nil, false
		}
		if seenWF[wfID] {
			writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("duplicate workflow id %q in manifest", wfID))
			return nil, false
		}
		seenWF[wfID] = true
		if strings.TrimSpace(wf.Source) != "" {
			writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("workflow %q contains uncompiled source %q; compile workflows locally before calling coordinator", wfID, wf.Source))
			return nil, false
		}
		if len(wf.Plan) == 0 {
			writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("workflow %q is missing compiled plan JSON", wfID))
			return nil, false
		}
		var p plan.Plan
		if err := json.Unmarshal(wf.Plan, &p); err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidJSON, fmt.Sprintf("workflow %q plan: %v", wfID, err))
			return nil, false
		}
		digest, err := p.ComputeDigest()
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("workflow %q digest: %v", wfID, err))
			return nil, false
		}
		if errs := plan.Validate(&p); plan.HasErrors(errs) {
			writeError(w, http.StatusUnprocessableEntity, CodeValidationError, fmt.Sprintf("workflow %q failed plan validation: %v", wfID, errs))
			return nil, false
		}
		canonicalPlan, err := json.Marshal(&p)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
			return nil, false
		}

		staged.versions[digest] = canonicalPlan
		staged.named[wfID] = state.NamedWorkflow{
			ID:              wfID,
			CurrentDigest:   digest,
			CurrentRevision: 1,
		}

		prevRef, wasManaged := prevRefs["workflow:"+wfID]
		curNW, nwErr := store.GetNamedWorkflow(wfID)
		exists := nwErr == nil

		ch := deploymentResourceChange{
			Kind:        "workflow",
			ID:          wfID,
			ContentHash: digest,
		}
		var op deployment.WorkflowOp
		op.ID = wfID
		op.Digest = digest
		op.Name = p.Name
		op.PlanJSON = canonicalPlan
		op.ContentHash = digest

		if !exists {
			ch.Action = "create"
			op.IsCreate = true
		} else {
			ch.CurrentRevision = curNW.CurrentRevision
			if wasManaged {
				ch.ManagedBy = req.Name
				ch.RecordedRevision = prevRef.Revision
				if prevRef.Revision > 0 && curNW.CurrentRevision != prevRef.Revision {
					ch.Drifted = true
					if !req.Force {
						ch.Action = "conflict"
						ch.ConflictReason = fmt.Sprintf("workflow %q drifted manually from revision %d to %d", wfID, prevRef.Revision, curNW.CurrentRevision)
					}
				}
			} else if !req.Force {
				ch.Action = "conflict"
				ch.ConflictReason = fmt.Sprintf("workflow %q already exists and is not managed by deployment %q", wfID, req.Name)
			}
			if ch.Action != "conflict" {
				op.ExpectedRevision = curNW.CurrentRevision
				if curNW.CurrentDigest == digest && wasManaged && !ch.Drifted {
					ch.Action = "noop"
					op.Noop = true
				} else {
					ch.Action = "update"
				}
			}
		}
		addChange(ch)
		wfOps = append(wfOps, op)
		sanitizedWorkflows = append(sanitizedWorkflows, map[string]any{
			"id":     wfID,
			"digest": digest,
			"name":   p.Name,
		})
	}

	// 2. Stage & validate schedules.
	seenSched := make(map[string]bool, len(req.Schedules))
	var schedOps []deployment.ScheduleOp
	var sanitizedSchedules []schedule.Definition
	for _, d := range req.Schedules {
		id := strings.TrimSpace(d.ID)
		if id == "" {
			writeError(w, http.StatusBadRequest, CodeBadRequest, "schedule id is required")
			return nil, false
		}
		if seenSched[id] {
			writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("duplicate schedule id %q in manifest", id))
			return nil, false
		}
		seenSched[id] = true
		d.ID = id
		d.ManagedBy = req.Name
		d.Archived, d.ArchivedAt = false, nil

		effPlanJSON, ok := validateScheduleAndLaunch(w, staged, runner, caller, &d)
		if !ok {
			return nil, false
		}
		if err := d.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
			return nil, false
		}
		cHash, err := scheduleComparableHash(d)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
			return nil, false
		}

		prevRef, wasManaged := prevRefs["schedule:"+id]
		var curSched schedule.Schedule
		exists := false
		if schedAdmin != nil {
			if cs, gErr := schedAdmin.GetSchedule(id); gErr == nil {
				curSched = cs
				exists = true
			}
		}

		ch := deploymentResourceChange{
			Kind:        "schedule",
			ID:          id,
			ContentHash: cHash,
		}
		op := deployment.ScheduleOp{
			Definition:        d,
			EffectivePlanJSON: effPlanJSON,
			MissedFirePolicy:  req.MissedFirePolicy,
			ContentHash:       cHash,
		}
		if !exists {
			ch.Action = "create"
			op.IsCreate = true
		} else {
			ch.CurrentRevision = curSched.Revision
			ch.ManagedBy = curSched.ManagedBy
			if wasManaged {
				ch.RecordedRevision = prevRef.Revision
			}
			if curSched.Archived && (!wasManaged || curSched.ManagedBy != req.Name) {
				ch.Action = "conflict"
				ch.ConflictReason = fmt.Sprintf("schedule %q is archived", id)
			} else if curSched.ManagedBy != req.Name && !req.Force {
				ch.Action = "conflict"
				ch.ConflictReason = fmt.Sprintf("schedule %q is not managed by deployment %q (managedBy=%q)", id, req.Name, curSched.ManagedBy)
			} else if wasManaged && prevRef.Revision > 0 && curSched.Revision != prevRef.Revision {
				ch.Drifted = true
				if !req.Force {
					ch.Action = "conflict"
					ch.ConflictReason = fmt.Sprintf("schedule %q drifted manually from revision %d to %d", id, prevRef.Revision, curSched.Revision)
				}
			}
			if ch.Action != "conflict" {
				op.ExpectedRevision = curSched.Revision
				curHash, _ := scheduleComparableHash(curSched.Definition)
				if curHash == cHash && curSched.ManagedBy == req.Name && !curSched.Archived && !ch.Drifted {
					ch.Action = "noop"
					op.Noop = true
				} else {
					ch.Action = "update"
				}
			}
		}
		addChange(ch)
		schedOps = append(schedOps, op)
		sanitizedSchedules = append(sanitizedSchedules, d)
	}

	// 3. Stage & validate triggers.
	seenTrig := make(map[string]bool, len(req.Triggers))
	var trigOps []deployment.TriggerOp
	var sanitizedTriggers []map[string]any
	for _, tw := range req.Triggers {
		tr := tw.Trigger
		id := strings.TrimSpace(tr.ID)
		if id == "" {
			writeError(w, http.StatusBadRequest, CodeBadRequest, "trigger id is required")
			return nil, false
		}
		if seenTrig[id] {
			writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("duplicate trigger id %q in manifest", id))
			return nil, false
		}
		seenTrig[id] = true
		tr.ID = id
		tr.ManagedBy = req.Name
		tr.Archived, tr.ArchivedAt = false, nil
		if tw.Enabled != nil {
			tr.Enabled = *tw.Enabled
		} else {
			tr.Enabled = true
		}

		var curTrig trigger.Trigger
		exists := false
		if trigStore != nil {
			if ct, gErr := trigStore.GetTrigger(id); gErr == nil {
				curTrig = ct
				exists = true
			}
		}

		if tw.Secret != "" {
			tr.Secret = tw.Secret
		} else if exists {
			tr.Secret = curTrig.Secret
		} else if !isApply {
			// Allow secret-free dry-run validate/diff before secret injection.
			tr.Secret = "0000000000000000"
		} else {
			writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("trigger %q requires a resolved secret on initial apply", id))
			return nil, false
		}

		effPlanJSON, ok := validateTriggerConfigAndLaunch(w, staged, runner, caller, &tr)
		if !ok {
			return nil, false
		}
		cHash, err := triggerComparableHash(tr)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
			return nil, false
		}

		prevRef, wasManaged := prevRefs["trigger:"+id]
		ch := deploymentResourceChange{
			Kind:        "trigger",
			ID:          id,
			ContentHash: cHash,
		}
		op := deployment.TriggerOp{
			Trigger:           tr,
			EffectivePlanJSON: effPlanJSON,
			RotateSecret:      req.RotateSecrets && tw.Secret != "",
			GraceSeconds:      req.GraceSeconds,
			ContentHash:       cHash,
		}
		if !exists {
			ch.Action = "create"
			op.IsCreate = true
		} else {
			ch.CurrentRevision = curTrig.Revision
			ch.ManagedBy = curTrig.ManagedBy
			if wasManaged {
				ch.RecordedRevision = prevRef.Revision
			}
			if curTrig.Archived && (!wasManaged || curTrig.ManagedBy != req.Name) {
				ch.Action = "conflict"
				ch.ConflictReason = fmt.Sprintf("trigger %q is archived", id)
			} else if curTrig.ManagedBy != req.Name && !req.Force {
				ch.Action = "conflict"
				ch.ConflictReason = fmt.Sprintf("trigger %q is not managed by deployment %q (managedBy=%q)", id, req.Name, curTrig.ManagedBy)
			} else if wasManaged && prevRef.Revision > 0 && curTrig.Revision != prevRef.Revision {
				ch.Drifted = true
				if !req.Force {
					ch.Action = "conflict"
					ch.ConflictReason = fmt.Sprintf("trigger %q drifted manually from revision %d to %d", id, prevRef.Revision, curTrig.Revision)
				}
			}
			if ch.Action != "conflict" {
				op.ExpectedRevision = curTrig.Revision
				curHash, _ := triggerComparableHash(curTrig)
				secretChanged := op.RotateSecret && tw.Secret != curTrig.Secret
				if curHash == cHash && !secretChanged && curTrig.ManagedBy == req.Name && !curTrig.Archived && !ch.Drifted {
					ch.Action = "noop"
					op.Noop = true
				} else {
					ch.Action = "update"
				}
			}
		}
		addChange(ch)
		trigOps = append(trigOps, op)
		sanTrig := tr
		sanTrig.Secret = ""
		sanTrig.PreviousSecret = ""
		sanitizedTriggers = append(sanitizedTriggers, map[string]any{
			"trigger":   sanTrig,
			"secretRef": tw.SecretRef,
		})
	}

	// 4. Stage & validate subscriptions.
	seenSub := make(map[string]bool, len(req.Subscriptions))
	var subOps []deployment.SubscriptionOp
	var sanitizedSubs []map[string]any
	for _, sw := range req.Subscriptions {
		sub := sw.Subscription
		id := strings.TrimSpace(sub.ID)
		if id == "" {
			writeError(w, http.StatusBadRequest, CodeBadRequest, "subscription id is required")
			return nil, false
		}
		if seenSub[id] {
			writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("duplicate subscription id %q in manifest", id))
			return nil, false
		}
		seenSub[id] = true
		sub.ID = id
		sub.ManagedBy = req.Name
		sub.Archived, sub.ArchivedAt = false, nil
		if sw.Enabled != nil {
			sub.Enabled = *sw.Enabled
		} else {
			sub.Enabled = true
		}

		var curSub subscription.Subscription
		exists := false
		if subStore != nil {
			if cs, gErr := subStore.GetSubscription(id); gErr == nil {
				curSub = cs
				exists = true
			}
		}

		if sw.Secret != "" {
			sub.Secret = sw.Secret
		} else if exists {
			sub.Secret = curSub.Secret
		} else if !isApply {
			sub.Secret = "0000000000000000"
		} else {
			writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("subscription %q requires a resolved secret on initial apply", id))
			return nil, false
		}
		if err := sub.Normalize(); err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
			return nil, false
		}
		cHash, err := subscriptionComparableHash(sub)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
			return nil, false
		}

		prevRef, wasManaged := prevRefs["subscription:"+id]
		ch := deploymentResourceChange{
			Kind:        "subscription",
			ID:          id,
			ContentHash: cHash,
		}
		op := deployment.SubscriptionOp{
			Subscription:  sub,
			RotateSecret:  req.RotateSecrets && sw.Secret != "",
			CancelPending: req.CancelPending,
			ContentHash:   cHash,
		}
		if !exists {
			ch.Action = "create"
			op.IsCreate = true
		} else {
			ch.CurrentRevision = curSub.Revision
			ch.ManagedBy = curSub.ManagedBy
			if wasManaged {
				ch.RecordedRevision = prevRef.Revision
			}
			if curSub.Archived && (!wasManaged || curSub.ManagedBy != req.Name) {
				ch.Action = "conflict"
				ch.ConflictReason = fmt.Sprintf("subscription %q is archived", id)
			} else if curSub.ManagedBy != req.Name && !req.Force {
				ch.Action = "conflict"
				ch.ConflictReason = fmt.Sprintf("subscription %q is not managed by deployment %q (managedBy=%q)", id, req.Name, curSub.ManagedBy)
			} else if wasManaged && prevRef.Revision > 0 && curSub.Revision != prevRef.Revision {
				ch.Drifted = true
				if !req.Force {
					ch.Action = "conflict"
					ch.ConflictReason = fmt.Sprintf("subscription %q drifted manually from revision %d to %d", id, prevRef.Revision, curSub.Revision)
				}
			}
			if ch.Action != "conflict" {
				op.ExpectedRevision = curSub.Revision
				curHash, _ := subscriptionComparableHash(curSub)
				secretChanged := op.RotateSecret && sw.Secret != curSub.Secret
				if curHash == cHash && !secretChanged && curSub.ManagedBy == req.Name && !curSub.Archived && !ch.Drifted {
					ch.Action = "noop"
					op.Noop = true
				} else {
					ch.Action = "update"
				}
			}
		}
		addChange(ch)
		subOps = append(subOps, op)
		sanSub := sub
		sanSub.Secret = ""
		sanitizedSubs = append(sanitizedSubs, map[string]any{
			"subscription": sanSub,
			"secretRef":    sw.SecretRef,
		})
	}

	// 5. Detect previously managed resources omitted from the new manifest -> archive!
	var archSched, archTrig, archSub []deployment.ArchiveOp
	if existingRec != nil {
		for _, prev := range existingRec.Resources {
			if prev.Archived {
				continue
			}
			switch prev.Kind {
			case "schedule":
				if seenSched[prev.ID] {
					continue
				}
				if schedAdmin != nil {
					if cur, gErr := schedAdmin.GetSchedule(prev.ID); gErr == nil && !cur.Archived {
						ch := deploymentResourceChange{
							Kind:             "schedule",
							ID:               prev.ID,
							CurrentRevision:  cur.Revision,
							RecordedRevision: prev.Revision,
							ManagedBy:        cur.ManagedBy,
							Action:           "archive",
						}
						if cur.ManagedBy != req.Name && !req.Force {
							ch.Action = "conflict"
							ch.ConflictReason = fmt.Sprintf("schedule %q is no longer managed by %q", prev.ID, req.Name)
						} else if prev.Revision > 0 && cur.Revision != prev.Revision {
							ch.Drifted = true
							if !req.Force {
								ch.Action = "conflict"
								ch.ConflictReason = fmt.Sprintf("schedule %q drifted manually from revision %d to %d", prev.ID, prev.Revision, cur.Revision)
							}
						}
						addChange(ch)
						archSched = append(archSched, deployment.ArchiveOp{ID: prev.ID, ExpectedRevision: prev.Revision})
					}
				}
			case "trigger":
				if seenTrig[prev.ID] {
					continue
				}
				if trigStore != nil {
					if cur, gErr := trigStore.GetTrigger(prev.ID); gErr == nil && !cur.Archived {
						ch := deploymentResourceChange{
							Kind:             "trigger",
							ID:               prev.ID,
							CurrentRevision:  cur.Revision,
							RecordedRevision: prev.Revision,
							ManagedBy:        cur.ManagedBy,
							Action:           "archive",
						}
						if cur.ManagedBy != req.Name && !req.Force {
							ch.Action = "conflict"
							ch.ConflictReason = fmt.Sprintf("trigger %q is no longer managed by %q", prev.ID, req.Name)
						} else if prev.Revision > 0 && cur.Revision != prev.Revision {
							ch.Drifted = true
							if !req.Force {
								ch.Action = "conflict"
								ch.ConflictReason = fmt.Sprintf("trigger %q drifted manually from revision %d to %d", prev.ID, prev.Revision, cur.Revision)
							}
						}
						addChange(ch)
						archTrig = append(archTrig, deployment.ArchiveOp{ID: prev.ID, ExpectedRevision: prev.Revision})
					}
				}
			case "subscription":
				if seenSub[prev.ID] {
					continue
				}
				if subStore != nil {
					if cur, gErr := subStore.GetSubscription(prev.ID); gErr == nil && !cur.Archived {
						ch := deploymentResourceChange{
							Kind:             "subscription",
							ID:               prev.ID,
							CurrentRevision:  cur.Revision,
							RecordedRevision: prev.Revision,
							ManagedBy:        cur.ManagedBy,
							Action:           "archive",
						}
						if cur.ManagedBy != req.Name && !req.Force {
							ch.Action = "conflict"
							ch.ConflictReason = fmt.Sprintf("subscription %q is no longer managed by %q", prev.ID, req.Name)
						} else if prev.Revision > 0 && cur.Revision != prev.Revision {
							ch.Drifted = true
							if !req.Force {
								ch.Action = "conflict"
								ch.ConflictReason = fmt.Sprintf("subscription %q drifted manually from revision %d to %d", prev.ID, prev.Revision, cur.Revision)
							}
						}
						addChange(ch)
						archSub = append(archSub, deployment.ArchiveOp{ID: prev.ID, ExpectedRevision: prev.Revision, CancelPending: req.CancelPending})
					}
				}
			}
		}
	}

	sanitizedDoc := map[string]any{
		"version":       "1",
		"name":          req.Name,
		"workflows":     sanitizedWorkflows,
		"schedules":     sanitizedSchedules,
		"triggers":      sanitizedTriggers,
		"subscriptions": sanitizedSubs,
	}
	sanitizedBytes, err := json.Marshal(sanitizedDoc)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return nil, false
	}
	mSum := sha256.Sum256(sanitizedBytes)
	manifestDigest := "sha256:" + hex.EncodeToString(mSum[:])

	callerID := caller.ID
	if callerID == "" {
		callerID = "admin"
	}
	authRev := state.ComputeAuthRevision(callerID, !caller.ScopedGrant, caller.SubmissionAuthority)

	isNoop := existingRec != nil &&
		existingRec.State == "active" &&
		summary.Create == 0 &&
		summary.Update == 0 &&
		summary.Archive == 0 &&
		summary.Conflict == 0

	return &evaluatedDeployment{
		atomic: deployment.AtomicApply{
			Name:                       req.Name,
			ExpectedDeploymentRevision: req.ExpectedRevision,
			Force:                      req.Force,
			ManifestDigest:             manifestDigest,
			SanitizedManifestJSON:      sanitizedBytes,
			CallerID:                   callerID,
			AuthRevision:               authRev,
			Workflows:                  wfOps,
			Schedules:                  schedOps,
			Triggers:                   trigOps,
			Subscriptions:              subOps,
			ArchiveSchedules:           archSched,
			ArchiveTriggers:            archTrig,
			ArchiveSubscriptions:       archSub,
		},
		changes:  changes,
		summary:  summary,
		noop:     isNoop,
		existing: existingRec,
	}, true
}

func decodeDeploymentBundle(w http.ResponseWriter, r *http.Request) (deploymentBundleRequest, bool) {
	var req deploymentBundleRequest
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidJSON, err.Error())
		return req, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
		writeError(w, http.StatusBadRequest, CodeInvalidJSON, fmt.Sprintf("invalid deployment manifest JSON: %v", err))
		return req, false
	}
	return req, true
}

func writeDeploymentMutationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, state.ErrDeploymentOwnership):
		writeError(w, http.StatusConflict, CodeDeploymentOwnership, err.Error())
	case errors.Is(err, state.ErrAutomationRevisionConflict), errors.Is(err, state.ErrNamedWorkflowConflict):
		writeError(w, http.StatusConflict, CodeAutomationRevisionConflict, err.Error())
	case errors.Is(err, state.ErrAutomationArchived):
		writeError(w, http.StatusConflict, CodeAutomationArchived, err.Error())
	case errors.Is(err, state.ErrWorkflowVersionRetired):
		writeError(w, http.StatusGone, CodeWorkflowVersionRetired, err.Error())
	case strings.Contains(err.Error(), "not found"):
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
	default:
		writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
	}
}

func inspectDeploymentStatus(store state.Store, rec state.DeploymentRecord) map[string]any {
	schedAdmin, _ := store.(schedule.AdminStore)
	trigStore, _ := store.(trigger.Store)
	subStore, _ := store.(subscription.Store)

	var statuses []map[string]any
	driftCount := 0
	for _, ref := range rec.Resources {
		item := map[string]any{
			"kind":             ref.Kind,
			"id":               ref.ID,
			"recordedRevision": ref.Revision,
			"recordedArchived": ref.Archived,
			"contentHash":      ref.ContentHash,
			"drifted":          false,
		}
		switch ref.Kind {
		case "workflow":
			if nw, err := store.GetNamedWorkflow(ref.ID); err != nil {
				item["drifted"] = true
				item["driftReason"] = "missing"
				driftCount++
			} else {
				item["currentRevision"] = nw.CurrentRevision
				item["currentDigest"] = nw.CurrentDigest
				if ref.Revision > 0 && nw.CurrentRevision != ref.Revision {
					item["drifted"] = true
					item["driftReason"] = "revision_changed"
					driftCount++
				}
			}
		case "schedule":
			if schedAdmin != nil {
				if cur, err := schedAdmin.GetSchedule(ref.ID); err != nil {
					if !ref.Archived {
						item["drifted"] = true
						item["driftReason"] = "missing"
						driftCount++
					}
				} else {
					item["currentRevision"] = cur.Revision
					item["archived"] = cur.Archived
					item["paused"] = cur.Paused
					item["managedBy"] = cur.ManagedBy
					if !ref.Archived && (cur.ManagedBy != rec.Name || cur.Revision != ref.Revision || cur.Archived) {
						item["drifted"] = true
						item["driftReason"] = "modified_out_of_band"
						driftCount++
					}
				}
			}
		case "trigger":
			if trigStore != nil {
				if cur, err := trigStore.GetTrigger(ref.ID); err != nil {
					if !ref.Archived {
						item["drifted"] = true
						item["driftReason"] = "missing"
						driftCount++
					}
				} else {
					item["currentRevision"] = cur.Revision
					item["archived"] = cur.Archived
					item["enabled"] = cur.Enabled
					item["managedBy"] = cur.ManagedBy
					if !ref.Archived && (cur.ManagedBy != rec.Name || cur.Revision != ref.Revision || cur.Archived) {
						item["drifted"] = true
						item["driftReason"] = "modified_out_of_band"
						driftCount++
					}
				}
			}
		case "subscription":
			if subStore != nil {
				if cur, err := subStore.GetSubscription(ref.ID); err != nil {
					if !ref.Archived {
						item["drifted"] = true
						item["driftReason"] = "missing"
						driftCount++
					}
				} else {
					item["currentRevision"] = cur.Revision
					item["archived"] = cur.Archived
					item["enabled"] = cur.Enabled
					item["managedBy"] = cur.ManagedBy
					if !ref.Archived && (cur.ManagedBy != rec.Name || cur.Revision != ref.Revision || cur.Archived) {
						item["drifted"] = true
						item["driftReason"] = "modified_out_of_band"
						driftCount++
					}
				}
			}
		}
		statuses = append(statuses, item)
	}
	return map[string]any{
		"deployment": rec,
		"inSync":     driftCount == 0,
		"driftCount": driftCount,
		"resources":  statuses,
	}
}

func registerDeployments(mux *http.ServeMux, store state.Store, runner Runner) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		depStore, ok := store.(deployment.Store)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, CodeStoreError, "durable deployment storage unavailable")
			return
		}

		if r.URL.Path == "/v1/deployments" {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
				return
			}
			items, err := depStore.ListDeployments()
			if err != nil {
				writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"deployments": items})
			return
		}

		rest := strings.TrimPrefix(r.URL.Path, "/v1/deployments/")
		parts := strings.Split(rest, "/")
		if len(parts) == 0 || parts[0] == "" || len(parts) > 2 {
			writeError(w, http.StatusNotFound, CodeNotFound, "unknown deployment endpoint")
			return
		}

		if len(parts) == 1 {
			switch parts[0] {
			case "validate":
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", http.MethodPost)
					writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
					return
				}
				req, ok := decodeDeploymentBundle(w, r)
				if !ok {
					return
				}
				eval, ok := evaluateDeploymentBundle(w, store, depStore, runner, CallerFromRequest(r), req, false)
				if !ok {
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"valid":          eval.summary.Conflict == 0,
					"name":           req.Name,
					"manifestDigest": eval.atomic.ManifestDigest,
					"summary":        eval.summary,
					"changes":        eval.changes,
				})
				return

			case "diff":
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", http.MethodPost)
					writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
					return
				}
				req, ok := decodeDeploymentBundle(w, r)
				if !ok {
					return
				}
				eval, ok := evaluateDeploymentBundle(w, store, depStore, runner, CallerFromRequest(r), req, false)
				if !ok {
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"name":           req.Name,
					"manifestDigest": eval.atomic.ManifestDigest,
					"noop":           eval.noop,
					"summary":        eval.summary,
					"changes":        eval.changes,
				})
				return

			case "apply":
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", http.MethodPost)
					writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
					return
				}
				req, ok := decodeDeploymentBundle(w, r)
				if !ok {
					return
				}
				eval, ok := evaluateDeploymentBundle(w, store, depStore, runner, CallerFromRequest(r), req, true)
				if !ok {
					return
				}
				if eval.summary.Conflict > 0 {
					// Classify conflict as ownership vs revision drift.
					code := CodeDeploymentOwnership
					msg := "deployment manifest conflicts with unmanaged or drifted resources"
					for _, ch := range eval.changes {
						if ch.Action == "conflict" {
							msg = ch.ConflictReason
							if ch.Drifted {
								code = CodeAutomationRevisionConflict
							}
							break
						}
					}
					writeError(w, http.StatusConflict, code, msg)
					return
				}
				if eval.noop && eval.existing != nil {
					writeJSON(w, http.StatusOK, map[string]any{
						"deployment": eval.existing,
						"noop":       true,
						"summary":    eval.summary,
						"changes":    eval.changes,
					})
					return
				}
				rec, err := depStore.ApplyDeploymentAtomic(eval.atomic, time.Now().UTC())
				if err != nil {
					writeDeploymentMutationError(w, err)
					return
				}
				status := http.StatusOK
				if eval.existing == nil {
					status = http.StatusCreated
				}
				writeJSON(w, status, map[string]any{
					"deployment": rec,
					"noop":       false,
					"summary":    eval.summary,
					"changes":    eval.changes,
				})
				return
			}

			name := parts[0]
			switch r.Method {
			case http.MethodGet:
				rec, err := depStore.GetDeployment(name)
				if err != nil {
					writeError(w, http.StatusNotFound, CodeNotFound, "deployment not found")
					return
				}
				writeJSON(w, http.StatusOK, inspectDeploymentStatus(store, rec))
			case http.MethodDelete:
				rec, err := depStore.RemoveDeploymentAtomic(name, 0, false, false, time.Now().UTC())
				if err != nil {
					writeDeploymentMutationError(w, err)
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"deployment": rec})
			default:
				w.Header().Set("Allow", "GET, DELETE")
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET or DELETE")
			}
			return
		}

		name, action := parts[0], parts[1]
		if action != "remove" {
			writeError(w, http.StatusNotFound, CodeNotFound, "unknown deployment action")
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
			return
		}
		var req struct {
			ExpectedRevision int64 `json:"expectedRevision,omitempty"`
			Force            bool  `json:"force,omitempty"`
			CancelPending    bool  `json:"cancelPending,omitempty"`
		}
		if r.ContentLength > 0 {
			if decodeOperationalRequest(w, r, &req) != nil {
				writeError(w, http.StatusBadRequest, CodeInvalidJSON, "invalid request JSON")
				return
			}
		}
		rec, err := depStore.RemoveDeploymentAtomic(name, req.ExpectedRevision, req.Force, req.CancelPending, time.Now().UTC())
		if err != nil {
			writeDeploymentMutationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deployment": rec})
	}

	mux.HandleFunc("/v1/deployments", handler)
	mux.HandleFunc("/v1/deployments/", handler)
}
