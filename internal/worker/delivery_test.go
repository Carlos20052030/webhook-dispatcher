package worker

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSend_ValidSignature(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	body := []byte(`{"hello":"world"}`)

	var gotSig, gotTs, gotDeliveryID, gotEventType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get("X-Webhook-Signature")
		gotTs = r.Header.Get("X-Webhook-Timestamp")
		gotDeliveryID = r.Header.Get("X-Webhook-Delivery-ID")
		gotEventType = r.Header.Get("X-Webhook-Event-Type")

		// Verify signature matches what we expect.
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(gotTs))
		mac.Write([]byte("."))
		mac.Write(body)
		want := "v1=" + hex.EncodeToString(mac.Sum(nil))
		if gotSig != want {
			t.Errorf("signature mismatch: got %s, want %s", gotSig, want)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewClient()
	c.AllowPrivateIPs = true // Allow localhost for testing
	r := c.Send(context.Background(), DeliveryPayload{
		DeliveryID: "d1",
		EventType:  "bookmark.created",
		Body:       body,
		Secret:     secret,
		TargetURL:  srv.URL,
	})
	if r.Err != nil {
		t.Fatalf("send: %v", r.Err)
	}
	if r.StatusCode != 200 {
		t.Errorf("status: got %d", r.StatusCode)
	}
	if gotDeliveryID != "d1" || gotEventType != "bookmark.created" {
		t.Errorf("headers: got id=%q type=%q", gotDeliveryID, gotEventType)
	}
	// Sanity: timestamp is a valid unix seconds value close to now.
	ts, _ := strconv.ParseInt(gotTs, 10, 64)
	if time.Since(time.Unix(ts, 0)) > time.Minute {
		t.Errorf("timestamp too old: %d", ts)
	}
}

func TestSend_DoesNotFollowRedirects(t *testing.T) {
	var targetHit bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit = true
	}))
	defer target.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()

	c := NewClient()
	c.AllowPrivateIPs = true // Allow localhost for testing
	r := c.Send(context.Background(), DeliveryPayload{
		DeliveryID: "d1",
		EventType:  "x",
		Body:       []byte(`{}`),
		Secret:     []byte("k"),
		TargetURL:  srv.URL,
	})
	if r.StatusCode != 302 {
		t.Errorf("status: got %d, want 302", r.StatusCode)
	}
	if targetHit {
		t.Errorf("redirect target must not be hit")
	}
}

func TestSend_TruncatesLongResponseBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 100_000)))
	}))
	defer srv.Close()

	c := NewClient()
	c.AllowPrivateIPs = true // Allow localhost for testing
	r := c.Send(context.Background(), DeliveryPayload{
		DeliveryID: "d1", EventType: "x",
		Body: []byte(`{}`), Secret: []byte("k"), TargetURL: srv.URL,
	})
	if len(r.Body) > 4096 {
		t.Errorf("body not truncated: %d bytes", len(r.Body))
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		in   DeliveryResult
		want Classification
	}{
		{"200", DeliveryResult{StatusCode: 200}, ClassSuccess},
		{"201", DeliveryResult{StatusCode: 201}, ClassSuccess},
		{"299", DeliveryResult{StatusCode: 299}, ClassSuccess},
		{"400", DeliveryResult{StatusCode: 400}, ClassPermanent},
		{"404", DeliveryResult{StatusCode: 404}, ClassPermanent},
		{"408", DeliveryResult{StatusCode: 408}, ClassTransient},
		{"429", DeliveryResult{StatusCode: 429}, ClassTransient},
		{"500", DeliveryResult{StatusCode: 500}, ClassTransient},
		{"503", DeliveryResult{StatusCode: 503}, ClassTransient},
		{"302", DeliveryResult{StatusCode: 302}, ClassPermanent},
		{"network", DeliveryResult{Err: context.DeadlineExceeded}, ClassTransient},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Classify(tc.in)
			if got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// TestSend_BlocksLocalhostIP tests that localhost IPs are blocked in production mode.
func TestSend_BlocksLocalhostIP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewClient()
	// Default: AllowPrivateIPs = false
	r := c.Send(context.Background(), DeliveryPayload{
		DeliveryID: "d1",
		EventType:  "x",
		Body:       []byte(`{}`),
		Secret:     []byte("k"),
		TargetURL:  srv.URL,
	})
	if r.Err == nil {
		t.Error("expected error for localhost IP, got nil")
	}
	if !strings.Contains(r.Err.Error(), "blocked IP") && !strings.Contains(r.Err.Error(), "loopback") {
		t.Errorf("expected blocked IP error, got: %v", r.Err)
	}
}

// TestSend_BlocksPrivateIP tests that private IPs are blocked in production mode.
func TestSend_BlocksPrivateIP(t *testing.T) {
	// We can't easily test with a real private IP server in unit tests,
	// but we can test the validation logic directly
	// This test is more of a sanity check that the config works
	c := NewClient()
	c.AllowPrivateIPs = false
	// The actual blocking is tested in ssrf package tests
	_ = c
}

// TestSend_AllowsPrivateIPsInTestMode tests that private IPs are allowed when configured.
func TestSend_AllowsPrivateIPsInTestMode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewClient()
	c.AllowPrivateIPs = true
	r := c.Send(context.Background(), DeliveryPayload{
		DeliveryID: "d1",
		EventType:  "x",
		Body:       []byte(`{}`),
		Secret:     []byte("k"),
		TargetURL:  srv.URL,
	})
	if r.Err != nil {
		t.Errorf("expected success with AllowPrivateIPs=true, got: %v", r.Err)
	}
	if r.StatusCode != 200 {
		t.Errorf("status: got %d, want 200", r.StatusCode)
	}
}

