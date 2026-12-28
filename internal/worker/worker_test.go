package worker

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"

	"github.com/Carlos20052030/webhook-dispatcher/internal/queue"
	"github.com/Carlos20052030/webhook-dispatcher/internal/store"
)

type retryRecord struct {
	next time.Time
	at   time.Time
}

// fakeStore records calls and returns canned responses.
type fakeStore struct {
	job          *store.DeliveryJob
	attempts     []store.Attempt
	retries      []retryRecord
	inFlight     int
	succeeded    int
	pendingRetry int
	dead         int

	markInFlightOK    bool
	markInFlightN     int
	markInFlightCycle int
	getErr            error
}

func (f *fakeStore) GetDeliveryForWork(_ context.Context, _ string) (*store.DeliveryJob, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.job, nil
}

func (f *fakeStore) MarkInFlight(_ context.Context, _ string) (int, int, bool, error) {
	if !f.markInFlightOK {
		return 0, 0, false, nil
	}
	f.inFlight++
	cycle := f.markInFlightCycle
	if cycle == 0 {
		cycle = f.markInFlightN
	}
	return f.markInFlightN, cycle, true, nil
}

func (f *fakeStore) RecordAttempt(_ context.Context, a store.Attempt) error {
	f.attempts = append(f.attempts, a)
	return nil
}

func (f *fakeStore) MarkSucceeded(_ context.Context, _ string) error {
	f.succeeded++
	return nil
}

func (f *fakeStore) MarkPendingRetry(_ context.Context, _ string, next time.Time) error {
	f.pendingRetry++
	f.retries = append(f.retries, retryRecord{next: next, at: time.Now().UTC()})
	return nil
}

func (f *fakeStore) MarkDead(_ context.Context, _ string) error {
	f.dead++
	return nil
}

func (f *fakeStore) UpdateEndpointLastDeliveryStatus(_ context.Context, _, _ string) error {
	return nil
}

func newTestWorker(t *testing.T, fs *fakeStore, allowPrivate bool) *Worker {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{
		Addr:       "127.0.0.1:0",
		MaxRetries: -1,
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("mock ack disabled")
		},
	})
	t.Cleanup(func() { _ = rdb.Close() })

	c := NewClient()
	c.AllowPrivateIPs = allowPrivate
	return &Worker{
		Store:       fs,
		Queue:       queue.New(rdb),
		Client:      c,
		Stream:      queue.DefaultStream,
		Group:       queue.DefaultGroup,
		ID:          "test-worker",
		MaxAttempts: 3,
		RetryBase:   time.Second,
		RetryCap:    time.Minute,
	}
}

