// SPDX-License-Identifier: MIT

package download

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JohanLindvall/HeapLeach/internal/config"
	"github.com/JohanLindvall/HeapLeach/internal/extractor"
	"github.com/JohanLindvall/HeapLeach/internal/httpx"
)

func TestTimeoutYieldsWorkerAndRetries(t *testing.T) {
	for _, recovers := range []bool{false, true} {
		t.Run(map[bool]string{false: "budget exhausted", true: "recovers"}[recovers], func(t *testing.T) {
			var calls atomic.Int32
			slow := testServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 || !recovers {
					<-r.Context().Done()
					return
				}
				_, _ = w.Write([]byte("recovered file"))
			}))
			quick := testServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("healthy file"))
			}))
			m := testManager(t, func(c *config.Config) { c.MaxRetries = 1 })
			// Isolate whole-transfer retries from the HTTP request's budget.
			m.client = httpx.New(config.DefaultUserAgent, "", 0, 100*time.Millisecond).Streaming()
			m.mu.Lock()
			job := &Job{ID: newID(), Source: "https://example.test/collection"}
			items := m.queueJobLocked(job,
				extractor.File{URL: slow.URL + "/slow.bin", Name: "slow.bin", Size: -1},
				extractor.File{URL: quick.URL + "/quick.bin", Name: "quick.bin", Size: -1})
			m.mu.Unlock()
			m.Start()
			waitLocked(t, m, 5*time.Second, func() bool { return items[1].Status == StatusDone })
			m.mu.Lock()
			status, note, due := items[0].Status, m.itemNoteLocked(items[0]), items[0].notBefore
			m.mu.Unlock()
			if status != StatusQueued || !strings.Contains(note, "timed out") || !due.After(time.Now()) || calls.Load() != 1 {
				t.Fatalf("healthy file did not finish during timeout backoff: status=%s note=%q calls=%d", status, note, calls.Load())
			}
			want := StatusFailed
			if recovers {
				want = StatusDone
			}
			waitLocked(t, m, 5*time.Second, func() bool { return items[0].Status == want })
			if calls.Load() != 2 {
				t.Fatalf("got %d attempts, want exactly two", calls.Load())
			}
			if recovers {
				got, err := os.ReadFile(filepath.Join(m.DownloadDir(), "slow.bin"))
				if err != nil || string(got) != "recovered file" {
					t.Fatalf("recovered contents=%q error=%v", got, err)
				}
			} else {
				if err := m.RetryItem(job.ID, items[0].ID); err != nil {
					t.Fatal(err)
				}
				waitLocked(t, m, 5*time.Second, func() bool { return items[0].Status == StatusFailed })
				if calls.Load() != 4 {
					t.Fatalf("manual retry did not restore the budget: %d requests", calls.Load())
				}
			}
		})
	}
}

func TestTimeoutBudgetSurvivesAdmissionAndManualRetryWins(t *testing.T) {
	m := testManager(t, func(c *config.Config) { c.MaxRetries = 2 })
	it := &Item{Status: StatusRunning, transferRetries: 1}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Host admission is not a fresh user retry.
	m.enqueueLocked(it)
	if it.transferRetries != 1 {
		t.Fatal("host admission reset the timeout budget")
	}
	it.retryPending = true
	if m.deferTimeoutLocked(it, &transferTimeoutError{err: dialTimeout}) {
		t.Fatal("queued the item twice while a user retry was pending")
	}
	if m.deferTimeoutLocked(it, context.Canceled) {
		t.Fatal("deferred a cancellation")
	}
}