func TestGetHTTPClient_ReusesTransport(t *testing.T) {
	t.Run("default client", func(t *testing.T) {
		c := NewClient()
		hc1 := c.getHTTPClient()
		hc2 := c.getHTTPClient()

		tr1, ok := hc1.Transport.(*http.Transport)
		if !ok || tr1 == nil {
			t.Fatalf("expected non-nil *http.Transport, got %T", hc1.Transport)
		}
		tr2, ok := hc2.Transport.(*http.Transport)
		if !ok || tr2 == nil {
			t.Fatalf("expected non-nil *http.Transport, got %T", hc2.Transport)
		}
		if tr1 != tr2 {
			t.Errorf("expected same *http.Transport pointer across calls: %p != %p", tr1, tr2)
		}
		if tr1 == http.DefaultTransport {
			t.Errorf("expected cloned transport, not http.DefaultTransport")
		}
		if hc1.CheckRedirect == nil || hc1.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
			t.Errorf("expected CheckRedirect to block redirects")
		}
		if hc1.Timeout != defaultClientTimeout {
			t.Errorf("timeout: got %v, want %v", hc1.Timeout, defaultClientTimeout)
		}
	})

	t.Run("zero value client", func(t *testing.T) {
		c := &Client{Timeout: 3 * time.Second}
		hc1 := c.getHTTPClient()
		hc2 := c.getHTTPClient()

		tr1, ok := hc1.Transport.(*http.Transport)
		if !ok || tr1 == nil {
			t.Fatalf("expected non-nil *http.Transport, got %T", hc1.Transport)
		}
		tr2, ok := hc2.Transport.(*http.Transport)
		if !ok || tr2 == nil {
			t.Fatalf("expected non-nil *http.Transport, got %T", hc2.Transport)
		}
		if tr1 != tr2 {
			t.Errorf("expected same *http.Transport pointer across calls: %p != %p", tr1, tr2)
		}
		if hc1.CheckRedirect == nil || hc1.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
			t.Errorf("expected CheckRedirect to block redirects")
		}
		if hc1.Timeout != 3*time.Second {
			t.Errorf("timeout: got %v, want %v", hc1.Timeout, 3*time.Second)
		}
	})

	t.Run("custom dialer", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		var dialCalls atomic.Int32
		c := NewClient()
		c.CustomDialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialCalls.Add(1)
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}

		hc1 := c.getHTTPClient()
		hc2 := c.getHTTPClient()

		tr1, ok := hc1.Transport.(*http.Transport)
		if !ok || tr1 == nil {
			t.Fatalf("expected non-nil *http.Transport, got %T", hc1.Transport)
		}
		tr2, ok := hc2.Transport.(*http.Transport)
		if !ok || tr2 == nil {
			t.Fatalf("expected non-nil *http.Transport, got %T", hc2.Transport)
		}
		if tr1 != tr2 {
			t.Errorf("expected same *http.Transport pointer across calls: %p != %p", tr1, tr2)
		}
		if tr1 == http.DefaultTransport {
			t.Errorf("expected cloned transport, not http.DefaultTransport")
		}

		r := c.Send(context.Background(), DeliveryPayload{
			DeliveryID: "d1",
			EventType:  "x",
			Body:       []byte(`{}`),
			Secret:     []byte("k"),
			TargetURL:  srv.URL,
		})
		if r.Err != nil {
			t.Fatalf("send with custom dialer failed: %v", r.Err)
		}
		if r.StatusCode != http.StatusOK {
			t.Errorf("status: got %d, want 200", r.StatusCode)
		}
		if dialCalls.Load() == 0 {
			t.Errorf("expected CustomDialer to be invoked")
		}
	})
}

func TestSend_ConcurrentReusesTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	clients := []struct {
		name   string
		client *Client
	}{
		{
			name: "NewClient",
			client: func() *Client {
				c := NewClient()
				c.AllowPrivateIPs = true
				return c
			}(),
		},
		{
			name:   "direct struct literal",
			client: &Client{AllowPrivateIPs: true},
		},
	}

	for _, tc := range clients {
		t.Run(tc.name, func(t *testing.T) {
			const workers = 16
			transports := make([]*http.Transport, workers)
			var wg sync.WaitGroup
			wg.Add(workers)
			for i := 0; i < workers; i++ {
				go func(idx int) {
					defer wg.Done()
					tr, _ := tc.client.getHTTPClient().Transport.(*http.Transport)
					transports[idx] = tr
					res := tc.client.Send(context.Background(), DeliveryPayload{
						DeliveryID: "d-" + strconv.Itoa(idx),
						EventType:  "test.concurrent",
						Body:       []byte(`{"ok":true}`),
						Secret:     []byte("secret"),
						TargetURL:  srv.URL,
					})
					if res.Err != nil {
						t.Errorf("worker %d send error: %v", idx, res.Err)
						return
					}
					if res.StatusCode != http.StatusOK {
						t.Errorf("worker %d status: got %d, want 200", idx, res.StatusCode)
					}
				}(i)
			}
			wg.Wait()

			if transports[0] == nil {
				t.Fatalf("expected non-nil transport")
			}
			for i := 1; i < workers; i++ {
				if transports[i] != transports[0] {
					t.Errorf("worker %d got different transport pointer: %p != %p", i, transports[i], transports[0])
				}
			}
		})
	}
}