func TestHandle_RetryBudgetAndClassification(t *testing.T) {
	t.Run("transient 500 below MaxAttempts schedules retry with cycle backoff", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		fs := &fakeStore{
			markInFlightOK:    true,
			markInFlightN:     10,
			markInFlightCycle: 2,
			job: &store.DeliveryJob{
				DeliveryID: "d-retry-cycle",
				EndpointID: "ep-1",
				EventType:  "test.event",
				Payload:    []byte(`{}`),
				Secret:     "secret",
				TargetURL:  srv.URL,
			},
		}
		w := newTestWorker(t, fs, true)
		w.MaxAttempts = 3
		w.RetryBase = 50 * time.Millisecond
		w.RetryCap = time.Hour

		// Run multiple iterations so using cumulative attempt (2^9 * 50ms = 25.6s)
		// instead of cycleAttempt (2^1 * 50ms = 100ms) would deterministically fail.
		const runs = 5
		maxCycleBackoff := 2 * w.RetryBase
		for i := 0; i < runs; i++ {
			before := time.Now().UTC()
			w.handle(context.Background(), &queue.Message{StreamID: "1-0", DeliveryID: "d-retry-cycle"})

			if len(fs.retries) != i+1 {
				t.Fatalf("run %d: expected retry to be scheduled, got dead=%d pendingRetry=%d", i, fs.dead, fs.pendingRetry)
			}
			rec := fs.retries[i]
			if rec.next.Before(before) || rec.next.After(rec.at.Add(maxCycleBackoff)) {
				t.Fatalf("run %d: nextAttemptAt=%v outside [%v, %v] (cycleAttempt=2 backoff)",
					i, rec.next, before, rec.at.Add(maxCycleBackoff))
			}
		}

		if fs.pendingRetry != runs {
			t.Errorf("pendingRetry: got %d, want %d", fs.pendingRetry, runs)
		}
		if fs.dead != 0 {
			t.Errorf("dead: got %d, want 0", fs.dead)
		}
		if len(fs.attempts) != runs || fs.attempts[0].AttemptNumber != 10 {
			t.Errorf("attempts recorded: got %+v, want %d rows with AttemptNumber=10", fs.attempts, runs)
		}
	})

	t.Run("transient 500 at or above MaxAttempts marks dead", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		for _, tc := range []struct {
			name          string
			attemptNumber int
			cycleAttempt  int
		}{
			{name: "initial cycle exhausted", attemptNumber: 3, cycleAttempt: 3},
			{name: "resend cycle exhausted", attemptNumber: 13, cycleAttempt: 3},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fs := &fakeStore{
					markInFlightOK:    true,
					markInFlightN:     tc.attemptNumber,
					markInFlightCycle: tc.cycleAttempt,
					job: &store.DeliveryJob{
						DeliveryID: "d-dead-max",
						EndpointID: "ep-1",
						EventType:  "test.event",
						Payload:    []byte(`{}`),
						Secret:     "secret",
						TargetURL:  srv.URL,
					},
				}
				w := newTestWorker(t, fs, true)
				w.MaxAttempts = 3
				w.handle(context.Background(), &queue.Message{StreamID: "1-0", DeliveryID: "d-dead-max"})

				if fs.dead != 1 {
					t.Errorf("dead: got %d, want 1", fs.dead)
				}
				if fs.pendingRetry != 0 {
					t.Errorf("pendingRetry: got %d, want 0", fs.pendingRetry)
				}
				if len(fs.attempts) != 1 || fs.attempts[0].AttemptNumber != tc.attemptNumber {
					t.Errorf("attempts recorded: got %+v, want AttemptNumber=%d", fs.attempts, tc.attemptNumber)
				}
			})
		}
	})

	t.Run("resend with high cumulative history retries on 500 with cycle 1 backoff", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		fs := &fakeStore{
			markInFlightOK:    true,
			markInFlightN:     11,
			markInFlightCycle: 1,
			job: &store.DeliveryJob{
				DeliveryID: "d-resend-11",
				EndpointID: "ep-1",
				EventType:  "test.event",
				Payload:    []byte(`{}`),
				Secret:     "secret",
				TargetURL:  srv.URL,
			},
		}
		w := newTestWorker(t, fs, true)
		w.MaxAttempts = 10
		w.RetryBase = 50 * time.Millisecond
		w.RetryCap = time.Hour

		const runs = 5
		for i := 0; i < runs; i++ {
			before := time.Now().UTC()
			w.handle(context.Background(), &queue.Message{StreamID: "1-0", DeliveryID: "d-resend-11"})

			if len(fs.retries) != i+1 {
				t.Fatalf("run %d: expected retry to be scheduled, got dead=%d pendingRetry=%d", i, fs.dead, fs.pendingRetry)
			}
			rec := fs.retries[i]
			if rec.next.Before(before) || rec.next.After(rec.at.Add(w.RetryBase)) {
				t.Fatalf("run %d: nextAttemptAt=%v outside [%v, %v] (cycleAttempt=1 backoff)",
					i, rec.next, before, rec.at.Add(w.RetryBase))
			}
		}

		if fs.dead != 0 {
			t.Errorf("dead: got %d, want 0", fs.dead)
		}
		if fs.pendingRetry != runs {
			t.Errorf("pendingRetry: got %d, want %d", fs.pendingRetry, runs)
		}
		if len(fs.attempts) != runs {
			t.Fatalf("attempts recorded: got %d, want %d", len(fs.attempts), runs)
		}
		for i, a := range fs.attempts {
			if a.AttemptNumber != 11 {
				t.Errorf("attempt[%d].AttemptNumber: got %d, want 11", i, a.AttemptNumber)
			}
		}
	})

	t.Run("permanent 400 on cycle 1 marks dead immediately", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer srv.Close()

		fs := &fakeStore{
			markInFlightOK:    true,
			markInFlightN:     1,
			markInFlightCycle: 1,
			job: &store.DeliveryJob{
				DeliveryID: "d-perm-400",
				EndpointID: "ep-1",
				EventType:  "test.event",
				Payload:    []byte(`{}`),
				Secret:     "secret",
				TargetURL:  srv.URL,
			},
		}
		w := newTestWorker(t, fs, true)
		w.MaxAttempts = 10
		w.handle(context.Background(), &queue.Message{StreamID: "1-0", DeliveryID: "d-perm-400"})

		if fs.dead != 1 {
			t.Errorf("dead: got %d, want 1", fs.dead)
		}
		if fs.pendingRetry != 0 {
			t.Errorf("pendingRetry: got %d, want 0", fs.pendingRetry)
		}
		if fs.succeeded != 0 {
			t.Errorf("succeeded: got %d, want 0", fs.succeeded)
		}
		if len(fs.attempts) != 1 || fs.attempts[0].AttemptNumber != 1 || fs.attempts[0].StatusCode != 400 {
			t.Errorf("attempts recorded: got %+v, want 1 attempt with number=1 status=400", fs.attempts)
		}
	})
}

