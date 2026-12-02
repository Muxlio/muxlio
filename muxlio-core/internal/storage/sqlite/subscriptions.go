package sqlite

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/subscription"
)

var (
	_ subscription.Store      = (*Store)(nil)
	_ subscription.AdminStore = (*Store)(nil)
)

func getSubscriptionQuery(q interface {
	QueryRow(string, ...any) *sql.Row
}, id string) (subscription.Subscription, error) {
	var raw []byte
	var sub subscription.Subscription
	err := q.QueryRow(`SELECT definition_json, secret FROM subscriptions WHERE id=?`, id).Scan(&raw, &sub.Secret)
	if err == sql.ErrNoRows {
		return sub, fmt.Errorf("muxlio: subscription %q not found", id)
	}
	if err != nil {
		return sub, err
	}
	if err := json.Unmarshal(raw, &sub); err != nil {
		return sub, err
	}
	if sub.Revision <= 0 {
		sub.Revision = 1
	}
	return sub, nil
}

func saveSubscriptionRevisionTx(tx *sql.Tx, sub subscription.Subscription, raw []byte, now time.Time) error {
	_, err := tx.Exec(
		`INSERT INTO subscription_revisions(subscription_id, revision, definition_json, secret, created_at)
		 VALUES (?,?,?,?,?)
		 ON CONFLICT(subscription_id, revision) DO UPDATE SET definition_json=excluded.definition_json, secret=excluded.secret`,
		sub.ID, sub.Revision, raw, sub.Secret, rfc3339(now),
	)
	return err
}

