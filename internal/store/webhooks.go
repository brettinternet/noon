package store

import (
	"database/sql"
	"fmt"
	"time"
)

const (
	webhookDeliveryRetentionAge = 7 * 24 * time.Hour
	webhookDeliveryRetentionMax = 1000
)

func (s *Store) hasWebhookDelivery(tx *sql.Tx, projectID int64, job, deliveryID string, now time.Time) (bool, error) {
	if !s.hasWebhookDeliveries || deliveryID == "" {
		return false, nil
	}
	cutoff := FormatTime(now.Add(-webhookDeliveryRetentionAge))
	var seen bool
	err := tx.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM webhook_deliveries WHERE project_id=? AND job=? AND delivery_id=? AND received_at>=?)`,
		projectID, job, deliveryID, cutoff,
	).Scan(&seen)
	if err != nil {
		return false, fmt.Errorf("check webhook delivery replay: %w", err)
	}
	return seen, nil
}

func (s *Store) recordWebhookDelivery(tx *sql.Tx, projectID int64, job, deliveryID string, now time.Time) error {
	if !s.hasWebhookDeliveries || deliveryID == "" {
		return nil
	}
	stamp := FormatTime(now)
	if _, err := tx.Exec(
		`INSERT INTO webhook_deliveries(project_id, job, delivery_id, received_at) VALUES(?, ?, ?, ?)
		 ON CONFLICT(project_id, job, delivery_id) DO UPDATE SET received_at=excluded.received_at`,
		projectID, job, deliveryID, stamp,
	); err != nil {
		return fmt.Errorf("record webhook delivery: %w", err)
	}
	return s.pruneWebhookDeliveries(tx, projectID, job, now)
}

func (s *Store) pruneWebhookDeliveries(tx *sql.Tx, projectID int64, job string, now time.Time) error {
	cutoff := FormatTime(now.Add(-webhookDeliveryRetentionAge))
	if _, err := tx.Exec(
		`DELETE FROM webhook_deliveries WHERE project_id=? AND job=? AND received_at < ?`,
		projectID, job, cutoff,
	); err != nil {
		return fmt.Errorf("prune expired webhook deliveries: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM webhook_deliveries
		 WHERE project_id=? AND job=? AND delivery_id NOT IN (
		   SELECT delivery_id FROM webhook_deliveries
		   WHERE project_id=? AND job=?
		   ORDER BY received_at DESC, delivery_id DESC
		   LIMIT ?
		 )`,
		projectID, job, projectID, job, webhookDeliveryRetentionMax,
	); err != nil {
		return fmt.Errorf("prune excess webhook deliveries: %w", err)
	}
	return nil
}