func TestAttemptError(t *testing.T) {
	longBody := strings.Repeat("é", 260)
	exactBody := strings.Repeat("a", maxAttemptSnippetRunes)

	cases := []struct {
		name  string
		res   DeliveryResult
		want  string
		check func(t *testing.T, got string)
	}{
		{
			name: "http 200 empty error even with body",
			res:  DeliveryResult{StatusCode: 200, Body: `{"ok":true}`},
			want: "",
		},
		{
			name: "http 500 with body",
			res:  DeliveryResult{StatusCode: 500, Body: "internal server error"},
			want: "HTTP 500: internal server error",
		},
		{
			name: "http 500 without body",
			res:  DeliveryResult{StatusCode: 500, Body: ""},
			want: "HTTP 500",
		},
		{
			name: "http 500 whitespace and control only body",
			res:  DeliveryResult{StatusCode: 500, Body: " \n\r\t\x00\x1b "},
			want: "HTTP 500",
		},
		{
			name: "transport error takes precedence",
			res:  DeliveryResult{StatusCode: 500, Body: "ignored", Err: errors.New("dial tcp timeout")},
			want: "dial tcp timeout",
		},
		{
			name: "body with nul invalid utf8 controls and whitespace",
			res:  DeliveryResult{StatusCode: 502, Body: "bad\x00\xff\xfe\x07\n  gateway\r\t  down\x1b"},
			want: "HTTP 502: bad gateway down",
			check: func(t *testing.T, got string) {
				if !utf8.ValidString(got) {
					t.Errorf("result is not valid UTF-8: %q", got)
				}
				if strings.ContainsRune(got, 0) {
					t.Errorf("result contains NUL byte: %q", got)
				}
			},
		},
		{
			name: "body at exact 240 runes not truncated",
			res:  DeliveryResult{StatusCode: 500, Body: exactBody},
			want: "HTTP 500: " + exactBody,
		},
		{
			name: "body above 240 runes truncated with ellipsis",
			res:  DeliveryResult{StatusCode: 500, Body: longBody},
			check: func(t *testing.T, got string) {
				const prefix = "HTTP 500: "
				if !strings.HasPrefix(got, prefix) {
					t.Fatalf("got %q, want prefix %q", got, prefix)
				}
				snippet := strings.TrimPrefix(got, prefix)
				if !utf8.ValidString(snippet) {
					t.Errorf("snippet is not valid UTF-8")
				}
				if !strings.HasSuffix(snippet, "...") {
					t.Errorf("snippet should end with ellipsis: %q", snippet)
				}
				if n := utf8.RuneCountInString(snippet); n != maxAttemptSnippetRunes {
					t.Errorf("snippet rune count: got %d, want %d", n, maxAttemptSnippetRunes)
				}
				if n := utf8.RuneCountInString(got); n >= 300 {
					t.Errorf("full error should stay below 300 runes: got %d", n)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := attemptError(tc.res)
			if tc.want != "" || tc.check == nil {
				if got != tc.want {
					t.Errorf("got %q, want %q", got, tc.want)
				}
			}
			if tc.check != nil {
				tc.check(t, got)
			}
		})
	}
}

func TestHandle_RecordsAttemptErr(t *testing.T) {
	t.Run("http 200 records empty attempt err", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer srv.Close()

		fs := &fakeStore{
			markInFlightOK: true,
			markInFlightN:  1,
			job: &store.DeliveryJob{
				DeliveryID: "d-200",
				EndpointID: "ep-1",
				EventType:  "test.event",
				Payload:    []byte(`{}`),
				Secret:     "secret",
				TargetURL:  srv.URL,
			},
		}
		w := newTestWorker(t, fs, true)
		w.handle(context.Background(), &queue.Message{StreamID: "1-0", DeliveryID: "d-200"})

		if len(fs.attempts) != 1 {
			t.Fatalf("attempts recorded: got %d, want 1", len(fs.attempts))
		}
		if fs.attempts[0].StatusCode != 200 {
			t.Errorf("status code: got %d, want 200", fs.attempts[0].StatusCode)
		}
		if fs.attempts[0].Err != "" {
			t.Errorf("attempt err: got %q, want empty", fs.attempts[0].Err)
		}
	})

	t.Run("http 500 with body records formatted error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom\x00\xff\nline2"))
		}))
		defer srv.Close()

		fs := &fakeStore{
			markInFlightOK: true,
			markInFlightN:  1,
			job: &store.DeliveryJob{
				DeliveryID: "d-500",
				EndpointID: "ep-1",
				EventType:  "test.event",
				Payload:    []byte(`{}`),
				Secret:     "secret",
				TargetURL:  srv.URL,
			},
		}
		w := newTestWorker(t, fs, true)
		w.handle(context.Background(), &queue.Message{StreamID: "1-0", DeliveryID: "d-500"})

		if len(fs.attempts) != 1 {
			t.Fatalf("attempts recorded: got %d, want 1", len(fs.attempts))
		}
		if fs.attempts[0].StatusCode != 500 {
			t.Errorf("status code: got %d, want 500", fs.attempts[0].StatusCode)
		}
		if got, want := fs.attempts[0].Err, "HTTP 500: boom line2"; got != want {
			t.Errorf("attempt err: got %q, want %q", got, want)
		}
	})

	t.Run("http 500 without body records status only", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		fs := &fakeStore{
			markInFlightOK: true,
			markInFlightN:  1,
			job: &store.DeliveryJob{
				DeliveryID: "d-500-empty",
				EndpointID: "ep-1",
				EventType:  "test.event",
				Payload:    []byte(`{}`),
				Secret:     "secret",
				TargetURL:  srv.URL,
			},
		}
		w := newTestWorker(t, fs, true)
		w.handle(context.Background(), &queue.Message{StreamID: "1-0", DeliveryID: "d-500-empty"})

		if len(fs.attempts) != 1 {
			t.Fatalf("attempts recorded: got %d, want 1", len(fs.attempts))
		}
		if got, want := fs.attempts[0].Err, "HTTP 500"; got != want {
			t.Errorf("attempt err: got %q, want %q", got, want)
		}
	})

	t.Run("transport error records res.Err", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		fs := &fakeStore{
			markInFlightOK: true,
			markInFlightN:  1,
			job: &store.DeliveryJob{
				DeliveryID: "d-net",
				EndpointID: "ep-1",
				EventType:  "test.event",
				Payload:    []byte(`{}`),
				Secret:     "secret",
				TargetURL:  srv.URL,
			},
		}
		// AllowPrivateIPs=false blocks localhost and produces a transport error.
		w := newTestWorker(t, fs, false)
		w.handle(context.Background(), &queue.Message{StreamID: "1-0", DeliveryID: "d-net"})

		if len(fs.attempts) != 1 {
			t.Fatalf("attempts recorded: got %d, want 1", len(fs.attempts))
		}
		if fs.attempts[0].StatusCode != 0 {
			t.Errorf("status code: got %d, want 0", fs.attempts[0].StatusCode)
		}
		if !strings.Contains(fs.attempts[0].Err, "blocked IP") {
			t.Errorf("attempt err: got %q, want blocked IP transport error", fs.attempts[0].Err)
		}
	})
}