func cancelPendingSubscriptionDeliveriesTx(tx *sql.Tx, subscriptionID, reason string) error {
	rows, err := tx.Query(`SELECT id, record_json FROM subscription_deliveries WHERE subscription_id=? AND state IN ('pending','requeued')`, subscriptionID)
	if err != nil {
		return err
	}
	var items []subscription.Delivery
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		var d subscription.Delivery
		if err := decodeSubscriptionDelivery(raw, &d); err != nil {
			rows.Close()
			return err
		}
		d.State = subscription.StateCancelled
		d.NextAttemptAt = nil
		d.LastError = reason
		items = append(items, d)
	}
	rows.Close()
	for _, d := range items {
		raw, err := json.Marshal(d)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE subscription_deliveries SET state=?, due=0, record_json=? WHERE id=?`, d.State, raw, d.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) CreateSubscription(sub subscription.Subscription) error {
	if err := sub.Normalize(); err != nil {
		return err
	}
	sub.Revision = 1
	raw, err := json.Marshal(sub)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO subscriptions(id, definition_json, secret) VALUES (?,?,?)`, sub.ID, raw, sub.Secret); err != nil {
		return err
	}
	if err := saveSubscriptionRevisionTx(tx, sub, raw, time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetSubscription(id string) (subscription.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return getSubscriptionQuery(s.db, id)
}

func (s *Store) GetSubscriptionRevision(id string, revision int64) (subscription.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw []byte
	var sub subscription.Subscription
	err := s.db.QueryRow(`SELECT definition_json, secret FROM subscription_revisions WHERE subscription_id=? AND revision=?`, id, revision).Scan(&raw, &sub.Secret)
	if err == sql.ErrNoRows {
		if revision == 1 {
			return getSubscriptionQuery(s.db, id)
		}
		return sub, fmt.Errorf("muxlio: subscription %q revision %d not found", id, revision)
	}
	if err != nil {
		return sub, err
	}
	if err := json.Unmarshal(raw, &sub); err != nil {
		return sub, err
	}
	sub.Revision = revision
	return sub, nil
}

func (s *Store) ListSubscriptions() ([]subscription.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT definition_json, secret FROM subscriptions ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []subscription.Subscription{}
	for rows.Next() {
		var raw []byte
		var sub subscription.Subscription
		if err := rows.Scan(&raw, &sub.Secret); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &sub); err != nil {
			return nil, err
		}
		if sub.Revision <= 0 {
			sub.Revision = 1
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

func (s *Store) UpdateSubscription(updated subscription.Subscription, expectedRevision int64, cancelPending bool) (subscription.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return subscription.Subscription{}, err
	}
	defer tx.Rollback()
	cur, err := getSubscriptionQuery(tx, updated.ID)
	if err != nil {
		return subscription.Subscription{}, err
	}
	if cur.Archived {
		return subscription.Subscription{}, state.ErrAutomationArchived
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return subscription.Subscription{}, fmt.Errorf("%w: subscription %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, updated.ID, cur.Revision, expectedRevision)
	}
	if updated.Secret == "" {
		updated.Secret = cur.Secret
	}
	if err := updated.Normalize(); err != nil {
		return subscription.Subscription{}, err
	}
	// Ensure revision 1 is snapshotted before advancing if migrated from pre-F13 DB.
	if curRaw, mErr := json.Marshal(cur); mErr == nil {
		_ = saveSubscriptionRevisionTx(tx, cur, curRaw, time.Now().UTC())
	}
	updated.Revision = cur.Revision + 1
	raw, err := json.Marshal(updated)
	if err != nil {
		return subscription.Subscription{}, err
	}
	if _, err := tx.Exec(`UPDATE subscriptions SET definition_json=?, secret=? WHERE id=?`, raw, updated.Secret, updated.ID); err != nil {
		return subscription.Subscription{}, err
	}
	if err := saveSubscriptionRevisionTx(tx, updated, raw, time.Now().UTC()); err != nil {
		return subscription.Subscription{}, err
	}
	if cancelPending {
		if err := cancelPendingSubscriptionDeliveriesTx(tx, updated.ID, "cancelled on subscription update"); err != nil {
			return subscription.Subscription{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return subscription.Subscription{}, err
	}
	return updated, nil
}

func (s *Store) SetSubscriptionEnabledCAS(id string, enabled bool, expectedRevision int64, cancelPending bool) (subscription.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return subscription.Subscription{}, err
	}
	defer tx.Rollback()
	cur, err := getSubscriptionQuery(tx, id)
	if err != nil {
		return subscription.Subscription{}, err
	}
	if cur.Archived {
		return subscription.Subscription{}, state.ErrAutomationArchived
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return subscription.Subscription{}, fmt.Errorf("%w: subscription %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, id, cur.Revision, expectedRevision)
	}
	cur.Enabled = enabled
	cur.Revision++
	raw, err := json.Marshal(cur)
	if err != nil {
		return subscription.Subscription{}, err
	}
	if _, err := tx.Exec(`UPDATE subscriptions SET definition_json=? WHERE id=?`, raw, id); err != nil {
		return subscription.Subscription{}, err
	}
	if err := saveSubscriptionRevisionTx(tx, cur, raw, time.Now().UTC()); err != nil {
		return subscription.Subscription{}, err
	}
	if !enabled && cancelPending {
		if err := cancelPendingSubscriptionDeliveriesTx(tx, id, "cancelled on subscription disable"); err != nil {
			return subscription.Subscription{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return subscription.Subscription{}, err
	}
	return cur, nil
}

func (s *Store) RotateSubscriptionSecret(id, newSecret string, expectedRevision int64, cancelPending bool) (subscription.Subscription, error) {
	if len([]byte(newSecret)) < subscription.MinSecretBytes {
		return subscription.Subscription{}, fmt.Errorf("muxlio: secret must be at least %d bytes", subscription.MinSecretBytes)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return subscription.Subscription{}, err
	}
	defer tx.Rollback()
	cur, err := getSubscriptionQuery(tx, id)
	if err != nil {
		return subscription.Subscription{}, err
	}
	if cur.Archived {
		return subscription.Subscription{}, state.ErrAutomationArchived
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return subscription.Subscription{}, fmt.Errorf("%w: subscription %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, id, cur.Revision, expectedRevision)
	}
	cur.Secret = newSecret
	cur.Revision++
	raw, err := json.Marshal(cur)
	if err != nil {
		return subscription.Subscription{}, err
	}
	if _, err := tx.Exec(`UPDATE subscriptions SET definition_json=?, secret=? WHERE id=?`, raw, newSecret, id); err != nil {
		return subscription.Subscription{}, err
	}
	if err := saveSubscriptionRevisionTx(tx, cur, raw, time.Now().UTC()); err != nil {
		return subscription.Subscription{}, err
	}
	if cancelPending {
		if err := cancelPendingSubscriptionDeliveriesTx(tx, id, "cancelled on subscription secret rotation"); err != nil {
			return subscription.Subscription{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return subscription.Subscription{}, err
	}
	return cur, nil
}

func (s *Store) ArchiveSubscription(id string, expectedRevision int64, cancelPending bool) (subscription.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return subscription.Subscription{}, err
	}
	defer tx.Rollback()
	cur, err := getSubscriptionQuery(tx, id)
	if err != nil {
		return subscription.Subscription{}, err
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return subscription.Subscription{}, fmt.Errorf("%w: subscription %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, id, cur.Revision, expectedRevision)
	}
	if cur.Archived {
		return cur, nil
	}
	now := time.Now().UTC()
	cur.Archived = true
	cur.ArchivedAt = &now
	cur.Enabled = false
	cur.Revision++
	raw, err := json.Marshal(cur)
	if err != nil {
		return subscription.Subscription{}, err
	}
	if _, err := tx.Exec(`UPDATE subscriptions SET definition_json=? WHERE id=?`, raw, id); err != nil {
		return subscription.Subscription{}, err
	}
	if err := saveSubscriptionRevisionTx(tx, cur, raw, now); err != nil {
		return subscription.Subscription{}, err
	}
	if cancelPending {
		if err := cancelPendingSubscriptionDeliveriesTx(tx, id, "cancelled on subscription archive"); err != nil {
			return subscription.Subscription{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return subscription.Subscription{}, err
	}
	return cur, nil
}

// DeleteSubscription disables future fanout and pending delivery while retaining
// the identity and history. IDs cannot be reused for a different receiver.
func (s *Store) DeleteSubscription(id string) error {
	_, err := s.SetSubscriptionEnabledCAS(id, false, 0, false)
	return err
}

func (s *Store) EnqueueDelivery(d subscription.Delivery) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT INTO subscription_deliveries(id,subscription_id,state,due,record_json) VALUES (?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, d.ID, d.SubscriptionID, d.State, subscriptionDue(d), raw)
	return err
}

func subscriptionDue(d subscription.Delivery) int64 {
	if d.NextAttemptAt != nil {
		return d.NextAttemptAt.UnixNano()
	}
	return 0
}

func (s *Store) GetDelivery(id string) (subscription.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return readSubscriptionDelivery(s.db, id)
}

func readSubscriptionDelivery(db *sql.DB, id string) (subscription.Delivery, error) {
	var raw []byte
	var d subscription.Delivery
	err := db.QueryRow(`SELECT record_json FROM subscription_deliveries WHERE id=?`, id).Scan(&raw)
	if err != nil {
		return d, err
	}
	err = decodeSubscriptionDelivery(raw, &d)
	return d, err
}

func decodeSubscriptionDelivery(raw []byte, d *subscription.Delivery) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(d)
}

func (s *Store) subscriptionDeliveries(where string, args ...any) ([]subscription.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT record_json FROM subscription_deliveries `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []subscription.Delivery{}
	for rows.Next() {
		var raw []byte
		var d subscription.Delivery
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := decodeSubscriptionDelivery(raw, &d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func subscriptionLimit(n int) int {
	if n <= 0 || n > 1000 {
		return 1000
	}
	return n
}

func (s *Store) ListDueDeliveries(now time.Time, limit int) ([]subscription.Delivery, error) {
	return s.subscriptionDeliveries(
		`WHERE state IN ('pending','requeued') AND due<=? AND subscription_id IN (SELECT id FROM subscriptions WHERE json_extract(definition_json,'$.enabled')=1 AND COALESCE(json_extract(definition_json,'$.archived'),0)=0) ORDER BY due,id LIMIT ?`,
		now.UnixNano(), subscriptionLimit(limit),
	)
}

func (s *Store) ListSubscriptionDeliveries(id string, limit int) ([]subscription.Delivery, error) {
	return s.subscriptionDeliveries(`WHERE subscription_id=? ORDER BY rowid DESC LIMIT ?`, id, subscriptionLimit(limit))
}

func (s *Store) ListDeadLetters(limit int) ([]subscription.Delivery, error) {
	return s.subscriptionDeliveries(`WHERE state='deadletter' ORDER BY rowid DESC LIMIT ?`, subscriptionLimit(limit))
}

func (s *Store) saveSubscriptionDelivery(d subscription.Delivery) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE subscription_deliveries SET state=?,due=?,record_json=? WHERE id=?`, d.State, subscriptionDue(d), raw, d.ID)
	return err
}

func (s *Store) RecordSubscriptionDelivery(id string, result subscription.DeliveryResult, next *time.Time, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := readSubscriptionDelivery(s.db, id)
	if err != nil {
		return err
	}
	if d.State != subscription.StatePending && d.State != subscription.StateRequeued {
		return nil
	}
	d.Attempts++
	d.NextAttemptAt = nil
	if result.Succeeded {
		d.State = subscription.StateDelivered
		d.DeliveredAt = &now
		d.LastError = ""
	} else {
		// Never persist receiver responses, target URLs or hook errors: they may
		// contain credentials or echo the original payload.
		d.LastError = "delivery failed"
		if d.Attempts > d.MaxRetries || next == nil {
			d.State = subscription.StateDeadLetter
		} else {
			d.State = subscription.StatePending
			d.NextAttemptAt = next
		}
	}
	return s.saveSubscriptionDelivery(d)
}

func (s *Store) RequeueDeadLetter(id string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := readSubscriptionDelivery(s.db, id)
	if err != nil {
		return err
	}
	if d.State != subscription.StateDeadLetter {
		return fmt.Errorf("delivery is not dead-lettered")
	}
	d.State = subscription.StateRequeued
	d.Attempts = 0
	d.NextAttemptAt = &now
	d.LastError = ""
	return s.saveSubscriptionDelivery(d)
}

func (s *Store) GetCursor(id string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var seq int
	err := s.db.QueryRow(`SELECT seq FROM subscription_cursors WHERE id=?`, id).Scan(&seq)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return seq, err
}

func (s *Store) SetCursor(id string, seq int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO subscription_cursors(id,seq) VALUES (?,?) ON CONFLICT(id) DO UPDATE SET seq=MAX(seq,excluded.seq)`, id, seq)
	return err
}
