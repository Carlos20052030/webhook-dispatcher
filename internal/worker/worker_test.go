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

// fakeStore records calls and returns canned responses.
type fakeStore struct {
	job          *store.DeliveryJob
	attempts     []store.Attempt
	inFlight     int
	succeeded    int
	pendingRetry int
	dead         int

	markInFlightOK bool
	markInFlightN  int
	getErr         error
}

func (f *fakeStore) GetDeliveryForWork(_ context.Context, _ string) (*store.DeliveryJob, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.job, nil
}

func (f *fakeStore) MarkInFlight(_ context.Context, _ string) (int, bool, error) {
	if !f.markInFlightOK {
		return 0, false, nil
	}
	f.inFlight++
	return f.markInFlightN, true, nil
}

func (f *fakeStore) RecordAttempt(_ context.Context, a store.Attempt) error {
	f.attempts = append(f.attempts, a)
	return nil
}

func (f *fakeStore) MarkSucceeded(_ context.Context, _ string) error {
	f.succeeded++
	return nil
}

func (f *fakeStore) MarkPendingRetry(_ context.Context, _ string, _ time.Time) error {
	f.pendingRetry++
	return nil
}

func (f *fakeStore) MarkDead(_ context.Context, _ string) error {
	f.dead++
	return nil
}

func (f *fakeStore) UpdateEndpointLastDeliveryStatus(_ context.Context, _, _ string) error {
	return nil
}

// fakeQueue is only used indirectly; the real queue.Client is required
// because the worker calls EnsureGroup/Consume/Ack. For unit tests we
// only exercise handle() directly, so we can pass nil and stub out
// nothing — handle() calls Queue.Ack, which we must satisfy.
//
// To keep the test small we implement a minimal queue shim by using
// the real Client against a real Redis in the integration test and
// skip the queue for unit tests. Simplest: test handle() via a fake
// Store and a mock HTTP target, and skip the Ack assertion by using
// nil Redis client — but Queue.Ack would panic. Instead we test the
// state-machine logic through helper functions below, not through
// handle().

func TestMaxAttemptsEdge(t *testing.T) {
	// Sanity check for the "attempt >= MaxAttempts" boundary.
	const max = 10
	cases := []struct {
		attempt int
		want    bool
	}{
		{9, false},
		{10, true},
		{11, true},
	}
	for _, tc := range cases {
		got := tc.attempt >= max
		if got != tc.want {
			t.Errorf("attempt %d: got %v, want %v", tc.attempt, got, tc.want)
		}
	}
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
	newTestWorker := func(t *testing.T, fs *fakeStore, allowPrivate bool) *Worker {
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
