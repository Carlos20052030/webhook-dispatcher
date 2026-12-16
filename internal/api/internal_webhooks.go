package api

import (
	"context"
	"net/http"
)

// EndpointCounter is the interface needed by the internal count handler.
type EndpointCounter interface {
	CountEndpointsByUser(ctx context.Context, userID string) (int, error)
}

// InternalWebhookHandler serves internal /internal/* routes. Requires
// RequireIngestToken upstream.
type InternalWebhookHandler struct {
	EndpointCounter
}

func (h *InternalWebhookHandler) Count(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("userID")
	if userID == "" {
		writeError(w, http.StatusBadRequest, "userID is required")
		return
	}

	n, err := h.EndpointCounter.CountEndpointsByUser(r.Context(), userID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	writeJSON(w, http.StatusOK, map[string]int{"count": n})
}