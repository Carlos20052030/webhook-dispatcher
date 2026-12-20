package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Carlos20052030/webhook-dispatcher/internal/store"
)

func deliveryRequest(t *testing.T, rawQuery string) *http.Request {
	t.Helper()
	req := httptest.NewRequest("GET", "/deliveries?"+rawQuery, nil)
	return withUser(req, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
}

func TestListDeliveries_HappyPath(t *testing.T) {
	now := time.Now().UTC()
	fake := &fakeDeliveryStorer{
		rows: []store.Delivery{
			{ID: "c1", EventID: "e1", EndpointID: "ep1", EventType: "bookmark.created",
				Status: "succeeded", Attempts: 1, CreatedAt: now, UpdatedAt: now},
			{ID: "c2", EventID: "e2", EndpointID: "ep1", EventType: "bookmark.created",
				Status: "pending", Attempts: 0, CreatedAt: now, UpdatedAt: now},
		},
	}
	h := &DeliveryHandler{Store: fake}
	rr := httptest.NewRecorder()
	h.List(rr, deliveryRequest(t, ""))

	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, body: %s", rr.Code, rr.Body)
	}
	var body struct {
		Deliveries []map[string]any `json:"deliveries"`
		NextCursor string           `json:"next_cursor"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Deliveries) != 2 {
		t.Errorf("deliveries: got %d", len(body.Deliveries))
	}
	if body.NextCursor != "c2" {
		t.Errorf("next_cursor: got %q, want c2", body.NextCursor)
	}
}

func TestListDeliveries_RejectsBadStatus(t *testing.T) {
	h := &DeliveryHandler{Store: &fakeDeliveryStorer{}}
	rr := httptest.NewRecorder()
	h.List(rr, deliveryRequest(t, "status=exploded"))
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want 400", rr.Code)
	}
}

func TestListDeliveries_RejectsBadLimit(t *testing.T) {
	h := &DeliveryHandler{Store: &fakeDeliveryStorer{}}
	rr := httptest.NewRecorder()
	h.List(rr, deliveryRequest(t, "limit=0"))
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want 400", rr.Code)
	}
}

func TestListDeliveries_RejectsBadFrom(t *testing.T) {
	h := &DeliveryHandler{Store: &fakeDeliveryStorer{}}
	rr := httptest.NewRecorder()
	h.List(rr, deliveryRequest(t, "from=nao-e-data"))
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want 400", rr.Code)
	}
}

func TestListDeliveries_PassesFiltersThrough(t *testing.T) {
	fake := &fakeDeliveryStorer{}
	h := &DeliveryHandler{Store: fake}
	rr := httptest.NewRecorder()
	h.List(rr, deliveryRequest(t,
		"endpoint_id=ep1&status=dead&event_type=bookmark.created&limit=10&cursor=c9"))

	if fake.lastUID != "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Errorf("user id: got %q", fake.lastUID)
	}
	if fake.lastF.EndpointID != "ep1" || fake.lastF.Status != "dead" ||
		fake.lastF.EventType != "bookmark.created" || fake.lastF.Limit != 10 ||
		fake.lastF.Cursor != "c9" {
		t.Errorf("filter not passed: %+v", fake.lastF)
	}
}

func TestListDeliveries_StoreError(t *testing.T) {
	fake := &fakeDeliveryStorer{err: errors.New("boom")}
	h := &DeliveryHandler{Store: fake}
	rr := httptest.NewRecorder()
	h.List(rr, deliveryRequest(t, ""))
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("status: got %d, want 500", rr.Code)
	}
}

func TestListDeliveries_EmptyResult(t *testing.T) {
	fake := &fakeDeliveryStorer{rows: nil}
	h := &DeliveryHandler{Store: fake}
	rr := httptest.NewRecorder()
	h.List(rr, deliveryRequest(t, ""))

	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d", rr.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, has := body["next_cursor"]; has {
		t.Errorf("next_cursor should be absent on empty page")
	}
}

func TestListDeliveries_UnauthorizedWithoutJWT(t *testing.T) {
	fake := &fakeDeliveryStorer{}
	h := &DeliveryHandler{Store: fake}
	rr := httptest.NewRecorder()
	// Request without going through RequireJWT middleware (no UserID in context)
	req := httptest.NewRequest("GET", "/deliveries", nil)
	h.List(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status: got %d, want 401", rr.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["error"] != "unauthorized" {
		t.Errorf("error message: got %q, want 'unauthorized'", body["error"])
	}
}

type fakeDeliveryStorer struct {
	rows      []store.Delivery
	lastF     store.DeliveryFilter
	lastUID   string
	err       error
	deliv     store.Delivery
	ownerUID  string
	resendErr error
}

func (f *fakeDeliveryStorer) ListDeliveries(_ context.Context, userID string, filter store.DeliveryFilter) ([]store.Delivery, error) {
	f.lastF = filter
	f.lastUID = userID
	if f.err != nil {
		return nil, f.err
	}
	return f.rows, nil
}

func (f *fakeDeliveryStorer) ResetForResend(_ context.Context, userID, _ string) (*store.Delivery, error) {
	f.lastUID = userID
	if f.resendErr != nil {
		return nil, f.resendErr
	}
	if f.ownerUID != "" && userID != f.ownerUID {
		return nil, store.ErrNotFound
	}
	d := f.deliv
	d.Status = "pending"
	return &d, nil
}

func deliveryResendRequest(t *testing.T, deliveryID string) *http.Request {
	t.Helper()
	req := httptest.NewRequest("POST", "/deliveries/"+deliveryID+"/resend", nil)
	req.SetPathValue("id", deliveryID)
	return withUser(req, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
}

func TestResend_DeadDelivery(t *testing.T) {
	now := time.Now().UTC()
	deadDel := store.Delivery{
		ID:         "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		EventID:    "e1",
		EndpointID: "ep1",
		EventType:  "bookmark.created",
		Status:     "dead",
		Attempts:   3,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	fake := &fakeDeliveryStorer{
		rows:      []store.Delivery{deadDel},
		deliv:     deadDel,
		resendErr: nil,
	}
	h := &DeliveryHandler{Store: fake, Publisher: &fakePublisher{}}
	rr := httptest.NewRecorder()
	h.Resend(rr, deliveryResendRequest(t, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"))

	if rr.Code != http.StatusAccepted {
		t.Fatalf("status: got %d, body: %s", rr.Code, rr.Body)
	}
	var body struct {
		ID       string `json:"id"`
		Status   string `json:"status"`
		Attempts int    `json:"attempts"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.ID != "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Errorf("id: got %q, want aaaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", body.ID)
	}
	if body.Status != "pending" {
		t.Errorf("status: got %q, want pending", body.Status)
	}
	if body.Attempts != 3 {
		t.Errorf("attempts: got %d, want 3", body.Attempts)
	}
}

