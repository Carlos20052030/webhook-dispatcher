package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Carlos20052030/webhook-dispatcher/internal/queue"
	"github.com/Carlos20052030/webhook-dispatcher/internal/store"
)

// DeliveryReader is what the handler needs.
type DeliveryReader interface {
	ListDeliveries(ctx context.Context, userID string, f store.DeliveryFilter) ([]store.Delivery, error)
}

// DeliveryPublisher publishes a delivery to a Redis stream.
type DeliveryPublisher interface {
	Publish(ctx context.Context, stream, deliveryID string) error
}

// DeliveryStorer extends DeliveryReader with methods for individual delivery operations.
type DeliveryStorer interface {
	DeliveryReader
	ResetForResend(ctx context.Context, userID, deliveryID string) (*store.Delivery, error)
	ListDeliveryAttempts(ctx context.Context, userID, deliveryID string) ([]store.DeliveryAttempt, error)
}

type DeliveryHandler struct {
	Store     DeliveryStorer
	Publisher DeliveryPublisher
}

// List serves GET /deliveries. Requires RequireJWT upstream.
//
// Query params:
//
//	endpoint_id  filter by endpoint
//	status       pending|queued|in_flight|succeeded|dead
//	event_type   filter by event type
//	from         RFC3339 lower bound on created_at (inclusive)
//	to           RFC3339 upper bound on created_at (inclusive)
//	cursor       last ID from previous page
//	limit        1..200, default 50
func (h *DeliveryHandler) List(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	f, err := parseDeliveryFilter(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	rows, err := h.Store.ListDeliveries(r.Context(), userID, f)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	out := make([]map[string]any, 0, len(rows))
	for _, d := range rows {
		out = append(out, deliveryJSON(d))
	}

	resp := map[string]any{"deliveries": out}
	if len(rows) > 0 {
		// next_cursor is the ID of the last row; caller sends it back
		// to fetch the next page. Absent when the page is empty.
		resp["next_cursor"] = rows[len(rows)-1].ID
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *DeliveryHandler) Resend(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	deliveryID := r.PathValue("id")
	if deliveryID == "" {
		writeError(w, http.StatusBadRequest, "delivery id is required")
		return
	}

	if !isValidUUID(deliveryID) {
		writeError(w, http.StatusBadRequest, "invalid delivery id")
		return
	}

	d, err := h.Store.ResetForResend(r.Context(), userID, deliveryID)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeError(w, http.StatusNotFound, "delivery not found")
		case errors.Is(err, store.ErrConflict):
			writeError(w, http.StatusConflict, "delivery cannot be reset for resend")
		default:
			writeError(w, http.StatusInternalServerError, "internal error")
		}
		return
	}

	// Publish to Redis stream for the worker to pick up
	if err := h.Publish(r.Context(), queue.DefaultStream, d.ID); err != nil {
		slog.Error("failed to publish delivery for resend", "delivery_id", d.ID, "err", err)
		// Still return 202 since the delivery was reset; the publish failure
		// is a best-effort notification to the worker.
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"id":       d.ID,
		"status":   d.Status,
		"attempts": d.Attempts,
	})
}

// Publish publishes a delivery to the configured Redis stream.
func (h *DeliveryHandler) Publish(ctx context.Context, stream, deliveryID string) error {
	if h.Publisher == nil {
		return fmt.Errorf("publisher not configured")
	}
	return h.Publisher.Publish(ctx, stream, deliveryID)
}

func parseDeliveryFilter(r *http.Request) (store.DeliveryFilter, error) {
	q := r.URL.Query()
	f := store.DeliveryFilter{
		EndpointID: q.Get("endpoint_id"),
		Status:     q.Get("status"),
		EventType:  q.Get("event_type"),
		Cursor:     q.Get("cursor"),
	}

	if f.Status != "" && !validStatus(f.Status) {
		return f, errors.New("invalid status")
	}

	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return f, errors.New("invalid limit")
		}
		f.Limit = n
	}

	if s := q.Get("from"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return f, errors.New("invalid from, want RFC3339")
		}
		f.From = &t
	}
	if s := q.Get("to"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return f, errors.New("invalid to, want RFC3339")
		}
		f.To = &t
	}

	return f, nil
}

func validStatus(s string) bool {
	switch s {
	case "pending", "queued", "in_flight", "succeeded", "dead":
		return true
	}
	return false
}

// isValidUUID checks for canonical 36-char UUID format (8-4-4-4-12)
// with hyphens at positions 8, 13, 18, 23 and ASCII hex digits elsewhere.
func isValidUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func deliveryJSON(d store.Delivery) map[string]any {
	m := map[string]any{
		"id":          d.ID,
		"event_id":    d.EventID,
		"endpoint_id": d.EndpointID,
		"event_type":  d.EventType,
		"status":      d.Status,
		"attempts":    d.Attempts,
		"created_at":  d.CreatedAt,
		"updated_at":  d.UpdatedAt,
	}
	if d.NextAttemptAt != nil {
		m["next_attempt_at"] = *d.NextAttemptAt
	}
	return m
}

const maxAttemptErrorLen = 300

// Attempts serves GET /deliveries/{id}/attempts. Requires RequireJWT upstream.
func (h *DeliveryHandler) Attempts(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	deliveryID := r.PathValue("id")
	if deliveryID == "" {
		writeError(w, http.StatusBadRequest, "delivery id is required")
		return
	}
	if !isValidUUID(deliveryID) {
		writeError(w, http.StatusBadRequest, "invalid delivery id")
		return
	}

	rows, err := h.Store.ListDeliveryAttempts(r.Context(), userID, deliveryID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "delivery not found")
			return
		}
		slog.Error("failed to list delivery attempts", "delivery_id", deliveryID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	out := make([]map[string]any, 0, len(rows))
	for _, a := range rows {
		out = append(out, deliveryAttemptJSON(a))
	}
	writeJSON(w, http.StatusOK, map[string]any{"attempts": out})
}

func deliveryAttemptJSON(a store.DeliveryAttempt) map[string]any {
	m := map[string]any{
		"id":             a.ID,
		"delivery_id":    a.DeliveryID,
		"attempt_number": a.AttemptNumber,
		"started_at":     a.StartedAt,
		"finished_at":    a.FinishedAt,
		"duration_ms":    a.DurationMs,
	}
	if a.StatusCode != nil {
		m["status_code"] = *a.StatusCode
	}
	if a.Error != nil && *a.Error != "" {
		m["error"] = sanitizeAttemptError(*a.Error)
	}
	return m
}

func sanitizeAttemptError(msg string) string {
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "blocked ip "):
		return "destination IP blocked by security policy"
	case strings.Contains(lower, "dns resolution failed:"):
		return "dns resolution failed"
	case strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timeout"):
		return "request timed out"
	case strings.Contains(lower, "dial tcp ") || strings.Contains(lower, "dial udp "):
		return "connection failed"
	}
	if r := []rune(msg); len(r) > maxAttemptErrorLen {
		return string(r[:maxAttemptErrorLen])
	}
	return msg
}
