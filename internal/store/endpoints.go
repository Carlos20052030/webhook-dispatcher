package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Carlos20052030/webhook-dispatcher/internal/idgen"
)

var ErrNotFound = errors.New("not found")

type Endpoint struct {
	ID                    string
	UserID                string
	URL                   string
	Secret                string
	Active                bool
	Subscriptions         []string
	CreatedAt             time.Time
	LastDeliveryStatus    sql.NullString // pending|queued|in_flight|succeeded|dead (nullable)
}

// CreateEndpoint inserts the endpoint and its subscriptions atomically.
// A partial insert would leave a webhook that never fires.
func (s *Store) CreateEndpoint(ctx context.Context, e *Endpoint) error {
	tx, err := s.BeginTx(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, `
		INSERT INTO endpoints (id, user_id, url, secret, active, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		e.ID, e.UserID, e.URL, e.Secret, e.Active, e.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert endpoint: %w", err)
	}

	for _, evt := range e.Subscriptions {
		if _, err := tx.Exec(ctx,
			`INSERT INTO endpoint_subscriptions (endpoint_id, event_type)
			 VALUES ($1, $2)`, e.ID, evt,
		); err != nil {
			return fmt.Errorf("insert subscription %q: %w", evt, err)
		}
	}

	return tx.Commit(ctx)
}

// ListEndpointsByUser hydrates subscriptions in one query. Secret is
// returned: the API layer decides when to expose it.
func (s *Store) ListEndpointsByUser(ctx context.Context, userID string) ([]Endpoint, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT e.id, e.user_id, e.url, e.secret, e.active, e.created_at,
		       e.last_delivery_status,
		       COALESCE(
		         array_agg(es.event_type) FILTER (WHERE es.event_type IS NOT NULL),
		         '{}'
		       )
		FROM endpoints e
		LEFT JOIN endpoint_subscriptions es ON es.endpoint_id = e.id
		WHERE e.user_id = $1
		GROUP BY e.id
		ORDER BY e.created_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("query endpoints: %w", err)
	}
	defer rows.Close()

	var out []Endpoint
	for rows.Next() {
		var e Endpoint
		if err := rows.Scan(&e.ID, &e.UserID, &e.URL, &e.Secret,
			&e.Active, &e.CreatedAt, &e.LastDeliveryStatus, &e.Subscriptions); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// CountEndpointsByUser returns the number of endpoints owned by userID.
func (s *Store) CountEndpointsByUser(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM endpoints WHERE user_id = $1`, userID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count endpoints: %w", err)
	}
	return n, nil
}

// DeleteEndpoint scopes the DELETE to userID. ErrNotFound is returned when
// the row is missing OR owned by another user, so the handler can 404 both
// without leaking ownership.
func (s *Store) DeleteEndpoint(ctx context.Context, userID, id string) error {
	res, err := s.pool.Exec(ctx,
		`DELETE FROM endpoints WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return fmt.Errorf("delete endpoint: %w", err)
	}
	n := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetEndpointByID returns an endpoint by ID, or ErrNotFound if not found
// or owned by another user.
func (s *Store) GetEndpointByID(ctx context.Context, userID, id string) (*Endpoint, error) {
	var e Endpoint
	err := s.pool.QueryRow(ctx, `
		SELECT e.id, e.user_id, e.url, e.secret, e.active, e.created_at,
		       e.last_delivery_status,
		       COALESCE(
		         array_agg(es.event_type) FILTER (WHERE es.event_type IS NOT NULL),
		         '{}'
		       )
		FROM endpoints e
		LEFT JOIN endpoint_subscriptions es ON es.endpoint_id = e.id
		WHERE e.id = $1 AND e.user_id = $2
		GROUP BY e.id`, id, userID).Scan(&e.ID, &e.UserID, &e.URL, &e.Secret,
		&e.Active, &e.CreatedAt, &e.LastDeliveryStatus, &e.Subscriptions)
	if err != nil {
		return nil, ErrNotFound
	}
	return &e, nil
}

// CreateTestDelivery creates a delivery for a specific endpoint, bypassing
// subscription checks. Used for the "Send Test" feature.
func (s *Store) CreateTestDelivery(ctx context.Context, userID, endpointID, eventType string, payload []byte) (string, error) {
	// First verify the endpoint exists and belongs to the user
	_, err := s.GetEndpointByID(ctx, userID, endpointID)
	if err != nil {
		return "", err
	}

	tx, err := s.BeginTx(ctx)
	if err != nil {
		return "", fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	eventID, err := idgen.UUIDv7()
	if err != nil {
		return "", fmt.Errorf("gen event id: %w", err)
	}

	deliveryID, err := idgen.UUIDv7()
	if err != nil {
		return "", fmt.Errorf("gen delivery id: %w", err)
	}

	// Insert a synthetic event record
	_, err = tx.Exec(ctx,
		`INSERT INTO seen_events (event_id) VALUES ($1)`,
		eventID)
	if err != nil {
		return "", fmt.Errorf("insert seen_events: %w", err)
	}

	// Create the delivery directly for this endpoint
	_, err = tx.Exec(ctx, `
		INSERT INTO deliveries (
			id, event_id, endpoint_id, user_id, event_type, payload,
			status, attempts, next_attempt_at
		) VALUES ($1, $2, $3, $4, $5, $6::jsonb, 'pending', 0, now())`,
		deliveryID, eventID, endpointID, userID, eventType, string(payload))
	if err != nil {
		return "", fmt.Errorf("insert delivery: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit: %w", err)
	}
	return deliveryID, nil
}