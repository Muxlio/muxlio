package sqlite

import (
	"fmt"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

var _ state.PrincipalAuthorityStore = (*Store)(nil)

func (s *Store) RevokePrincipal(principalID, actorID, reason string, now time.Time) error {
	principalID = strings.TrimSpace(principalID)
	if principalID == "" {
		return fmt.Errorf("principalId is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`INSERT INTO principal_revocations(principal_id, actor_id, reason, revoked_at)
		 VALUES(?,?,?,?)
		 ON CONFLICT(principal_id) DO UPDATE SET actor_id=excluded.actor_id, reason=excluded.reason, revoked_at=excluded.revoked_at`,
		principalID, strings.TrimSpace(actorID), strings.TrimSpace(reason), leaseTimestamp(now),
	)
	return err
}

func (s *Store) IsPrincipalRevoked(principalID string) (bool, error) {
	principalID = strings.TrimSpace(principalID)
	if principalID == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM principal_revocations WHERE principal_id=?`, principalID).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Store) ListPrincipalRevocations() ([]state.PrincipalRevocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT principal_id, actor_id, reason, revoked_at FROM principal_revocations ORDER BY principal_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []state.PrincipalRevocation{}
	for rows.Next() {
		var rec state.PrincipalRevocation
		var ts string
		if err := rows.Scan(&rec.PrincipalID, &rec.ActorID, &rec.Reason, &ts); err != nil {
			return nil, err
		}
		rec.RevokedAt, _ = time.Parse(time.RFC3339Nano, ts)
		out = append(out, rec)
	}
	return out, rows.Err()
}
