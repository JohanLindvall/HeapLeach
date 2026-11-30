// SPDX-License-Identifier: MIT

package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JohanLindvall/HeapLeach/internal/config"
)

// testClient builds a client with retries but no browser-shaped transport,
// so tests exercise exactly the code under test against httptest servers.
func testClient(t *testing.T, retries int) *Client {
	t.Helper()
	t.Setenv("HEAPLEACH_UTLS", "0")
	return New("test-agent/1.0", "en-US,en;q=0.9", retries, 10*time.Second)
}

func TestDoRetriesTransientStatusThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, "payload")
	}))
	defer srv.Close()

	c := testClient(t, 2)
	req, err := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := c.Bytes(req)
	if err != nil {
		t.Fatalf("Bytes after one 503: %v", err)
	}
	if string(body) != "payload" {
		t.Errorf("body = %q", body)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("server saw %d calls, want 2", got)
	}
}

func TestDoGivesUpAfterTheRetryBudget(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	c := testClient(t, 1)
	req, _ := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	_, err := c.Do(req)
	if err == nil {
		t.Fatal("a host that only ever answers 502 should fail")
	}
	if !HasStatus(err, http.StatusBadGateway) {
		t.Errorf("error should carry the status: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("server saw %d calls, want the original try plus one retry", got)
	}
}

// A definitive answer is returned to the caller, not retried: a 404 today is
// a 404 on the next attempt too.
func TestDoDoesNotRetryDefinitiveStatuses(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer srv.Close()

	c := testClient(t, 3)
	req, _ := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("Do should hand a 404 back, not fail: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || calls.Load() != 1 {
		t.Errorf("status=%d calls=%d, want one un-retried 404", resp.StatusCode, calls.Load())
	}
}

func TestDoHonoursRetryAfter(t *testing.T) {
	var calls atomic.Int32
	var gap time.Duration
	var first time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			first = time.Now()
			w.Header().Set(HeaderRetryAfter, "1")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			gap = time.Since(first)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	c := testClient(t, 2)
	req, _ := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gap < time.Second {
		t.Errorf("second attempt arrived after %s, want the 1s the server asked for", gap)
	}
}

func TestDoStopsWhenTheContextDoes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	c := testClient(t, 5)
	req, _ := c.NewRequest(ctx, http.MethodGet, srv.URL, nil)

	done := make(chan error, 1)
	go func() {
		_, err := c.Do(req)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("cancelled request should report cancellation, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled request kept retrying")
	}
}

func TestDoReplaysTheBodyOnRetry(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 64)
		n, _ := r.Body.Read(b)
		bodies = append(bodies, string(b[:n]))
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := testClient(t, 2)
	req, err := c.NewRequest(context.Background(), http.MethodPost, srv.URL, []byte(`{"k":"v"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if len(bodies) != 2 || bodies[0] != bodies[1] || bodies[1] != `{"k":"v"}` {
		t.Errorf("retried request must carry the same body, got %q", bodies)
	}
}

func TestDoOnceNeverRetries(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c := testClient(t, 5)
	req, _ := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	if _, err := c.DoOnce(req); err == nil {
		t.Fatal("a refused request should be an error at once")
	}
	if calls.Load() != 1 {
		t.Errorf("DoOnce made %d requests, want exactly 1", calls.Load())
	}
}

func TestDoOncePassesADefinitiveAnswerThrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := testClient(t, 5)
	req, _ := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := c.DoOnce(req)
	if err != nil {
		t.Fatalf("a 404 is the caller's to read, not an error: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
}

func TestDoOnceReportsCancellationAsSuch(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithCancel(context.Background())
	c := testClient(t, 5)
	req, _ := c.NewRequest(ctx, http.MethodGet, srv.URL, nil)
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	if _, err := c.DoOnce(req); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the context's own cancellation", err)
	}
}

func TestDoDoesNotNameTheURLTwice(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	c := testClient(t, 0)
	req, _ := c.NewRequest(context.Background(), http.MethodGet, srv.URL+"/once", nil)
	_, err := c.Do(req)
	if err == nil {
		t.Fatal("a host that only ever answers 502 should fail")
	}
	if got := strings.Count(err.Error(), srv.URL+"/once"); got != 1 {
		t.Errorf("the URL appears %d times in %q, want once", got, err)
	}
}

func TestBytesReportsTheBodyOnFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"reason":"quota exceeded"}`, http.StatusForbidden)
	}))
	defer srv.Close()

	c := testClient(t, 0)
	req, _ := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	_, err := c.Bytes(req)
	if err == nil {
		t.Fatal("a 403 body read should fail")
	}
	// The body is usually where these hosts put the real reason, so the
	// error has to carry it.
	if !strings.Contains(err.Error(), "quota exceeded") {
		t.Errorf("error should quote the body: %v", err)
	}
	if !HasStatus(err, http.StatusForbidden) {
		t.Errorf("error should carry the typed status: %v", err)
	}
}

func TestGetJSONDecodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get(HeaderAccept), "application/json") {
			t.Errorf("Accept = %q, want a JSON accept", r.Header.Get(HeaderAccept))
		}
		fmt.Fprint(w, `{"name":"value"}`)
	}))
	defer srv.Close()

	c := testClient(t, 0)
	var out struct {
		Name string `json:"name"`
	}
	if err := c.GetJSON(context.Background(), srv.URL, nil, &out); err != nil {
		t.Fatal(err)
	}
	if out.Name != "value" {
		t.Errorf("decoded %+v", out)
	}
}

func TestGetJSONQuotesUndecodableBodies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<html>not json`)
	}))
	defer srv.Close()

	c := testClient(t, 0)
	var out map[string]any
	err := c.GetJSON(context.Background(), srv.URL, nil, &out)
	if err == nil || !strings.Contains(err.Error(), "not json") {
		t.Errorf("the undecodable body should be quoted for diagnosis, got %v", err)
	}
}

func TestNewRequestCarriesTheBrowserHeaders(t *testing.T) {
	c := testClient(t, 0)
	req, err := c.NewRequest(context.Background(), http.MethodGet, "https://example.test/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get(HeaderUserAgent); got != "test-agent/1.0" {
		t.Errorf("UA = %q", got)
	}
	if got := req.Header.Get(HeaderAcceptLanguage); got != "en-US,en;q=0.9" {
		t.Errorf("Accept-Language = %q", got)
	}
	if req.Header.Get(HeaderAccept) == "" {
		t.Error("no Accept header")
	}
}

// Redirects must keep the browser-ish headers: some hosts vary on the UA and
// a hop that dropped it would be served a different page.
func TestRedirectsKeepHeaders(t *testing.T) {
	var landed http.Header
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/end", http.StatusFound)
	})
	mux.HandleFunc("/end", func(w http.ResponseWriter, r *http.Request) {
		landed = r.Header.Clone()
	})

	c := testClient(t, 0)
	req, _ := c.NewRequest(context.Background(), http.MethodGet, srv.URL+"/start", nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := landed.Get(HeaderUserAgent); got != "test-agent/1.0" {
		t.Errorf("UA after redirect = %q", got)
	}
	if got := landed.Get(HeaderAcceptLanguage); got != "en-US,en;q=0.9" {
		t.Errorf("Accept-Language after redirect = %q", got)
	}
}

func TestRedirectChainIsBounded(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/", http.StatusFound) // forever
	})

	c := testClient(t, 0)
	req, _ := c.NewRequest(context.Background(), http.MethodGet, srv.URL+"/", nil)
	_, err := c.Do(req)
	if err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Errorf("an endless redirect chain should be stopped and named, got %v", err)
	}
}

func TestHasStatus(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", &StatusError{Code: 401, Status: "401 Unauthorized"})
	if !HasStatus(err, 401) {
		t.Error("a wrapped StatusError should match its code")
	}
	if HasStatus(err, 404, 500) {
		t.Error("matched a code the error does not carry")
	}
	if HasStatus(errors.New("plain"), 401) {
		t.Error("a plain error has no status to match")
	}
	if HasStatus(nil, 401) {
		t.Error("nil has no status to match")
	}
}

func TestRetryAfterForms(t *testing.T) {
	for name, parse := range map[string]func(http.Header) (time.Duration, bool){
		"headers": RetryAfter,
		"response": func(header http.Header) (time.Duration, bool) {
			return retryAfter(&http.Response{Header: header})
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name, value string
				min, max    time.Duration
				stated      bool
			}{
				{"absent", "", 0, 0, false},
				{"zero", "0", 0, 0, true},
				{"seconds", "3", 3 * time.Second, 3 * time.Second, true},
				{"date", time.Now().Add(2 * time.Second).UTC().Format(http.TimeFormat), time.Nanosecond, 2 * time.Second, true},
				{"past date", time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat), 0, 0, true},
				{"capped seconds", "9999999", config.MaxRetryAfter, config.MaxRetryAfter, true},
				{"capped date", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat), config.MaxRetryAfter, config.MaxRetryAfter, true},
				{"invalid", "soon", 0, 0, false},
				{"negative", "-1", 0, 0, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					wait, stated := parse(http.Header{HeaderRetryAfter: {tc.value}})
					if stated != tc.stated || wait < tc.min || wait > tc.max {
						t.Errorf("Retry-After %q = (%s, %v), want delay in [%s, %s], stated %v", tc.value, wait, stated, tc.min, tc.max, tc.stated)
					}
				})
			}
		})
	}
}

func TestStatusErrorMessage(t *testing.T) {
	long := strings.Repeat("x", 500)
	err := &StatusError{Code: 500, Status: "500 Internal Server Error", URL: "https://example.test/a", Body: long}
	msg := err.Error()
	if len(msg) > 300 {
		t.Errorf("a huge body must be truncated in the message, got %d bytes", len(msg))
	}
	if !strings.Contains(msg, "500") {
		t.Errorf("message should carry the status: %q", msg)
	}
}

// An HTML error page is quoted by its title alone: the rest is a WAF's or
// a CDN's markup. A plain or JSON refusal is quoted as it came, as is plain
// text a server labels HTML by default, and Body keeps every byte either way.
func TestStatusErrorQuotesAnHTMLPageByItsTitle(t *testing.T) {
	page := "<!DOCTYPE html>\n<html><head><title>  Access\n denied &amp; logged </title>" +
		"<script>var x = 1;</script><style>body{}</style></head><body>Ray ID</body></html>"
	for _, tc := range []struct {
		name, kind, body, want, absent string
	}{
		{"declared HTML", "text/html; charset=utf-8", page, "(Access denied & logged)", "<script"},
		{"sniffed HTML", "", page, "(Access denied & logged)", "<script"},
		{"untitled HTML", "text/html", "<html><head></head><body><div>x</div></body></html>", "403 Forbidden", "<div"},
		{"JSON", "application/json", `{"error":"quota exceeded"}`, `({"error":"quota exceeded"})`, ""},
		{"plain", "text/plain", "slow down", "(slow down)", ""},
		{"plain text labelled HTML", "text/html", "Too many connections from your IP\n",
			"(Too many connections from your IP)", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &StatusError{Code: 403, Status: "403 Forbidden", URL: "https://example.test/a",
				Body: tc.body, Header: http.Header{HeaderContentType: {tc.kind}}}
			msg := err.Error()
			if !strings.Contains(msg, tc.want) || tc.absent != "" && strings.Contains(msg, tc.absent) {
				t.Errorf("message %q, want %q without %q", msg, tc.want, tc.absent)
			}
			if tc.name == "untitled HTML" && strings.Contains(msg, "(") {
				t.Errorf("an untitled page quoted something: %q", msg)
			}
		})
	}
}

func TestHeaderHelpers(t *testing.T) {
	base := Header{"A": "1", "B": "2"}
	merged := base.Merge(Header{"B": "3", "C": "4"})
	if merged["A"] != "1" || merged["B"] != "3" || merged["C"] != "4" {
		t.Errorf("Merge = %v", merged)
	}
	if base["B"] != "2" {
		t.Error("Merge must not mutate its receiver")
	}

	if got := Referer("https://example.test/")[HeaderReferer]; got != "https://example.test/" {
		t.Errorf("Referer = %q", got)
	}
	ro := RefererOrigin("https://example.test/page", "https://example.test")
	if ro[HeaderReferer] != "https://example.test/page" || ro[HeaderOrigin] != "https://example.test" {
		t.Errorf("RefererOrigin = %v", ro)
	}
	so := SiteOrigin("https://example.test")
	if so[HeaderReferer] != "https://example.test/" || so[HeaderOrigin] != "https://example.test" {
		t.Errorf("SiteOrigin = %v", so)
	}
}

func TestStreamingClientSharesEverythingButTheTimeout(t *testing.T) {
	c := testClient(t, 2)
	s := c.Streaming()
	if s.hc.Timeout != 0 {
		t.Errorf("streaming timeout = %s, want none", s.hc.Timeout)
	}
	if c.hc.Timeout == 0 {
		t.Error("the original client's timeout must be untouched")
	}
	if s.UserAgent() != c.UserAgent() {
		t.Error("streaming client changed the UA")
	}
	if s.hc.Jar != c.hc.Jar {
		t.Error("streaming client must share the cookie jar")
	}
}

func TestRequestTimeoutCapKeepsShorterLimitsAndSharesTheSession(t *testing.T) {
	c := New("test", "en", 2, time.Minute)
	defer c.CloseIdleConnections()
	limited := c.WithTimeout(100 * time.Millisecond)
	if limited.hc.Timeout != 100*time.Millisecond || c.hc.Timeout != time.Minute {
		t.Fatalf("limited timeout=%s original=%s", limited.hc.Timeout, c.hc.Timeout)
	}
	if limited.hc.Transport != c.hc.Transport || limited.hc.Jar != c.hc.Jar || limited.maxRetries != c.maxRetries {
		t.Fatal("the request timeout changed the session or retry policy")
	}
	if got := limited.WithTimeout(time.Second).hc.Timeout; got != limited.hc.Timeout {
		t.Fatalf("lengthened an existing timeout: %s", got)
	}
	streaming := c.Streaming()
	bounded := streaming.WithTimeout(time.Second)
	if bounded.hc.Timeout != time.Second || bounded.headerTimeout != 0 || streaming.hc.Timeout != 0 {
		t.Fatal("bounding a complete response changed the original streaming client")
	}
}

// rateLimitedClient is testClient with the rate limit's waits shortened, so
// the behaviour is exercised without sitting out the production intervals.
func rateLimitedClient(t *testing.T, retries int) *Client {
	t.Helper()
	c := testClient(t, retries)
	c.rateLimitBase = 2 * time.Millisecond
	c.rateLimitMax = 10 * time.Millisecond
	return c
}

// A 429 is the host asking us to come back, so it is waited out rather than
// counted as a failure — several times over, and past the point where the
// ordinary retry budget would have given up.
func TestDoWaitsOutARateLimit(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, "payload")
	}))
	defer srv.Close()

	// No ordinary retries at all: the rate limit must not be drawing on them.
	c := rateLimitedClient(t, 0)
	req, err := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := c.Bytes(req)
	if err != nil {
		t.Fatalf("Bytes after three 429s: %v", err)
	}
	if string(body) != "payload" {
		t.Errorf("body = %q, want the payload once the limit lifted", body)
	}
	if got := calls.Load(); got != 4 {
		t.Errorf("made %d attempts, want 4 — three refused and the one that worked", got)
	}
}

// Waiting out a limiter must leave the ordinary budget untouched: a request
// that is rate-limited and then meets a dropped connection still has its own
// retries in hand.
func TestRateLimitDoesNotSpendTheRetryBudget(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1, 2:
			w.WriteHeader(http.StatusTooManyRequests)
		case 3:
			w.WriteHeader(http.StatusServiceUnavailable) // a genuine transient failure
		default:
			fmt.Fprint(w, "payload")
		}
	}))
	defer srv.Close()

	// One ordinary retry, which the 503 needs and the two 429s must not have
	// taken.
	c := rateLimitedClient(t, 1)
	req, err := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Bytes(req); err != nil {
		t.Fatalf("Bytes: %v — the rate limit spent the retry the 503 needed", err)
	}
	if got := calls.Load(); got != 4 {
		t.Errorf("made %d attempts, want 4", got)
	}
}

// Patience is bounded: a host that never lets up is reported as the rate
// limit it is, rather than being asked forever.
func TestDoGivesUpOnAPermanentRateLimit(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := rateLimitedClient(t, 0)
	req, err := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Bytes(req)
	if err == nil {
		t.Fatal("a host that always refuses was never reported")
	}
	if !HasStatus(err, http.StatusTooManyRequests) {
		t.Errorf("err = %v, want it to carry the 429 the host actually sent", err)
	}
	// The first attempt plus the rate limit's own budget, and nothing from
	// the ordinary one.
	if want := int32(config.RateLimitRetries + 1); calls.Load() != want {
		t.Errorf("made %d attempts, want %d", calls.Load(), want)
	}
}

// A host naming its own interval is believed over the schedule here, which
// is why Retry-After is read at all.
func TestRateLimitHonoursRetryAfter(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set(HeaderRetryAfter, "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, "payload")
	}))
	defer srv.Close()

	c := rateLimitedClient(t, 0) // its own waits are milliseconds; the host asks for a second
	req, err := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := c.Bytes(req); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited < time.Second {
		t.Errorf("waited %s, want at least the second the host asked for", waited.Round(time.Millisecond))
	}
}

func TestGetStringAsksLikeANavigation(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte("<html>page</html>"))
	}))
	defer server.Close()

	body, err := testClient(t, 0).GetString(context.Background(), server.URL, Header{"X-Custom": "yes"})
	if err != nil {
		t.Fatal(err)
	}
	if body != "<html>page</html>" {
		t.Errorf("body = %q", body)
	}
	// A page fetch has to look like a browser navigating, not like script:
	// several hosts read exactly these to decide which of the two they are
	// answering.
	if accept := got.Get(HeaderAccept); !strings.HasPrefix(accept, "text/html") {
		t.Errorf("Accept = %q, want the navigation form", accept)
	}
	if dest := got.Get(HeaderSecFetchDest); dest != "document" {
		t.Errorf("Sec-Fetch-Dest = %q, want document", dest)
	}
	if mode := got.Get(HeaderSecFetchMode); mode != "navigate" {
		t.Errorf("Sec-Fetch-Mode = %q, want navigate", mode)
	}
	if v := got.Get("X-Custom"); v != "yes" {
		t.Errorf("extra header lost: %q", v)
	}
}

func TestPostJSONRoundTrip(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get(HeaderContentType); ct != ContentTypeJSON {
			t.Errorf("Content-Type = %q", ct)
		}
		var in struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"echo": in.ID})
	}))
	defer server.Close()

	var out struct {
		Echo string `json:"echo"`
	}
	err := testClient(t, 0).PostJSON(context.Background(), server.URL, nil,
		map[string]string{"id": "abc123"}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if out.Echo != "abc123" {
		t.Errorf("echo = %q", out.Echo)
	}
}

// A caller that wants no answer back still needs the failure: fire-and-forget
// posts exist here, silently swallowed errors do not.
func TestPostJSONWithoutOutStillReportsFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusForbidden)
	}))
	defer server.Close()

	err := testClient(t, 0).PostJSON(context.Background(), server.URL, nil, map[string]string{}, nil)
	if !HasStatus(err, http.StatusForbidden) {
		t.Errorf("err = %v, want the 403 to surface", err)
	}
}

// A nil in must still send a body: some endpoints refuse a bodyless POST.
func TestPostJSONWithNilBodySendsAnEmptyOne(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.ContentLength != 0 || len(body) != 0 {
			t.Errorf("body = %q (length %d), want empty", body, r.ContentLength)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	if err := testClient(t, 0).PostJSON(context.Background(), server.URL, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestBytesRejectsOversizedSuccessfulBodies(t *testing.T) {
	for _, size := range []int{config.MaxResponseBytes, config.MaxResponseBytes + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, strings.Repeat("x", size))
			}))
			defer server.Close()
			body, err := testClient(t, 0).GetString(context.Background(), server.URL, nil)
			if size > config.MaxResponseBytes {
				if err == nil || body != "" {
					t.Fatalf("oversized body returned %d bytes with error %v", len(body), err)
				}
			} else if err != nil || len(body) != size {
				t.Fatalf("body length = %d, err = %v", len(body), err)
			}
		})
	}
}

func TestRetryAfterClampsBeforeDurationConversion(t *testing.T) {
	resp := &http.Response{Header: http.Header{HeaderRetryAfter: {"9223372037"}}}
	delay, stated := retryAfter(resp)
	if !stated || delay != config.MaxRetryAfter {
		t.Fatalf("delay = %s, stated = %v", delay, stated)
	}
}

func TestStreamingTimeoutCoversHeadersButNotBody(t *testing.T) {
	for _, delayHeaders := range []bool{true, false} {
		t.Run(fmt.Sprint(delayHeaders), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !delayHeaders {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
				}
				select {
				case <-time.After(150 * time.Millisecond):
					_, _ = w.Write([]byte("data"))
				case <-r.Context().Done():
				}
			}))
			defer server.Close()
			client := New("test", "en", 0, 50*time.Millisecond).Streaming()
			req, err := client.NewRequest(context.Background(), http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if delayHeaders {
				if !errors.Is(err, errHeaderTimeout) {
					t.Fatalf("header timeout: %v", err)
				}
				if ne, ok := errors.AsType[net.Error](err); !ok || !ne.Timeout() {
					t.Fatalf("header deadline lost its network-timeout classification: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "data" {
				t.Fatalf("streaming body: %q, %v", body, err)
			}
		})
	}
}

func TestFetchReadsWithoutNavigating(t *testing.T) {
	var asked http.Header
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/end", http.StatusFound)
	})
	mux.HandleFunc("/end", func(w http.ResponseWriter, r *http.Request) {
		asked = r.Header.Clone()
		w.Header().Set(HeaderCacheControl, "max-age=60")
		_, _ = io.WriteString(w, "#EXTM3U")
	})

	body, resp, err := testClient(t, 0).Fetch(context.Background(), srv.URL+"/start", Referer("https://example.test/"))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "#EXTM3U" {
		t.Errorf("body = %q", body)
	}
	// Relative references resolve against the address that answered.
	if resp.Request.URL.Path != "/end" {
		t.Errorf("final URL = %s, want the redirect's target", resp.Request.URL)
	}
	if got := resp.Header.Get(HeaderCacheControl); got != "max-age=60" {
		t.Errorf("Cache-Control = %q, want the response's own", got)
	}
	// A script or playlist is not a page being navigated to.
	if got := asked.Get(HeaderAccept); got != AcceptAny {
		t.Errorf("Accept = %q, want the client's default %q", got, AcceptAny)
	}
	if got := asked.Get(HeaderSecFetchMode); got != "cors" {
		t.Errorf("Sec-Fetch-Mode = %q, want cors", got)
	}
	if got := asked.Get(HeaderReferer); got != "https://example.test/" {
		t.Errorf("Referer = %q", got)
	}
}

func TestFetchRefusesAnOversizedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("x", config.MaxResponseBytes+1))
	}))
	defer srv.Close()
	// Cut short, a script or playlist would parse as something it is not.
	body, _, err := testClient(t, 0).Fetch(context.Background(), srv.URL, nil)
	if err == nil || body != nil {
		t.Fatalf("oversized body returned %d bytes with error %v", len(body), err)
	}
}

func TestNewStatusErrorNamesTheAddressAsked(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/asked", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/signed?token=secret", http.StatusFound)
	})
	mux.HandleFunc("/signed", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Reason", "gone")
		w.WriteHeader(http.StatusGone)
		_, _ = io.WriteString(w, "removed"+strings.Repeat(".", 2*config.ErrorBodySample))
	})

	c := testClient(t, 0)
	req, _ := c.NewRequest(context.Background(), http.MethodGet, srv.URL+"/asked", nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	se := NewStatusError(resp)
	if se.URL != srv.URL+"/asked" {
		t.Errorf("URL = %q, want the address asked for, not the redirect's target", se.URL)
	}
	if se.Code != http.StatusGone || !strings.HasPrefix(se.Body, "removed") || len(se.Body) != config.ErrorBodySample {
		t.Errorf("code %d, body of %d bytes starting %.10q: want 410 and a bounded sample", se.Code, len(se.Body), se.Body)
	}
	if se.Header.Get("X-Reason") != "gone" {
		t.Errorf("headers not kept: %v", se.Header)
	}
}

func TestDoQuotesTheLastRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down for maintenance", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c := testClient(t, 0)
	req, _ := c.NewRequest(context.Background(), http.MethodGet, srv.URL, nil)
	_, err := c.Do(req)
	if !HasStatus(err, http.StatusServiceUnavailable) || !strings.Contains(err.Error(), "down for maintenance") {
		t.Errorf("error = %v, want the 503 and the reason its body gave", err)
	}
}

func TestResponsesAreLoggedOutsideTransfers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	var out strings.Builder
	log := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := WithResponseLog(context.Background(), log)
	c := testClient(t, 0)
	if _, err := c.GetString(ctx, srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "http: response"); n != 1 {
		t.Fatalf("logged %d response lines, want one:\n%s", n, out.String())
	}
	// The ordinary job logger keeps only what went wrong.
	out.Reset()
	if _, err := c.GetString(WithLogger(context.Background(), log), srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("a job's logger recorded a response that went right:\n%s", out.String())
	}
	// A transfer's client stays quiet: a segmented video is thousands of
	// responses, and the transfer reports its own failures.
	out.Reset()
	if _, err := c.Streaming().GetString(ctx, srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("the streaming client logged:\n%s", out.String())
	}
}
