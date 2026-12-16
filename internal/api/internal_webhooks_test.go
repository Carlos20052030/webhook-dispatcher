package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Carlos20052030/webhook-dispatcher/internal/store"
)

// withUser is already defined in webhooks_test.go; skip redeclaration.

func TestInternalWebhookCount_Valid(t *testing.T) {
	fake := &FakeEndpointStore{}
	h := &InternalWebhookHandler{EndpointCounter: fake}

	req := httptest.NewRequest("GET", "/internal/users/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa/webhooks/count", nil)
	req.SetPathValue("userID", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	rr := httptest.NewRecorder()

	h.Count(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200", rr.Code)
	}
	var resp map[string]int
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["count"] != 0 {
		t.Errorf("got count %d, want 0 (no endpoints)", resp["count"])
	}
}

func TestInternalWebhookCount_OnlyOwnUser(t *testing.T) {
	fake := &FakeEndpointStore{
		endpoints: []store.Endpoint{
			{ID: "11111111-1111-1111-1111-111111111111", UserID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", URL: "https://a"},
			{ID: "22222222-2222-2222-2222-222222222222", UserID: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", URL: "https://b"},
		},
	}
	h := &InternalWebhookHandler{EndpointCounter: fake}

	// User aaaa only sees their own count
	req := httptest.NewRequest("GET", "/internal/users/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa/webhooks/count", nil)
	req.SetPathValue("userID", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	rr := httptest.NewRecorder()

	h.Count(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200", rr.Code)
	}
	var resp map[string]int
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["count"] != 1 {
		t.Errorf("user aaaa: got count %d, want 1", resp["count"])
	}

	// User bbbb sees their own count
	req2 := httptest.NewRequest("GET", "/internal/users/bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb/webhooks/count", nil)
	req2.SetPathValue("userID", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
	rr2 := httptest.NewRecorder()

	h.Count(rr2, req2)

	if rr2.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200", rr2.Code)
	}
	var resp2 map[string]int
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp2["count"] != 1 {
		t.Errorf("user bbbb: got count %d, want 1", resp2["count"])
	}
}

func TestInternalWebhookCount_MissingToken(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not run")
	})
	h := RequireIngestToken([]byte("static-ingest-token"))(next)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/internal/users/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa/webhooks/count", nil)
	// No X-Ingest-Token header
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status: got %d, want 401", rr.Code)
	}
}

func TestInternalWebhookCount_InvalidToken(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not run")
	})
	h := RequireIngestToken([]byte("static-ingest-token"))(next)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/internal/users/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa/webhooks/count", nil)
	req.Header.Set("X-Ingest-Token", "wrong-token")
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status: got %d, want 401", rr.Code)
	}
}

func TestInternalWebhookCount_HandlerUsesStore(t *testing.T) {
	// Test with a real store (using a test database if available, or just verify
	// the interface is satisfied). We'll use the fake store's ForceErr path.
	fake := &FakeEndpointStore{}
	// Force an error to test the error path
	fake.ForceErr = sql.ErrNoRows

	h := &InternalWebhookHandler{EndpointCounter: fake}

	req := httptest.NewRequest("GET", "/internal/users/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa/webhooks/count", nil)
	req.SetPathValue("userID", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	rr := httptest.NewRecorder()

	h.Count(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Errorf("status: got %d, want 500", rr.Code)
	}
	var resp map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["error"] != "internal error" {
		t.Errorf("error: got %v, want 'internal error'", resp["error"])
	}
}