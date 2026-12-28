package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func seedDelivery(t *testing.T, s *Store, user, eventID, deliveryID string) {
	t.Helper()
	ctx := context.Background()

	ep := sampleEndpoint("11111111-1111-1111-1111-111111111111", user)
	if err := s.CreateEndpoint(ctx, ep); err != nil {
		t.Fatalf("create endpoint: %v", err)
	}
	if _, err := s.IngestEvent(ctx, EventToIngest{
		ID: eventID, Type: "bookmark.created", UserID: user,
		OccurredAt: time.Now().UTC(),
		Payload:    []byte(`{}`),
	}); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	// Ingest creates the delivery with its own id. Overwrite to control.
	if _, err := s.pool.Exec(ctx,
		`UPDATE deliveries SET id = $1 WHERE event_id = $2`, deliveryID, eventID,
	); err != nil {
		t.Fatalf("rewrite delivery id: %v", err)
	}
}

func TestGetDeliveryForWork_NotFound(t *testing.T) {
	s := newTestStore(t)
	_, err := s.GetDeliveryForWork(context.Background(),
		"99999999-9999-9999-9999-999999999999")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestMarkInFlight_OnlyFromPendingOrQueued(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	user := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

	seedDelivery(t, s, user,
		"aaaaaaaa-0000-0000-0000-000000000010",
		"cccccccc-1111-1111-1111-111111111111")

	n, cycle, ok, err := s.MarkInFlight(ctx, "cccccccc-1111-1111-1111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || n != 1 || cycle != 1 {
		t.Fatalf("first claim: ok=%v attempts=%d cycle=%d", ok, n, cycle)
	}

	// Second call must not claim it again.
	_, _, ok, err = s.MarkInFlight(ctx, "cccccccc-1111-1111-1111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatalf("second claim should fail: already in_flight")
	}
}

func TestResetForResend_PreservesAttemptsAndResetsCycleAttempts(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	user := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	other := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const deliveryID = "cccccccc-6666-6666-6666-666666666666"

	seedDelivery(t, s, user, "aaaaaaaa-0000-0000-0000-000000000066", deliveryID)

	// Simulate an exhausted dead delivery (10 cumulative attempts, 10 in cycle).
	if _, err := s.pool.Exec(ctx,
		`UPDATE deliveries SET status = 'dead', attempts = 10, cycle_attempts = 10, next_attempt_at = NULL WHERE id = $1`,
		deliveryID,
	); err != nil {
		t.Fatal(err)
	}

	// Isolation: other user must receive ErrNotFound.
	if _, err := s.ResetForResend(ctx, other, deliveryID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user resend: got %v, want ErrNotFound", err)
	}

	// Owner resend resets status and cycle_attempts while preserving cumulative attempts.
	d, err := s.ResetForResend(ctx, user, deliveryID)
	if err != nil {
		t.Fatalf("ResetForResend: %v", err)
	}
	if d.Status != "pending" {
		t.Errorf("status: got %q, want %q", d.Status, "pending")
	}
	if d.Attempts != 10 {
		t.Errorf("attempts: got %d, want 10", d.Attempts)
	}
	if d.NextAttemptAt == nil {
		t.Errorf("next_attempt_at: expected non-nil after reset")
	}

	var attempts, cycleAttempts int
	if err := s.pool.QueryRow(ctx,
		`SELECT attempts, cycle_attempts FROM deliveries WHERE id = $1`,
		deliveryID,
	).Scan(&attempts, &cycleAttempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 10 || cycleAttempts != 0 {
		t.Fatalf("after reset: attempts=%d cycle_attempts=%d, want 10 and 0", attempts, cycleAttempts)
	}

	// Resending while pending must return ErrConflict.
	if _, err := s.ResetForResend(ctx, user, deliveryID); !errors.Is(err, ErrConflict) {
		t.Fatalf("resend pending: got %v, want ErrConflict", err)
	}

	// Next MarkInFlight increments cumulative attempts to 11 and cycle_attempts to 1.
	n, cycle, ok, err := s.MarkInFlight(ctx, deliveryID)
	if err != nil {
		t.Fatalf("MarkInFlight after resend: %v", err)
	}
	if !ok || n != 11 || cycle != 1 {
		t.Fatalf("MarkInFlight after resend: ok=%v attempts=%d cycle=%d, want true, 11, 1", ok, n, cycle)
	}

	// Second attempt in the same resend cycle increments both to 12 and 2.
	if err := s.MarkPendingRetry(ctx, deliveryID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	n, cycle, ok, err = s.MarkInFlight(ctx, deliveryID)
	if err != nil {
		t.Fatalf("second MarkInFlight after resend: %v", err)
	}
	if !ok || n != 12 || cycle != 2 {
		t.Fatalf("second MarkInFlight after resend: ok=%v attempts=%d cycle=%d, want true, 12, 2", ok, n, cycle)
	}
}

func TestMarkSucceeded(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	user := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const deliveryID = "cccccccc-2222-2222-2222-222222222222"
	seedDelivery(t, s, user,
		"aaaaaaaa-0000-0000-0000-000000000011",
		deliveryID)

	if err := s.MarkPendingRetry(ctx, deliveryID, time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.MarkInFlight(ctx, deliveryID); err != nil {
		t.Fatal(err)
	}

	var beforeNext *time.Time
	if err := s.pool.QueryRow(ctx,
		`SELECT next_attempt_at FROM deliveries WHERE id = $1`,
		deliveryID).Scan(&beforeNext); err != nil {
		t.Fatal(err)
	}
	if beforeNext == nil {
		t.Fatal("expected next_attempt_at to be populated before MarkSucceeded")
	}

	if err := s.MarkSucceeded(ctx, deliveryID); err != nil {
		t.Fatal(err)
	}

	var (
		status        string
		nextAttemptAt *time.Time
	)
	if err := s.pool.QueryRow(ctx,
		`SELECT status, next_attempt_at FROM deliveries WHERE id = $1`,
		deliveryID).Scan(&status, &nextAttemptAt); err != nil {
		t.Fatal(err)
	}
	if status != "succeeded" {
		t.Errorf("status: got %q, want %q", status, "succeeded")
	}
	if nextAttemptAt != nil {
		t.Errorf("next_attempt_at: got %v, want nil", *nextAttemptAt)
	}
}

func TestMarkDead(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	user := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const deliveryID = "cccccccc-5555-5555-5555-555555555555"
	seedDelivery(t, s, user,
		"aaaaaaaa-0000-0000-0000-000000000013",
		deliveryID)

	if err := s.MarkPendingRetry(ctx, deliveryID, time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.MarkInFlight(ctx, deliveryID); err != nil {
		t.Fatal(err)
	}

	var beforeNext *time.Time
	if err := s.pool.QueryRow(ctx,
		`SELECT next_attempt_at FROM deliveries WHERE id = $1`,
		deliveryID).Scan(&beforeNext); err != nil {
		t.Fatal(err)
	}
	if beforeNext == nil {
		t.Fatal("expected next_attempt_at to be populated before MarkDead")
	}

	if err := s.MarkDead(ctx, deliveryID); err != nil {
		t.Fatal(err)
	}

	var (
		status        string
		nextAttemptAt *time.Time
	)
	if err := s.pool.QueryRow(ctx,
		`SELECT status, next_attempt_at FROM deliveries WHERE id = $1`,
		deliveryID).Scan(&status, &nextAttemptAt); err != nil {
		t.Fatal(err)
	}
	if status != "dead" {
		t.Errorf("status: got %q, want %q", status, "dead")
	}
	if nextAttemptAt != nil {
		t.Errorf("next_attempt_at: got %v, want nil", *nextAttemptAt)
	}
}

func TestRecordAttempt(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	user := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	seedDelivery(t, s, user,
		"aaaaaaaa-0000-0000-0000-000000000012",
		"cccccccc-3333-3333-3333-333333333333")

	now := time.Now().UTC()
	err := s.RecordAttempt(ctx, Attempt{
		DeliveryID:    "cccccccc-3333-3333-3333-333333333333",
		AttemptNumber: 1,
		StartedAt:     now.Add(-100 * time.Millisecond),
		FinishedAt:    now,
		StatusCode:    200,
		DurationMs:    100,
	})
	if err != nil {
		t.Fatal(err)
	}

	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM delivery_attempts WHERE delivery_id = $1`,
		"cccccccc-3333-3333-3333-333333333333").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("attempts: got %d, want 1", n)
	}
}

func TestListDeliveries_FiltersAndCursor(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	user := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	other := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"

	// Create one endpoint per user (once).
	if err := s.CreateEndpoint(ctx,
		sampleEndpoint("11111111-1111-1111-1111-111111111111", user)); err != nil {
		t.Fatalf("create user endpoint: %v", err)
	}
	if err := s.CreateEndpoint(ctx,
		sampleEndpoint("22222222-2222-2222-2222-222222222222", other)); err != nil {
		t.Fatalf("create other endpoint: %v", err)
	}

	// Ingest 5 events for user, 1 for other. Each creates one delivery.
	for i := 0; i < 5; i++ {
		if _, err := s.IngestEvent(ctx, EventToIngest{
			ID:         fmt.Sprintf("aaaaaaaa-0000-0000-0000-%012d", i),
			Type:       "bookmark.created",
			UserID:     user,
			OccurredAt: time.Now().UTC(),
			Payload:    []byte(`{}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.IngestEvent(ctx, EventToIngest{
		ID:         "bbbbbbbb-0000-0000-0000-000000000001",
		Type:       "bookmark.created",
		UserID:     other,
		OccurredAt: time.Now().UTC(),
		Payload:    []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}

	// Page 1: limit 2.
	page1, err := s.ListDeliveries(ctx, user, DeliveryFilter{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 2 {
		t.Fatalf("page1: got %d, want 2", len(page1))
	}

	// Page 2: cursor from page 1.
	page2, err := s.ListDeliveries(ctx, user, DeliveryFilter{
		Limit:  2,
		Cursor: page1[len(page1)-1].ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 2 {
		t.Fatalf("page2: got %d, want 2", len(page2))
	}
	if page2[0].ID >= page1[len(page1)-1].ID {
		t.Errorf("cursor not applied: %s >= %s", page2[0].ID, page1[len(page1)-1].ID)
	}

	// Page 3: only 1 left.
	page3, err := s.ListDeliveries(ctx, user, DeliveryFilter{
		Limit:  2,
		Cursor: page2[len(page2)-1].ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page3) != 1 {
		t.Fatalf("page3: got %d, want 1", len(page3))
	}

	// Other user's delivery must never appear.
	for _, d := range append(append(page1, page2...), page3...) {
		if d.EventID == "bbbbbbbb-0000-0000-0000-000000000001" {
			t.Errorf("other user's delivery leaked")
		}
	}
}

func TestListDeliveries_StatusFilter(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	user := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

	seedDelivery(t, s, user,
		"aaaaaaaa-0000-0000-0000-000000000020",
		"cccccccc-0000-0000-0000-000000000020")

	got, err := s.ListDeliveries(ctx, user, DeliveryFilter{Status: "succeeded"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("succeeded filter should be empty, got %d", len(got))
	}

	got, err = s.ListDeliveries(ctx, user, DeliveryFilter{Status: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Errorf("pending filter: got %d, want 1", len(got))
	}
}

func TestListDeliveries_LimitCapped(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	user := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

	// Limit 1000 must not error; effective limit is 200.
	_, err := s.ListDeliveries(ctx, user, DeliveryFilter{Limit: 1000})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestListDeliveryAttempts_OrderIsolationAndEmpty(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	user := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	other := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const deliveryID = "cccccccc-4444-4444-4444-444444444444"

	seedDelivery(t, s, user, "aaaaaaaa-0000-0000-0000-000000000044", deliveryID)

	got, err := s.ListDeliveryAttempts(ctx, user, deliveryID)
	if err != nil {
		t.Fatalf("empty list: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("empty list: got %#v, want empty non-nil slice", got)
	}

	if _, err := s.ListDeliveryAttempts(ctx, other, deliveryID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user (empty): got %v, want ErrNotFound", err)
	}
	if _, err := s.ListDeliveryAttempts(ctx, user, "99999999-9999-9999-9999-999999999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing delivery: got %v, want ErrNotFound", err)
	}

	now := time.Now().UTC()
	if err := s.RecordAttempt(ctx, Attempt{
		DeliveryID:    deliveryID,
		AttemptNumber: 1,
		StartedAt:     now.Add(-5 * time.Second),
		FinishedAt:    now,
		Err:           "dial timeout",
		DurationMs:    5000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordAttempt(ctx, Attempt{
		DeliveryID:    deliveryID,
		AttemptNumber: 2,
		StartedAt:     now.Add(-120 * time.Millisecond),
		FinishedAt:    now,
		StatusCode:    200,
		DurationMs:    120,
	}); err != nil {
		t.Fatal(err)
	}

	got, err = s.ListDeliveryAttempts(ctx, user, deliveryID)
	if err != nil {
		t.Fatalf("populated list: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len: got %d, want 2", len(got))
	}
	if got[0].AttemptNumber != 2 || got[0].StatusCode == nil || *got[0].StatusCode != 200 || got[0].Error != nil || got[0].DurationMs != 120 {
		t.Errorf("got[0] unexpected: %+v", got[0])
	}
	if got[1].AttemptNumber != 1 || got[1].StatusCode != nil || got[1].Error == nil || *got[1].Error != "dial timeout" || got[1].DurationMs != 5000 {
		t.Errorf("got[1] unexpected: %+v", got[1])
	}

	if _, err := s.ListDeliveryAttempts(ctx, other, deliveryID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user (populated): got %v, want ErrNotFound", err)
	}
}
