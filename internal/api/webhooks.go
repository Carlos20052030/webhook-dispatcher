package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Carlos20052030/webhook-dispatcher/internal/billing/domain"
	"github.com/Carlos20052030/webhook-dispatcher/internal/idgen"
	"github.com/Carlos20052030/webhook-dispatcher/internal/ssrf"
	"github.com/Carlos20052030/webhook-dispatcher/internal/store"
)

// EndpointStore is what the handler needs. Defined here (consumer side),
// not in the store package, so the fake and the real store both satisfy
// the same shape without coupling.
type EndpointStore interface {
	CreateEndpoint(ctx context.Context, e *store.Endpoint) error
	ListEndpointsByUser(ctx context.Context, userID string) ([]store.Endpoint, error)
	CountEndpointsByUser(ctx context.Context, userID string) (int, error)
	DeleteEndpoint(ctx context.Context, userID, id string) error
	GetEndpointByID(ctx context.Context, userID, id string) (*store.Endpoint, error)
	CreateTestDelivery(ctx context.Context, userID, endpointID, eventType string, payload []byte) (string, error)
}

// WebhookHandler serves /webhooks routes. Requires RequireJWT upstream.
type WebhookHandler struct {
	Store EndpointStore
}

func (h *WebhookHandler) Create(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	// Read plan from X-User-Plan header, default to "free" if absent/invalid
	planHeader := r.Header.Get("X-User-Plan")
	plan := domain.ParsePlanOrDefault(planHeader)

	// Count current endpoints for this user
	count, err := h.Store.CountEndpointsByUser(r.Context(), userID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Check if user can create another webhook under their plan's quota
	if !domain.CanCreateWebhook(domain.QuotasFor(plan), count) {
		writeError(w, http.StatusForbidden, "webhook limit reached for plan")
		return
	}

	var req struct {
		URL           string   `json:"url"`
		Subscriptions []string `json:"subscriptions"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if err := validateWebhookURL(req.URL); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Subscriptions) == 0 {
		writeError(w, http.StatusBadRequest, "subscriptions must not be empty")
		return
	}

	id, err := idgen.UUIDv7()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	secret, err := newSecret()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	ep := &store.Endpoint{
		ID:            id,
		UserID:        userID,
		URL:           req.URL,
		Secret:        secret,
		Active:        true,
		Subscriptions: req.Subscriptions,
		CreatedAt:     time.Now().UTC(),
	}
	if err := h.Store.CreateEndpoint(r.Context(), ep); err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Secret is returned only here, never on GET.
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":            ep.ID,
		"url":           ep.URL,
		"subscriptions": ep.Subscriptions,
		"secret":        ep.Secret,
		"created_at":    ep.CreatedAt,
	})
}

func (h *WebhookHandler) List(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	eps, err := h.Store.ListEndpointsByUser(r.Context(), userID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	out := make([]map[string]any, 0, len(eps))
	for _, e := range eps {
		var lastDeliveryStatus any = nil
		if e.LastDeliveryStatus.Valid {
			lastDeliveryStatus = e.LastDeliveryStatus.String
		}
		out = append(out, map[string]any{
			"id":                    e.ID,
			"url":                   e.URL,
			"subscriptions":         e.Subscriptions,
			"active":                e.Active,
			"created_at":            e.CreatedAt,
			"last_delivery_status":  lastDeliveryStatus,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *WebhookHandler) Delete(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id := r.PathValue("id")

	err := h.Store.DeleteEndpoint(r.Context(), userID, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal error")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *WebhookHandler) Test(w http.ResponseWriter, r *http.Request) {
	userID, ok := UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id := r.PathValue("id")

	// Verify the endpoint exists and belongs to the user
	_, err := h.Store.GetEndpointByID(r.Context(), userID, id)
	if err != nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	// Create test event payload
	testPayload := map[string]any{
		"message":   "This is a test event from webhook-dispatcher",
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	}
	payloadBytes, err := json.Marshal(testPayload)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Create test delivery directly for this endpoint (bypassing subscriptions)
	deliveryID, err := h.Store.CreateTestDelivery(r.Context(), userID, id, "webhook.test", payloadBytes)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":       "queued",
		"message":      "Test event sent",
		"delivery_id":  deliveryID,
	})
}

func validateWebhookURL(raw string) error {
	cfg := ssrf.ConfigFromEnv()
	return ssrf.ValidateURL(raw, cfg)
}

func newSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("read random: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
