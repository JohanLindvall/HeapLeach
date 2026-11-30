// SPDX-License-Identifier: MIT

package download

import (
	"errors"
	"fmt"
	"time"
)

// transferTimeoutError carries the retry budget out of the transfer loop.
// Unwrap preserves the network error for route recovery and final reporting.
type transferTimeoutError struct {
	err     error
	attempt int
}

func (e *transferTimeoutError) Error() string { return e.err.Error() }
func (e *transferTimeoutError) Unwrap() error { return e.err }

// deferTimeoutLocked releases the worker while a timed-out transfer waits
// for its next attempt. Caller holds mu; cancellation has already won.
func (m *Manager) deferTimeoutLocked(it *Item, err error) bool {
	timedOut, ok := errors.AsType[*transferTimeoutError](err)
	if !ok || it.retryPending || timedOut.attempt >= m.cfg.MaxRetries {
		return false
	}
	wait := transferRetryDelay(timedOut.attempt)
	m.enqueueLocked(it)
	it.transferRetries = timedOut.attempt + 1
	it.notBefore = time.Now().Add(wait)
	it.Note = fmt.Sprintf("connection timed out — retrying (%d of %d)", it.transferRetries, m.cfg.MaxRetries)
	time.AfterFunc(wait, m.signal)
	m.log.Info("connection timed out; retry deferred to the queue", "item", it.ID,
		"name", it.Name, "attempt", it.transferRetries, "wait", wait, "err", timedOut.err)
	return true
}
