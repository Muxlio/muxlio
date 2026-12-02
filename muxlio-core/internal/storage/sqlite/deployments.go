package sqlite

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/muxlio/muxlio-core/internal/deployment"
	"github.com/muxlio/muxlio-core/internal/schedule"
	"github.com/muxlio/muxlio-core/internal/state"
)

var _ deployment.Store = (*Store)(nil)

// ApplyDeploymentAtomic commits all workflow publications, schedule/trigger/subscription
// creations, updates, and removals, and the resulting DeploymentRecord inside a
// single SQLite write transaction so partial failures leave zero mixed state.
func (s *Store) ApplyDeploymentAtomic(op deployment.AtomicApply, now time.Time) (state.DeploymentRecord, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	defer tx.Rollback()

	// Acquire SQLite write lock up front.
	if _, err := tx.Exec(`UPDATE automation_deployments SET revision=revision WHERE name=?`, op.Name); err != nil {
		return state.DeploymentRecord{}, err
	}

	var curDepRev int64
	var curCreatedStr, curState string
	var prevResourcesRaw []byte
	depErr := tx.QueryRow(
		`SELECT revision, created_at, state, resources_json FROM automation_deployments WHERE name=?`,
		op.Name,
	).Scan(&curDepRev, &curCreatedStr, &curState, &prevResourcesRaw)
	depExists := depErr == nil
	if depErr != nil && depErr != sql.ErrNoRows {
		return state.DeploymentRecord{}, depErr
	}
	if op.ExpectedDeploymentRevision > 0 && (!depExists || curDepRev != op.ExpectedDeploymentRevision) {
		return state.DeploymentRecord{}, fmt.Errorf("%w: deployment %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, op.Name, curDepRev, op.ExpectedDeploymentRevision)
	}

	var resources []state.ManagedResourceRef

	// 1. Workflows (immutable workflow_versions + named_workflows binding).
	for _, wf := range op.Workflows {
		retired, err := saveWorkflowVersion(tx, wf.Digest, wf.PlanJSON)
		if err != nil {
			return state.DeploymentRecord{}, err
		}
		if retired {
			return state.DeploymentRecord{}, state.ErrWorkflowVersionRetired
		}
		curNW, err := readNamedWorkflow(tx, wf.ID)
		if err != nil {
			return state.DeploymentRecord{}, err
		}
		if !wf.Noop {
			if wf.IsCreate && curNW.CurrentRevision != 0 && !op.Force {
				return state.DeploymentRecord{}, fmt.Errorf("%w: workflow %q already exists outside deployment %q", state.ErrDeploymentOwnership, wf.ID, op.Name)
			}
			if wf.ExpectedRevision > 0 && curNW.CurrentRevision != wf.ExpectedRevision && !op.Force {
				return state.DeploymentRecord{}, fmt.Errorf("%w: workflow %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, wf.ID, curNW.CurrentRevision, wf.ExpectedRevision)
			}
			if curNW.CurrentDigest != wf.Digest || curNW.CurrentRevision == 0 {
				alreadyInHistory := false
				for _, v := range curNW.Versions {
					if v.Digest == wf.Digest {
						if v.Retired {
							return state.DeploymentRecord{}, state.ErrWorkflowVersionRetired
						}
						alreadyInHistory = true
						break
					}
				}
				pub := state.WorkflowPublication{
					Digest: wf.Digest,
					Name:   wf.Name,
				}
				if !alreadyInHistory {
					pub.PlanJSON = wf.PlanJSON
				}
				exp := curNW.CurrentRevision
				added, pErr := curNW.ApplyPublication(exp, pub)
				if pErr != nil {
					return state.DeploymentRecord{}, pErr
				}
				if _, err := tx.Exec(
					`INSERT INTO named_workflows (id, current_digest, current_revision) VALUES (?, ?, ?)
					 ON CONFLICT(id) DO UPDATE SET current_digest=excluded.current_digest, current_revision=excluded.current_revision`,
					wf.ID, curNW.CurrentDigest, curNW.CurrentRevision,
				); err != nil {
					return state.DeploymentRecord{}, err
				}
				if added {
					if _, err := tx.Exec(
						`INSERT INTO named_workflow_versions (workflow_id, digest, publication_revision, published_at)
						 VALUES (?, ?, ?, ?)`,
						wf.ID, wf.Digest, curNW.CurrentRevision, rfc3339(curNW.Versions[0].PublishedAt),
					); err != nil {
						return state.DeploymentRecord{}, err
					}
				}
			}
		}
		resources = append(resources, state.ManagedResourceRef{
			Kind:        "workflow",
			ID:          wf.ID,
			Revision:    curNW.CurrentRevision,
			ContentHash: wf.ContentHash,
		})
	}

	// 2. Schedules.
	for _, sc := range op.Schedules {
		d := sc.Definition
		d.ManagedBy = op.Name
		var rawPlan []byte
		if err := tx.QueryRow(`SELECT plan_json FROM workflow_versions WHERE digest=?`, d.WorkflowDigest).Scan(&rawPlan); err != nil {
			return state.DeploymentRecord{}, fmt.Errorf("registered workflow version %q required for schedule %q: %w", d.WorkflowDigest, d.ID, err)
		}
		if sc.IsCreate {
			if _, gErr := getScheduleQuery(tx, d.ID); gErr == nil {
				return state.DeploymentRecord{}, fmt.Errorf("%w: schedule %q already exists", state.ErrDeploymentOwnership, d.ID)
			}
			if err := d.Validate(); err != nil {
				return state.DeploymentRecord{}, err
			}
			next, err := d.First()
			if err != nil {
				return state.DeploymentRecord{}, err
			}
			d.Revision = 1
			defBytes, err := json.Marshal(d)
			if err != nil {
				return state.DeploymentRecord{}, err
			}
			if _, err := tx.Exec(
				`INSERT INTO schedules(id, definition_json, plan_json, next_fire, effective_plan_json) VALUES (?,?,?,?,?)`,
				d.ID, defBytes, rawPlan, scheduleTime(next), sc.EffectivePlanJSON,
			); err != nil {
				return state.DeploymentRecord{}, err
			}
		} else {
			cur, err := getScheduleQuery(tx, d.ID)
			if err != nil {
				return state.DeploymentRecord{}, err
			}
			if cur.Archived && cur.ManagedBy != op.Name {
				return state.DeploymentRecord{}, state.ErrAutomationArchived
			}
			if cur.ManagedBy != op.Name && !op.Force {
				return state.DeploymentRecord{}, fmt.Errorf("%w: schedule %q is not managed by deployment %q", state.ErrDeploymentOwnership, d.ID, op.Name)
			}
			if sc.ExpectedRevision > 0 && cur.Revision != sc.ExpectedRevision {
				return state.DeploymentRecord{}, fmt.Errorf("%w: schedule %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, d.ID, cur.Revision, sc.ExpectedRevision)
			}
			if cur.Archived {
				if _, err := tx.Exec(`DELETE FROM automation_switches WHERE kind='schedules' AND id=?`, d.ID); err != nil {
					return state.DeploymentRecord{}, err
				}
			}
			if sc.Noop && cur.ManagedBy == op.Name {
				d.Revision = cur.Revision
			} else {
				if err := d.Validate(); err != nil {
					return state.DeploymentRecord{}, err
				}
				var next *time.Time
				if d.Kind == "once" {
					var fired int
					_ = tx.QueryRow(`SELECT COUNT(*) FROM schedule_fires WHERE schedule_id=?`, d.ID).Scan(&fired)
					if fired == 0 {
						t := d.StartAt.UTC()
						next = &t
					}
				} else if sc.MissedFirePolicy == "catch_up" && cur.NextFire != nil {
					next = cur.NextFire
				} else {
					next, err = d.Next(now.Add(-time.Nanosecond))
					if err != nil {
						return state.DeploymentRecord{}, err
					}
				}
				d.Revision = cur.Revision + 1
				defBytes, err := json.Marshal(d)
				if err != nil {
					return state.DeploymentRecord{}, err
				}
				if _, err := tx.Exec(
					`UPDATE schedules SET definition_json=?, plan_json=?, next_fire=?, effective_plan_json=? WHERE id=?`,
					defBytes, rawPlan, scheduleTime(next), sc.EffectivePlanJSON, d.ID,
				); err != nil {
					return state.DeploymentRecord{}, err
				}
			}
		}
		resources = append(resources, state.ManagedResourceRef{
			Kind:        "schedule",
			ID:          d.ID,
			Revision:    d.Revision,
			ContentHash: sc.ContentHash,
		})
	}

	// 3. Triggers.
	for _, trOp := range op.Triggers {
		tr := trOp.Trigger
		tr.ManagedBy = op.Name
		if trOp.IsCreate {
			if _, gErr := getTriggerQuery(tx, tr.ID); gErr == nil {
				return state.DeploymentRecord{}, fmt.Errorf("%w: trigger %q already exists", state.ErrDeploymentOwnership, tr.ID)
			}
			if err := tr.Normalize(); err != nil {
				return state.DeploymentRecord{}, err
			}
			tr.Revision = 1
			raw, err := triggerSummaryBytes(tr)
			if err != nil {
				return state.DeploymentRecord{}, err
			}
			if _, err := tx.Exec(
				`INSERT INTO triggers(id, definition_json, secret, created_at, effective_plan_json) VALUES (?,?,?,?,?)`,
				tr.ID, raw, tr.Secret, rfc3339(now), trOp.EffectivePlanJSON,
			); err != nil {
				return state.DeploymentRecord{}, err
			}
		} else {
			cur, err := getTriggerQuery(tx, tr.ID)
			if err != nil {
				return state.DeploymentRecord{}, err
			}
			if cur.Archived && cur.ManagedBy != op.Name {
				return state.DeploymentRecord{}, state.ErrAutomationArchived
			}
			if cur.ManagedBy != op.Name && !op.Force {
				return state.DeploymentRecord{}, fmt.Errorf("%w: trigger %q is not managed by deployment %q", state.ErrDeploymentOwnership, tr.ID, op.Name)
			}
			if trOp.ExpectedRevision > 0 && cur.Revision != trOp.ExpectedRevision {
				return state.DeploymentRecord{}, fmt.Errorf("%w: trigger %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, tr.ID, cur.Revision, trOp.ExpectedRevision)
			}
			if cur.Archived {
				if _, err := tx.Exec(`DELETE FROM automation_switches WHERE kind='triggers' AND id=?`, tr.ID); err != nil {
					return state.DeploymentRecord{}, err
				}
			}
			if trOp.Noop && !trOp.RotateSecret && cur.ManagedBy == op.Name {
				tr.Revision = cur.Revision
			} else {
				prevSec := cur.PreviousSecret
				prevUntil := cur.PreviousSecretUntil
				if trOp.RotateSecret && tr.Secret != "" && tr.Secret != cur.Secret {
					if trOp.GraceSeconds > 0 {
						prevSec = cur.Secret
						u := now.Add(time.Duration(trOp.GraceSeconds) * time.Second)
						prevUntil = &u
					} else {
						prevSec = ""
						prevUntil = nil
					}
				} else if tr.Secret == "" {
					tr.Secret = cur.Secret
				}
				if err := tr.Normalize(); err != nil {
					return state.DeploymentRecord{}, err
				}
				tr.Revision = cur.Revision + 1
				raw, err := triggerSummaryBytes(tr)
				if err != nil {
					return state.DeploymentRecord{}, err
				}
				var prevUntilArg any
				if prevUntil != nil {
					prevUntilArg = rfc3339(*prevUntil)
				}
				if _, err := tx.Exec(
					`UPDATE triggers SET definition_json=?, secret=?, previous_secret=?, previous_secret_until=?, effective_plan_json=? WHERE id=?`,
					raw, tr.Secret, prevSec, prevUntilArg, trOp.EffectivePlanJSON, tr.ID,
				); err != nil {
					return state.DeploymentRecord{}, err
				}
			}
		}
		resources = append(resources, state.ManagedResourceRef{
			Kind:        "trigger",
			ID:          tr.ID,
			Revision:    tr.Revision,
			ContentHash: trOp.ContentHash,
		})
	}

	// 4. Subscriptions.
	for _, subOp := range op.Subscriptions {
		sub := subOp.Subscription
		sub.ManagedBy = op.Name
		if subOp.IsCreate {
			if _, gErr := getSubscriptionQuery(tx, sub.ID); gErr == nil {
				return state.DeploymentRecord{}, fmt.Errorf("%w: subscription %q already exists", state.ErrDeploymentOwnership, sub.ID)
			}
			if err := sub.Normalize(); err != nil {
				return state.DeploymentRecord{}, err
			}
			sub.Revision = 1
			raw, err := json.Marshal(sub)
			if err != nil {
				return state.DeploymentRecord{}, err
			}
			if _, err := tx.Exec(`INSERT INTO subscriptions(id, definition_json, secret) VALUES (?,?,?)`, sub.ID, raw, sub.Secret); err != nil {
				return state.DeploymentRecord{}, err
			}
			if err := saveSubscriptionRevisionTx(tx, sub, raw, now); err != nil {
				return state.DeploymentRecord{}, err
			}
		} else {
			cur, err := getSubscriptionQuery(tx, sub.ID)
			if err != nil {
				return state.DeploymentRecord{}, err
			}
			if cur.Archived && cur.ManagedBy != op.Name {
				return state.DeploymentRecord{}, state.ErrAutomationArchived
			}
			if cur.ManagedBy != op.Name && !op.Force {
				return state.DeploymentRecord{}, fmt.Errorf("%w: subscription %q is not managed by deployment %q", state.ErrDeploymentOwnership, sub.ID, op.Name)
			}
			if subOp.ExpectedRevision > 0 && cur.Revision != subOp.ExpectedRevision {
				return state.DeploymentRecord{}, fmt.Errorf("%w: subscription %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, sub.ID, cur.Revision, subOp.ExpectedRevision)
			}
			if cur.Archived {
				if _, err := tx.Exec(`DELETE FROM automation_switches WHERE kind='subscriptions' AND id=?`, sub.ID); err != nil {
					return state.DeploymentRecord{}, err
				}
			}
			if subOp.Noop && !subOp.RotateSecret && cur.ManagedBy == op.Name {
				sub.Revision = cur.Revision
			} else {
				if !subOp.RotateSecret || sub.Secret == "" {
					sub.Secret = cur.Secret
				}
				if err := sub.Normalize(); err != nil {
					return state.DeploymentRecord{}, err
				}
				if curRaw, mErr := json.Marshal(cur); mErr == nil {
					_ = saveSubscriptionRevisionTx(tx, cur, curRaw, now)
				}
				sub.Revision = cur.Revision + 1
				raw, err := json.Marshal(sub)
				if err != nil {
					return state.DeploymentRecord{}, err
				}
				if _, err := tx.Exec(`UPDATE subscriptions SET definition_json=?, secret=? WHERE id=?`, raw, sub.Secret, sub.ID); err != nil {
					return state.DeploymentRecord{}, err
				}
				if err := saveSubscriptionRevisionTx(tx, sub, raw, now); err != nil {
					return state.DeploymentRecord{}, err
				}
				if subOp.CancelPending {
					if err := cancelPendingSubscriptionDeliveriesTx(tx, sub.ID, "cancelled on declarative deployment update"); err != nil {
						return state.DeploymentRecord{}, err
					}
				}
			}
		}
		resources = append(resources, state.ManagedResourceRef{
			Kind:        "subscription",
			ID:          sub.ID,
			Revision:    sub.Revision,
			ContentHash: subOp.ContentHash,
		})
	}

	// 5. Archive resources removed from this deployment manifest.
	for _, ar := range op.ArchiveSchedules {
		cur, err := getScheduleQuery(tx, ar.ID)
		if err != nil {
			continue
		}
		if !cur.Archived {
			if cur.ManagedBy != op.Name && !op.Force {
				return state.DeploymentRecord{}, fmt.Errorf("%w: schedule %q is no longer managed by %q", state.ErrDeploymentOwnership, ar.ID, op.Name)
			}
			if ar.ExpectedRevision > 0 && cur.Revision != ar.ExpectedRevision && !op.Force {
				return state.DeploymentRecord{}, fmt.Errorf("%w: schedule %q drifted to revision %d (expected %d)", state.ErrAutomationRevisionConflict, ar.ID, cur.Revision, ar.ExpectedRevision)
			}
			if err := archiveScheduleTx(tx, &cur, now); err != nil {
				return state.DeploymentRecord{}, err
			}
		}
		resources = append(resources, state.ManagedResourceRef{
			Kind:     "schedule",
			ID:       ar.ID,
			Revision: cur.Revision,
			Archived: true,
		})
	}
	for _, ar := range op.ArchiveTriggers {
		cur, err := getTriggerQuery(tx, ar.ID)
		if err != nil {
			continue
		}
		if !cur.Archived {
			if cur.ManagedBy != op.Name && !op.Force {
				return state.DeploymentRecord{}, fmt.Errorf("%w: trigger %q is no longer managed by %q", state.ErrDeploymentOwnership, ar.ID, op.Name)
			}
			if ar.ExpectedRevision > 0 && cur.Revision != ar.ExpectedRevision && !op.Force {
				return state.DeploymentRecord{}, fmt.Errorf("%w: trigger %q drifted to revision %d (expected %d)", state.ErrAutomationRevisionConflict, ar.ID, cur.Revision, ar.ExpectedRevision)
			}
			cur.Enabled = false
			cur.Archived = true
			cur.ArchivedAt = &now
			cur.Revision++
			raw, err := triggerSummaryBytes(cur)
			if err != nil {
				return state.DeploymentRecord{}, err
			}
			if _, err := tx.Exec(`UPDATE triggers SET definition_json=? WHERE id=?`, raw, ar.ID); err != nil {
				return state.DeploymentRecord{}, err
			}
			if _, err := tx.Exec(`INSERT INTO automation_switches(kind,id,enabled) VALUES('triggers',?,0) ON CONFLICT(kind,id) DO UPDATE SET enabled=0`, ar.ID); err != nil {
				return state.DeploymentRecord{}, err
			}
		}
		resources = append(resources, state.ManagedResourceRef{
			Kind:     "trigger",
			ID:       ar.ID,
			Revision: cur.Revision,
			Archived: true,
		})
	}
	for _, ar := range op.ArchiveSubscriptions {
		cur, err := getSubscriptionQuery(tx, ar.ID)
		if err != nil {
			continue
		}
		if !cur.Archived {
			if cur.ManagedBy != op.Name && !op.Force {
				return state.DeploymentRecord{}, fmt.Errorf("%w: subscription %q is no longer managed by %q", state.ErrDeploymentOwnership, ar.ID, op.Name)
			}
			if ar.ExpectedRevision > 0 && cur.Revision != ar.ExpectedRevision && !op.Force {
				return state.DeploymentRecord{}, fmt.Errorf("%w: subscription %q drifted to revision %d (expected %d)", state.ErrAutomationRevisionConflict, ar.ID, cur.Revision, ar.ExpectedRevision)
			}
			if curRaw, mErr := json.Marshal(cur); mErr == nil {
				_ = saveSubscriptionRevisionTx(tx, cur, curRaw, now)
			}
			cur.Enabled = false
			cur.Archived = true
			cur.ArchivedAt = &now
			cur.Revision++
			raw, err := json.Marshal(cur)
			if err != nil {
				return state.DeploymentRecord{}, err
			}
			if _, err := tx.Exec(`UPDATE subscriptions SET definition_json=? WHERE id=?`, raw, ar.ID); err != nil {
				return state.DeploymentRecord{}, err
			}
			if err := saveSubscriptionRevisionTx(tx, cur, raw, now); err != nil {
				return state.DeploymentRecord{}, err
			}
			if _, err := tx.Exec(`INSERT INTO automation_switches(kind,id,enabled) VALUES('subscriptions',?,0) ON CONFLICT(kind,id) DO UPDATE SET enabled=0`, ar.ID); err != nil {
				return state.DeploymentRecord{}, err
			}
			if ar.CancelPending {
				if err := cancelPendingSubscriptionDeliveriesTx(tx, ar.ID, "cancelled on declarative deployment archive"); err != nil {
					return state.DeploymentRecord{}, err
				}
			}
		}
		resources = append(resources, state.ManagedResourceRef{
			Kind:     "subscription",
			ID:       ar.ID,
			Revision: cur.Revision,
			Archived: true,
		})
	}

	// 6. Persist DeploymentRecord.
	rec := state.DeploymentRecord{
		Name:           op.Name,
		Revision:       curDepRev + 1,
		ManifestDigest: op.ManifestDigest,
		ManifestJSON:   op.SanitizedManifestJSON,
		Resources:      resources,
		State:          "active",
		CallerID:       op.CallerID,
		AuthRevision:   op.AuthRevision,
		UpdatedAt:      now,
	}
	if !depExists {
		rec.Revision = 1
		rec.CreatedAt = now
	} else {
		rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, curCreatedStr)
	}
	if len(rec.ManifestJSON) == 0 {
		rec.ManifestJSON = json.RawMessage(`{}`)
	}
	resBytes, err := json.Marshal(rec.Resources)
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	if _, err := tx.Exec(
		`INSERT INTO automation_deployments(name, revision, manifest_digest, manifest_json, resources_json, state, caller_id, auth_revision, created_at, updated_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(name) DO UPDATE SET
			revision=excluded.revision,
			manifest_digest=excluded.manifest_digest,
			manifest_json=excluded.manifest_json,
			resources_json=excluded.resources_json,
			state=excluded.state,
			caller_id=excluded.caller_id,
			auth_revision=excluded.auth_revision,
			updated_at=excluded.updated_at`,
		rec.Name, rec.Revision, rec.ManifestDigest, rec.ManifestJSON, resBytes, rec.State, rec.CallerID, rec.AuthRevision, rfc3339(rec.CreatedAt), rfc3339(rec.UpdatedAt),
	); err != nil {
		return state.DeploymentRecord{}, err
	}

	if err := tx.Commit(); err != nil {
		return state.DeploymentRecord{}, err
	}
	return rec, nil
}

func archiveScheduleTx(tx *sql.Tx, cur *schedule.Schedule, now time.Time) error {
	cur.Definition.Archived = true
	cur.Definition.ArchivedAt = &now
	cur.Definition.Revision = cur.Revision + 1
	defBytes, err := json.Marshal(cur.Definition)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO automation_switches(kind,id,enabled) VALUES('schedules',?,0) ON CONFLICT(kind,id) DO UPDATE SET enabled=0`, cur.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE schedules SET definition_json=?, next_fire=NULL WHERE id=?`, defBytes, cur.ID); err != nil {
		return err
	}
	cur.Paused = true
	cur.NextFire = nil
	return nil
}

// RemoveDeploymentAtomic archives all active automation resources managed by
// name, marks the deployment archived, retains delivery/fire/run history, and
// never cancels or mutates active runs.
func (s *Store) RemoveDeploymentAtomic(name string, expectedRevision int64, force bool, cancelPending bool, now time.Time) (state.DeploymentRecord, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`UPDATE automation_deployments SET revision=revision WHERE name=?`, name); err != nil {
		return state.DeploymentRecord{}, err
	}

	var rec state.DeploymentRecord
	var manifestRaw, resourcesRaw []byte
	var createdStr, updatedStr string
	err = tx.QueryRow(
		`SELECT name, revision, manifest_digest, manifest_json, resources_json, state, caller_id, auth_revision, created_at, updated_at
		 FROM automation_deployments WHERE name=?`,
		name,
	).Scan(&rec.Name, &rec.Revision, &rec.ManifestDigest, &manifestRaw, &resourcesRaw, &rec.State, &rec.CallerID, &rec.AuthRevision, &createdStr, &updatedStr)
	if err == sql.ErrNoRows {
		return state.DeploymentRecord{}, fmt.Errorf("muxlio: deployment %q not found", name)
	}
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	if expectedRevision > 0 && rec.Revision != expectedRevision && !force {
		return state.DeploymentRecord{}, fmt.Errorf("%w: deployment %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, name, rec.Revision, expectedRevision)
	}
	rec.ManifestJSON = json.RawMessage(manifestRaw)
	_ = json.Unmarshal(resourcesRaw, &rec.Resources)
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
	if rec.State == "archived" {
		return rec, nil
	}

	updatedRefs := make([]state.ManagedResourceRef, 0, len(rec.Resources))
	for _, ref := range rec.Resources {
		switch ref.Kind {
		case "workflow":
			// Workflows remain immutable in registry so existing runs & history stay reproducible.
			updatedRefs = append(updatedRefs, ref)
		case "schedule":
			cur, gErr := getScheduleQuery(tx, ref.ID)
			if gErr != nil {
				ref.Archived = true
				updatedRefs = append(updatedRefs, ref)
				continue
			}
			if !cur.Archived {
				if cur.ManagedBy != name && !force {
					return state.DeploymentRecord{}, fmt.Errorf("%w: schedule %q is not managed by deployment %q", state.ErrDeploymentOwnership, ref.ID, name)
				}
				if ref.Revision > 0 && cur.Revision != ref.Revision && !force {
					return state.DeploymentRecord{}, fmt.Errorf("%w: schedule %q drifted from revision %d to %d", state.ErrAutomationRevisionConflict, ref.ID, ref.Revision, cur.Revision)
				}
				if err := archiveScheduleTx(tx, &cur, now); err != nil {
					return state.DeploymentRecord{}, err
				}
			}
			ref.Revision = cur.Revision
			ref.Archived = true
			updatedRefs = append(updatedRefs, ref)

		case "trigger":
			cur, gErr := getTriggerQuery(tx, ref.ID)
			if gErr != nil {
				ref.Archived = true
				updatedRefs = append(updatedRefs, ref)
				continue
			}
			if !cur.Archived {
				if cur.ManagedBy != name && !force {
					return state.DeploymentRecord{}, fmt.Errorf("%w: trigger %q is not managed by deployment %q", state.ErrDeploymentOwnership, ref.ID, name)
				}
				if ref.Revision > 0 && cur.Revision != ref.Revision && !force {
					return state.DeploymentRecord{}, fmt.Errorf("%w: trigger %q drifted from revision %d to %d", state.ErrAutomationRevisionConflict, ref.ID, ref.Revision, cur.Revision)
				}
				cur.Enabled = false
				cur.Archived = true
				cur.ArchivedAt = &now
				cur.Revision++
				raw, err := triggerSummaryBytes(cur)
				if err != nil {
					return state.DeploymentRecord{}, err
				}
				if _, err := tx.Exec(`UPDATE triggers SET definition_json=? WHERE id=?`, raw, ref.ID); err != nil {
					return state.DeploymentRecord{}, err
				}
				if _, err := tx.Exec(`INSERT INTO automation_switches(kind,id,enabled) VALUES('triggers',?,0) ON CONFLICT(kind,id) DO UPDATE SET enabled=0`, ref.ID); err != nil {
					return state.DeploymentRecord{}, err
				}
			}
			ref.Revision = cur.Revision
			ref.Archived = true
			updatedRefs = append(updatedRefs, ref)

		case "subscription":
			cur, gErr := getSubscriptionQuery(tx, ref.ID)
			if gErr != nil {
				ref.Archived = true
				updatedRefs = append(updatedRefs, ref)
				continue
			}
			if !cur.Archived {
				if cur.ManagedBy != name && !force {
					return state.DeploymentRecord{}, fmt.Errorf("%w: subscription %q is not managed by deployment %q", state.ErrDeploymentOwnership, ref.ID, name)
				}
				if ref.Revision > 0 && cur.Revision != ref.Revision && !force {
					return state.DeploymentRecord{}, fmt.Errorf("%w: subscription %q drifted from revision %d to %d", state.ErrAutomationRevisionConflict, ref.ID, ref.Revision, cur.Revision)
				}
				if curRaw, mErr := json.Marshal(cur); mErr == nil {
					_ = saveSubscriptionRevisionTx(tx, cur, curRaw, now)
				}
				cur.Enabled = false
				cur.Archived = true
				cur.ArchivedAt = &now
				cur.Revision++
				raw, err := json.Marshal(cur)
				if err != nil {
					return state.DeploymentRecord{}, err
				}
				if _, err := tx.Exec(`UPDATE subscriptions SET definition_json=?, secret=? WHERE id=?`, raw, cur.Secret, ref.ID); err != nil {
					return state.DeploymentRecord{}, err
				}
				if err := saveSubscriptionRevisionTx(tx, cur, raw, now); err != nil {
					return state.DeploymentRecord{}, err
				}
				if _, err := tx.Exec(`INSERT INTO automation_switches(kind,id,enabled) VALUES('subscriptions',?,0) ON CONFLICT(kind,id) DO UPDATE SET enabled=0`, ref.ID); err != nil {
					return state.DeploymentRecord{}, err
				}
				if cancelPending {
					if err := cancelPendingSubscriptionDeliveriesTx(tx, ref.ID, "cancelled on declarative deployment removal"); err != nil {
						return state.DeploymentRecord{}, err
					}
				}
			}
			ref.Revision = cur.Revision
			ref.Archived = true
			updatedRefs = append(updatedRefs, ref)
		}
	}

	rec.Revision++
	rec.State = "archived"
	rec.Resources = updatedRefs
	rec.UpdatedAt = now
	resBytes, err := json.Marshal(rec.Resources)
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	if _, err := tx.Exec(
		`UPDATE automation_deployments SET revision=?, resources_json=?, state='archived', updated_at=? WHERE name=?`,
		rec.Revision, resBytes, rfc3339(now), name,
	); err != nil {
		return state.DeploymentRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return state.DeploymentRecord{}, err
	}
	return rec, nil
}