func TestResend_SucceededDelivery(t *testing.T) {
	now := time.Now().UTC()
	sucDel := store.Delivery{
		ID:         "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
		EventID:    "e2",
		EndpointID: "ep1",
		EventType:  "bookmark.created",
		Status:     "succeeded",
		Attempts:   5,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	fake := &fakeDeliveryStorer{
		rows:      []store.Delivery{sucDel},
		deliv:     sucDel,
		resendErr: nil,
	}
	h := &DeliveryHandler{Store: fake, Publisher: &fakePublisher{}}
	rr := httptest.NewRecorder()
	h.Resend(rr, deliveryResendRequest(t, "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"))

	if rr.Code != http.StatusAccepted {
		t.Fatalf("status: got %d, body: %s", rr.Code, rr.Body)
	}
	var body struct {
		ID       string `json:"id"`
		Status   string `json:"status"`
		Attempts int    `json:"attempts"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.ID != "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb" {
		t.Errorf("id: got %q, want bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", body.ID)
	}
	if body.Status != "pending" {
		t.Errorf("status: got %q, want pending", body.Status)
	}
	if body.Attempts != 5 {
		t.Errorf("attempts: got %d, want 5", body.Attempts)
	}
}

func TestResend_InProgressDelivery_409(t *testing.T) {
	now := time.Now().UTC()
	pendingDel := store.Delivery{
		ID:         "cccccccc-cccc-cccc-cccc-cccccccccccc",
		EventID:    "e3",
		EndpointID: "ep1",
		EventType:  "bookmark.created",
		Status:     "pending",
		Attempts:   1,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	fake := &fakeDeliveryStorer{
		rows:      []store.Delivery{pendingDel},
		deliv:     pendingDel,
		resendErr: store.ErrConflict,
	}
	h := &DeliveryHandler{Store: fake, Publisher: &fakePublisher{}}
	rr := httptest.NewRecorder()
	h.Resend(rr, deliveryResendRequest(t, "cccccccc-cccc-cccc-cccc-cccccccccccc"))

	if rr.Code != http.StatusConflict {
		t.Fatalf("status: got %d, want 409", rr.Code)
	}
}

func TestResend_QueuedDelivery_409(t *testing.T) {
	now := time.Now().UTC()
	queuedDel := store.Delivery{
		ID:         "dddddddd-dddd-dddd-dddd-dddddddddddd",
		EventID:    "e4",
		EndpointID: "ep1",
		EventType:  "bookmark.created",
		Status:     "queued",
		Attempts:   0,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	fake := &fakeDeliveryStorer{
		rows:      []store.Delivery{queuedDel},
		deliv:     queuedDel,
		resendErr: store.ErrConflict,
	}
	h := &DeliveryHandler{Store: fake, Publisher: &fakePublisher{}}
	rr := httptest.NewRecorder()
	h.Resend(rr, deliveryResendRequest(t, "dddddddd-dddd-dddd-dddd-dddddddddddd"))

	if rr.Code != http.StatusConflict {
		t.Fatalf("status: got %d, want 409", rr.Code)
	}
}

func TestResend_InFlightDelivery_409(t *testing.T) {
	now := time.Now().UTC()
	inFlightDel := store.Delivery{
		ID:         "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee",
		EventID:    "e5",
		EndpointID: "ep1",
		EventType:  "bookmark.created",
		Status:     "in_flight",
		Attempts:   2,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	fake := &fakeDeliveryStorer{
		rows:      []store.Delivery{inFlightDel},
		deliv:     inFlightDel,
		resendErr: store.ErrConflict,
	}
	h := &DeliveryHandler{Store: fake, Publisher: &fakePublisher{}}
	rr := httptest.NewRecorder()
	h.Resend(rr, deliveryResendRequest(t, "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"))

	if rr.Code != http.StatusConflict {
		t.Fatalf("status: got %d, want 409", rr.Code)
	}
}

func TestResend_NotFound_404(t *testing.T) {
	fake := &fakeDeliveryStorer{
		rows:      nil,
		resendErr: store.ErrNotFound,
	}
	h := &DeliveryHandler{Store: fake, Publisher: &fakePublisher{}}
	rr := httptest.NewRecorder()
	h.Resend(rr, deliveryResendRequest(t, "11111111-1111-1111-1111-111111111111"))

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status: got %d, want 404", rr.Code)
	}
}

func TestResend_DifferentUser_404(t *testing.T) {
	now := time.Now().UTC()
	ownDel := store.Delivery{
		ID:         "ffffffff-ffff-ffff-ffff-ffffffffffff",
		EventID:    "e6",
		EndpointID: "ep1",
		EventType:  "bookmark.created",
		Status:     "dead",
		Attempts:   1,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	publisher := &fakePublisherWithPublish{}
	fake := &fakeDeliveryStorer{
		rows:     []store.Delivery{ownDel},
		deliv:    ownDel,
		ownerUID: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
	}
	h := &DeliveryHandler{Store: fake, Publisher: publisher}
	rr := httptest.NewRecorder()
	h.Resend(rr, deliveryResendRequest(t, "ffffffff-ffff-ffff-ffff-ffffffffffff"))

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status: got %d, want 404", rr.Code)
	}
	if publisher.published {
		t.Error("expected Publish NOT to be called for another user's delivery")
	}
}

type fakePublisher struct{}

func (f *fakePublisher) Publish(ctx context.Context, stream, deliveryID string) error {
	return nil
}

type fakePublisherWithPublish struct {
	published bool
}

func (f *fakePublisherWithPublish) Publish(ctx context.Context, stream, deliveryID string) error {
	f.published = true
	return nil
}

func TestResend_DeadDelivery_PublishCalled(t *testing.T) {
	now := time.Now().UTC()
	deadDel := store.Delivery{
		ID:         "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		EventID:    "e1",
		EndpointID: "ep1",
		EventType:  "bookmark.created",
		Status:     "dead",
		Attempts:   3,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	fakePublisher := &fakePublisherWithPublish{}

	fake := &fakeDeliveryStorer{
		rows:      []store.Delivery{deadDel},
		deliv:     deadDel,
		resendErr: nil,
	}
	h := &DeliveryHandler{Store: fake, Publisher: fakePublisher}
	rr := httptest.NewRecorder()
	h.Resend(rr, deliveryResendRequest(t, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"))

	if rr.Code != http.StatusAccepted {
		t.Fatalf("status: got %d, body: %s", rr.Code, rr.Body)
	}
	if !fakePublisher.published {
		t.Fatal("expected Publish to be called, but it was not")
	}
}

func TestResend_InProgress_DoNotPublish(t *testing.T) {
	now := time.Now().UTC()
	pendingDel := store.Delivery{
		ID:         "d3",
		EventID:    "e3",
		EndpointID: "ep1",
		EventType:  "bookmark.created",
		Status:     "pending",
		Attempts:   1,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	publisher := &fakePublisherWithPublish{}
	fake := &fakeDeliveryStorer{
		rows:      []store.Delivery{pendingDel},
		deliv:     pendingDel,
		resendErr: store.ErrConflict,
	}
	h := &DeliveryHandler{Store: fake, Publisher: publisher}
	rr := httptest.NewRecorder()
	h.Resend(rr, deliveryResendRequest(t, "cccccccc-cccc-cccc-cccc-cccccccccccc"))

	if rr.Code != http.StatusConflict {
		t.Fatalf("status: got %d, want 409 (body: %s)", rr.Code, rr.Body)
	}
	if publisher.published {
		t.Error("expected Publish NOT to be called for in-progress delivery")
	}
}

func TestResend_Unauthorized_401(t *testing.T) {
	publisher := &fakePublisherWithPublish{}
	fake := &fakeDeliveryStorer{}
	h := &DeliveryHandler{Store: fake, Publisher: publisher}

	req := httptest.NewRequest("POST", "/deliveries/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa/resend", nil)
	req.SetPathValue("id", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	rr := httptest.NewRecorder()
	h.Resend(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status: got %d, want 401", rr.Code)
	}
	if publisher.published {
		t.Error("expected Publish NOT to be called for unauthorized request")
	}
}

func TestResend_InvalidUUID_400(t *testing.T) {
	publisher := &fakePublisherWithPublish{}
	fake := &fakeDeliveryStorer{}
	h := &DeliveryHandler{Store: fake, Publisher: publisher}

	rr := httptest.NewRecorder()
	h.Resend(rr, deliveryResendRequest(t, "invalid-uuid"))

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status: got %d, want 400", rr.Code)
	}
	if fake.lastUID != "" {
		t.Errorf("expected lastUID to be empty, got %q", fake.lastUID)
	}
	if publisher.published {
		t.Error("expected Publish NOT to be called for invalid UUID")
	}
}
