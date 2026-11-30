// SPDX-License-Identifier: MIT

package download

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/JohanLindvall/HeapLeach/internal/config"
	"github.com/JohanLindvall/HeapLeach/internal/extractor"
	"github.com/JohanLindvall/HeapLeach/internal/httpx"
	"github.com/JohanLindvall/HeapLeach/internal/tools"
	"github.com/JohanLindvall/HeapLeach/internal/util"
)

// transfer downloads one item to disk, resuming and retrying as needed.
func (m *Manager) transfer(ctx context.Context, it *Item) error {
	// This item's turn at its host comes before anything is minted, and the
	// order matters both ways round.
	//
	// A link is signed for minutes and an item may sit in a queue for hours
	// or days behind a host that is taking one download at a time, so a
	// link minted before the wait would expire where it stood. And a
	// signature spent on a transfer that is then turned away is a request
	// made of a host that has just asked for fewer of them.
	//
	// The host is known from wherever this item last resolved to. An item
	// that has never run knows none, so it signs once and takes its turn
	// against what that produced — where the worker pool is the only thing
	// bounding it, which is a far smaller number than the queue behind it.
	slotHost := m.itemHost(it)
	// Named apart from every other release in this function on purpose:
	// the part-file claim below reuses the obvious name, and a deferred
	// closure reading the variable at call time gave the part file back
	// twice and the host slot never.
	freeSlot, hostLimit, admitted := m.hostGate.tryAdmit(slotHost)
	if !admitted {
		return &hostQueuedError{host: slotHost, limit: hostLimit}
	}
	// Reads the variable at call time, so a slot swapped below is the one
	// given back.
	defer func() {
		freeSlot()
		// A freed slot is somebody else's turn, and the dispatcher is
		// asleep until told there is something to look at.
		m.signal()
	}()

	if err := m.resolveTarget(ctx, it); err != nil {
		return err
	}
	// What it resolved to may not be where the slot was taken: an item on
	// its first run had no host to name, and a resolver may rotate to
	// another of the site's servers.
	if host := m.itemHost(it); host != slotHost {
		freeSlot()
		m.signal()

		var ok bool
		freeSlot, hostLimit, ok = m.hostGate.tryAdmit(host)
		if !ok {
			freeSlot = func() {}
			return &hostQueuedError{host: host, limit: hostLimit}
		}
		slotHost = host
	}

	m.mu.Lock()
	name := SafeName(it.Name)
	rel := it.Dir
	expected := it.Size
	firstAttempt := it.transferRetries
	approx := it.SizeApprox
	// The part file is keyed on the job's source — the URL the user
	// submitted — because the item's own URL is often a signed link that
	// expires between runs, and a key that changes every run cannot resume
	// anything.
	source := m.jobSourceLocked(it)
	isPlaylist := len(it.Segments) > 0
	withAudio := isPlaylist && len(it.Audio) > 0
	external := it.External
	encrypted := it.cipher != nil
	m.mu.Unlock()

	root, err := os.OpenRoot(m.DownloadDir())
	if err != nil {
		return err
	}
	defer root.Close()
	files := transferFiles{root: root}
	dir := filepath.Join(root.Name(), rel)
	if err := root.MkdirAll(filepath.Join(".", rel), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}

	// A previous run may already have finished this exact file. A size a
	// listing page rounded for display cannot settle that question, so
	// those wait for the length the server itself reports.
	if expected > 0 && !approx {
		if m.alreadyOnDisk(it, dir, rel, name, expected, files) {
			return nil
		}
	}

	// The part file is scoped by a hash of the source URL, so an
	// interrupted transfer is picked up again by the next run. If that
	// exact path is already being written — the same URL queued twice —
	// this transfer falls back to a name only it can hold.
	parts := partNames(name, source, it.ID)
	part := filepath.Join(dir, parts[0])
	release, ok := m.claimPart(part)
	if !ok {
		part = filepath.Join(dir, parts[1])
		if release, ok = m.claimPart(part); !ok {
			return fmt.Errorf("part file %s is already in use", part)
		}
	}
	defer release()

	// A soundtrack kept apart from the video is joined to it with ffmpeg,
	// and without ffmpeg the video alone would be silent. Asked before a
	// byte is fetched rather than once the whole of it has been.
	if withAudio {
		if _, ok := tools.Find(tools.FFmpeg); !ok {
			return errNoFFmpegToJoin()
		}
	}

	// Decryption happens in the byte writer, which neither of the paths
	// below goes through. No host serves an encrypted playlist or hands one
	// to an external tool, so this is an assertion rather than a
	// limitation — but writing ciphertext to disk unremarked would look
	// like a corrupt file rather than like a bug.
	if encrypted && (isPlaylist || external != "") {
		return errors.New("this host serves the file encrypted in a form the downloader cannot decrypt")
	}

	// An external downloader writes the finished file itself, so none of
	// the part-file, resume or rename machinery below applies.
	if external != "" {
		return m.transferExternal(ctx, it, dir, rel)
	}

	// The slot taken above is held for the whole transfer, retries and the
	// waiting between them included. That is what bounds how many workers a
	// struggling host can tie up: only as many items as it is taking can be
	// in its retry cycle at all, and every other item is handed back to the
	// queue rather than sitting in a worker — which is what lets the hosts
	// that are coping carry on at full speed while one is not.
	//
	// A re-resolve between attempts may mint a link on another of the
	// site's storage servers, and the slot stays charged where it was
	// taken; the alternative is giving up a place in a queue this item is
	// already at the front of.
	var busyWaits, limitWaits int
	for attempt := firstAttempt; ; attempt++ {
		var (
			final string
			err   error
		)
		// How far the part file had got before this attempt, so its own
		// contribution can be told afterwards: an attempt that got the file
		// further is judged apart from one that got it nowhere, below.
		before := m.onDisk(it, part, files)
		if isPlaylist {
			final, err = m.transferPlaylist(ctx, it, part, name, files)
		} else {
			final, err = m.transferOnce(ctx, it, part, name, files)
		}
		if err == nil {
			name = final
			break
		}
		// The file was already in the destination at the right length.
		// alreadyOnDisk has recorded it; there is nothing left to rename,
		// and whatever partial state an earlier run left is dead weight.
		if errors.Is(err, errAlreadyComplete) {
			_ = files.remove(part)
			clearTransferState(part, files)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The host's own word on its refusal comes before anything general
		// is made of it: an address that has used up its quota is told to
		// wait, which no retry here would change. Through a proxy the
		// refusal arrives as the route's, so this goes first.
		if meant := m.refusedByHost(ctx, it, err); meant != nil {
			return meant
		}
		if isErr[*httpx.RouteError](err) {
			return &routeTransferError{err: err, moved: m.onDisk(it, part, files) > before}
		}
		if isErr[*httpx.ChallengeError](err) {
			return err
		}
		// A link bound to the address that obtained it, refused because
		// another address is using it now: one route can present several.
		// The link is no use from here, so the resolver drops it. Through a
		// proxy that is the route's doing, and the file goes to another route,
		// which starts its own; on the direct route the next attempt below
		// mints a link from the address in use now. Either way the part file
		// carries what was fetched.
		if discard := m.discarder(it); discard != nil && refusedForAddress(err) {
			discard()
			if httpx.RouteID(ctx) != "" {
				return &extractor.RefusedError{Err: err}
			}
			err = &addressRefusedError{err: err}
		}
		// Let direct-first hosts recover on another address before ordinary
		// retries or host backoff repeat the same failed route.
		if httpx.RouteID(ctx) == "" && retryRouteFailure(err) && m.proxyRecovers(it) {
			return err
		}
		if isErr[*busyHostError](err) && httpx.RouteID(ctx) != "" {
			return &routeTransferError{err: &httpx.RouteError{Err: err}, moved: m.onDisk(it, part, files) > before}
		}
		if errors.Is(err, errFileChanged) {
			if err := files.truncate(part); err != nil {
				return err
			}
			clearTransferState(part, files)
			m.setProgress(it, 0)
		}

		// A busy host has not failed; it has asked us to come back. Those
		// attempts do not spend the retry budget, which exists for
		// transfers that are actually going wrong — but patience only pays
		// where trying again can change the answer. An item with a
		// resolver re-signs its link or rotates to another mirror each
		// time; one without asks the same URL the same way, and if that
		// keeps answering with a web page it is almost always because the
		// URL *is* a web page — a pasted link no extractor recognised — so
		// those attempts are capped rather than retried forever.
		if busy, ok := errors.AsType[*busyHostError](err); ok {
			m.mu.Lock()
			rotates := it.resolve != nil
			m.mu.Unlock()
			if !rotates && busyWaits >= config.BusyRetryLimit {
				return pageNotAFile(busy)
			}
			busyWaits++
			wait := util.Backoff(busyWaits-1, m.timings.busyBase, m.timings.busyMax)
			// A host with several storage servers per file is rotated to
			// the next one by resolving again, which may not be busy.
			// This was not a failure, so the attempt is not counted.
			if attempt, err = m.retryUnspent(ctx, it, attempt-1, wait, busyNote(rotates, wait, busyWaits),
				"host busy, waiting", "item", it.ID, "name", name, "attempt", busyWaits, "wait", wait); err != nil {
				return err
			}
			continue
		}

		// A host refusing because this caller already has too many downloads
		// open has not failed either, and unlike a busy host it is not even
		// describing itself: it is describing a queue this program is
		// filling, which clears as its own other transfers finish. So this
		// waits rather than failing, and the wait does not spend the retry
		// budget, which exists for transfers that are going wrong.
		//
		// The cap is what keeps that honest. The identical refusal arrives
		// when the connections belong to something else on this address, and
		// then no amount of waiting here will free one.
		if refusedForConnectionCount(err) {
			// Extra connections to a host that just refused a needed one are
			// not worth attempting, by this transfer or any other. Saying so
			// once spares every sibling a refusal apiece to learn it.
			m.mu.Lock()
			host := hostOf(it.URL)
			m.mu.Unlock()
			m.hosts.saturated(host)

			if limitWaits >= config.ConnectionLimitRetries {
				return err
			}
			limitWaits++
			wait := util.Backoff(limitWaits-1, m.timings.busyBase, m.timings.busyMax)
			note := fmt.Sprintf("%s allows only so many downloads at once — waiting %s "+
				"for one to finish (attempt %d of %d)", host, wait.Round(time.Second),
				limitWaits, config.ConnectionLimitRetries)
			// Being told to queue is not a failed attempt.
			if attempt, err = m.retryUnspent(ctx, it, attempt-1, wait, note,
				"host is at its connection limit, waiting", "item", it.ID, "name", name,
				"host", host, "attempt", limitWaits, "wait", wait); err != nil {
				return err
			}
			continue
		}

		// A host answering 503 is neither failing nor refusing: it is
		// saying it cannot take what it is being given just now. Bunkr's
		// storage backend does this under load — it serves a few files,
		// falls over, and answers the rest 503 — and the ordinary retry
		// budget is the wrong tool for it twice over. It is spent in a few
		// seconds, which is no time at all for a backend to recover in;
		// and every one of those attempts is more load on the thing that
		// is already carrying too much.
		//
		// So this hands the item back rather than waiting here, and takes
		// two things away from the host: it is left alone for a while, and
		// until it says otherwise it gets one transfer at a time.
		//
		// Waiting here is what the first two versions of this did, and it
		// is wrong in a way that looks right. The item keeps its slot while
		// it sleeps, so the transfers admitted before the host started
		// refusing carry on retrying alongside each other — four rows all
		// reading "attempt 5 of 10" against a host taking one download at a
		// time, which is the state this was supposed to prevent. An item
		// that has been refused holds nothing worth keeping: there is no
		// open connection, only a place in a queue that is better given to
		// something else.
		if se, ok := overloadedHost(err); ok {
			// The host that actually answered, which is where the link
			// resolved to and not the site the job was submitted from. On
			// a queue built from an index site those are different
			// machines, and throttling the index would hold back a queue
			// without touching the host that is struggling, under a
			// message naming the wrong one.
			//
			// A limit of zero means nothing was throttled: the host has
			// never got a transfer going, so it is unavailable rather than
			// overloaded. That is still left alone — a host can come back —
			// but there is no rate of ours to find, and the note says which
			// of the two this is.
			key := hostLabel(m.itemHost(it), se)
			limit, wait := m.hostGate.overloaded(key, m.timings.busyBase, m.timings.busyMax)

			served := m.hostGate.lastServed(key)
			m.mu.Lock()
			if !it.refusedAt.IsZero() && served.After(it.refusedAt) {
				it.overloadWaits = 0
			}
			it.refusedAt = time.Now()
			it.overloadWaits++
			turns := it.overloadWaits
			m.mu.Unlock()
			if turns > config.OverloadRetries {
				// This item fails, but the refusal still pushed the host's
				// quiet period out, and whatever else is queued behind it
				// is passed over until that ends. Nothing else is due to
				// wake the dispatcher then, so ask for it here.
				if wait > 0 {
					time.AfterFunc(wait, m.signal)
				}
				return err
			}
			m.log.Info("host overloaded, item returned to the queue", "item", it.ID,
				"name", name, "host", key, "limit", limit, "turn", turns, "quiet", wait)
			return &hostQueuedError{host: key, limit: limit, wait: wait, turn: turns}
		}

		// Moved means the file is further along than the disk held when the
		// attempt began — not that bytes arrived, which is a different thing:
		// a server that ignores Range and starts over on every request
		// delivers plenty and gets nowhere. Received bytes may also be in a
		// buffer whose flush failed, so re-read the resumable disk state.
		after := m.onDisk(it, part, files)
		moved := after > before
		if moved {
			m.mu.Lock()
			it.transferRetries = 0
			m.mu.Unlock()
		}

		// A stall is handed straight back rather than retried in place.
		// Retrying here would pin this worker for another StallTimeout
		// against a host that has stopped serving, while the queue waits
		// behind it; runItem sends the item to the back of the queue
		// instead, so whatever can move, moves. It is told whether bytes
		// landed first, since that decides what the deferral costs.
		if stall, ok := errors.AsType[*stalledError](err); ok {
			stall.moved = moved
			return err
		}

		if !retryableTransfer(err) {
			return err
		}

		// An attempt that moved bytes and then lost its connection is not
		// the transfer going wrong but one connection going wrong, on a host
		// that was serving the file a moment ago — a CDN node dropping every
		// few dozen megabytes, a NAT table forgetting a long connection. The
		// retry budget exists for transfers that get nowhere, so this
		// attempt does not spend it: the count starts over, and the next
		// attempt resumes from the part file after a flat wait rather than
		// a backoff. A budget of MaxRetries is then MaxRetries attempts *in
		// a row* that moved nothing, which is what "going nowhere" means.
		//
		// This cannot cycle forever on a finite file: every attempt that
		// takes this path left more on disk than it found. A host that
		// serves a few bytes per connection makes for a slow download, not
		// an endless one, and the cancel is always there.
		if moved {
			wait := m.timings.progressRetry
			note := fmt.Sprintf("connection dropped — resuming in %s", wait.Round(time.Second))
			// -1, so the loop's increment makes the next attempt a first.
			if attempt, err = m.retryUnspent(ctx, it, -1, wait, note,
				"connection dropped after progress; resuming", "item", it.ID, "name", name,
				"gained", after-before, "wait", wait, "err", err); err != nil {
				return err
			}
			continue
		}

		// A timed-out connection has nothing worth holding a worker for.
		// Resume on a later queue turn, preserving the ordinary retry budget.
		if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() && httpx.RouteID(ctx) == "" {
			return &transferTimeoutError{err: err, attempt: attempt}
		}
		if err := m.retryAnnounced(ctx, attempt, err, func(wait time.Duration) {
			m.log.Info("retrying download", "item", it.ID, "name", name, "attempt", attempt+1, "wait", wait, "err", err)
		}); err != nil {
			return err
		}
		// Signed links expire; mint a fresh one before trying again.
		if err := m.resolveTarget(ctx, it); err != nil {
			return err
		}
	}
	return m.finishTransfer(ctx, it, files, dir, rel, part, name, isPlaylist)
}

// retryUnspent logs msg with args, then waits out wait under note and
// refreshes the item's link before the next attempt: a wait that does not
// spend the retry budget. It returns next, the attempt counter the loop
// carries on from (its own increment still applies).
func (m *Manager) retryUnspent(ctx context.Context, it *Item, next int, wait time.Duration,
	note, msg string, args ...any) (int, error) {
	m.log.Info(msg, args...)
	if err := m.waitThenRefresh(ctx, it, note, wait); err != nil {
		return 0, err
	}
	return next, nil
}

// finishTransfer puts a whole part file in place under name in dir: joined
// with its audio and subtitles first where it is a playlist that has them,
// recognised as a copy already on disk, or else reserved a name, renamed
// and remuxed.
func (m *Manager) finishTransfer(ctx context.Context, it *Item, files transferFiles,
	dir, rel, part, name string, isPlaylist bool) error {
	// A video whose audio came apart from it is joined to it first, and the
	// joined file is what is finished. The parts it was made of go only once
	// it is in place, so a join that fails leaves them for a retry to join
	// again without fetching anything.
	m.mu.Lock()
	tracks := playlistTracksLocked(it, part)
	subtitles := it.subtitleFiles
	m.mu.Unlock()
	finished := part
	if isPlaylist && (len(tracks) > 1 || len(subtitles) > 0) {
		joined, err := m.joinTracks(ctx, it, tracks, subtitles, files)
		if err != nil && len(subtitles) > 0 && ctx.Err() == nil {
			// Subtitles are a bonus to the video: a join they make fail is
			// made again without them, or not at all where they were all
			// it was for.
			m.log.Info("joining the subtitles failed; going on without them", "item", it.ID, "err", err)
			joined, err = "", nil
			if len(tracks) > 1 {
				joined, err = m.joinTracks(ctx, it, tracks, nil, files)
			}
		}
		if err != nil {
			return err
		}
		if joined != "" {
			finished = joined
			if ext := filepath.Ext(name); !strings.EqualFold(ext, ".mp4") {
				name = strings.TrimSuffix(name, ext) + ".mp4"
			}
		}
	}
	// Cleared here rather than inside each transfer path, so the resume
	// sidecar is also removed when an attempt ends early — a 416 for a part
	// file that is already whole, or a restored table with nothing left.
	clearParts := func() {
		clearTransferState(part, files)
		for _, s := range subtitles {
			_ = files.remove(s.path)
		}
		for _, t := range tracks {
			if t.part == "" {
				continue
			}
			if t.part != finished {
				_ = files.remove(t.part)
			}
			clearPlaylistState(t.part, files)
		}
	}

	// A file whose length was unknown until it arrived, with no size in the
	// listing and no Content-Length, could not be checked against the
	// destination before it was fetched. Now that it is whole, an identical
	// file already under its name is this one, saved before, and reserving
	// another name would keep it twice.
	if existing, ok := identicalOnDisk(dir, name, finished, files); ok {
		_ = files.remove(finished)
		clearParts()
		m.markSkipped(it, rel, existing, 0)
		return nil
	}
	dest, err := files.reserve(dir, name)
	if err != nil {
		return err
	}
	if err := files.rename(finished, dest); err != nil {
		_ = files.remove(dest)
		return fmt.Errorf("finalise %s: %w", name, err)
	}
	clearParts()
	// Any transport stream is worth rewrapping, however it arrived.
	dest = m.remuxToMP4(ctx, dest)
	m.setPath(it, filepath.Join(rel, filepath.Base(dest)))
	return nil
}

// transferOnce runs one attempt: a single request that discovers the file,
// then either a multi-connection transfer when the length is known and the
// server honours ranges, or a plain sequential stream when it is not.
//
// It returns the filename to save under, which the server may refine via
// Content-Disposition.
func (m *Manager) transferOnce(ctx context.Context, it *Item, part, name string, files transferFiles) (string, error) {
	m.mu.Lock()
	rawURL := it.URL
	rel := it.Dir
	headers := maps.Clone(it.Headers)
	payload := it.cipher
	fixedName := it.fixedName
	maxStreams := m.streams
	// A host that asks to be approached gently only ever lowers the
	// ceiling; it can never raise it above what the user configured.
	if it.pace != nil && it.pace.Streams > 0 {
		maxStreams = min(maxStreams, it.pace.Streams)
	}
	// Where the host's limit is per link and per address, each extra stream
	// is on a route of its own (multiroute.go), so the ceiling is the
	// configured one again, and none is ever a second on this route.
	routeSource := m.routeSourceLocked(it)
	var group string
	if routeSource != nil {
		maxStreams, group = m.streams, it.pace.Group
	}
	// A job's own limit replaces its host's, beneath the queue's.
	if limit := m.jobStreamsLocked(it); limit > 0 {
		maxStreams = min(m.streams, limit)
	}
	m.mu.Unlock()

	if rawURL == "" {
		return "", errors.New("no download URL")
	}

	// Where to resume from. For a segmented part file the sidecar is
	// authoritative; a part file without one is a plain sequential
	// remnant, whose length is exactly what it holds.
	state, offset := resumeTransfer(part, files)
	var (
		rangeEnd   int64 = -1
		validator  string
		primaryIdx int
	)
	if state != nil {
		primaryIdx = -1
		for i, seg := range state.Segments {
			if seg.Pos < seg.End {
				primaryIdx, offset, rangeEnd = i, seg.Pos, seg.End
				break
			}
		}
		if primaryIdx < 0 {
			// Every segment already finished: the previous run had the whole
			// file. Credit the byte counter, or a completed item would report
			// 0 of its known size.
			m.setProgress(it, state.Size)
			return name, nil
		}
		validator = state.Validator
	}

	// A watchdog aborts this attempt alone if every connection goes silent;
	// the caller's context still means the user cancelled.
	attemptCtx, abort := context.WithCancel(ctx)
	defer abort()
	var stalled atomic.Bool

	// Always ask for a range, even from byte zero. The reply is how we
	// learn whether this server supports ranges at all: 206 means the
	// transfer can be split later, 200 means it cannot. A multi-route
	// transfer asks for one range at a time, this first one included
	// (multiroute.go); a range past the end is served up to the end.
	askEnd, routeRange := rangeEnd, m.timings.routeRange
	if routeSource != nil && (askEnd <= 0 || askEnd-offset > routeRange) {
		askEnd = offset + routeRange
	}
	req, err := m.rangedRequest(attemptCtx, rawURL, headers, offset, askEnd, validator)
	if err != nil {
		return "", err
	}

	resp, err := m.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		// The server ignored the range, or If-Range did not match. Either
		// way what is on disk is unusable: start over.
		offset, state, validator = 0, nil, ""
	case http.StatusPartialContent:
		known := int64(-1)
		if state != nil {
			known = state.Size
		}
		if err := validatePartial(resp, offset, askEnd, known); err != nil {
			return "", err
		}
	case http.StatusRequestedRangeNotSatisfiable:
		// A refusal is only proof of completion when the server states the
		// exact length of a contiguous part. A segmented file can have holes.
		cr, valid := parseContentRange(resp.Header.Get(httpx.HeaderContentRange))
		if state == nil && offset > 0 && valid && cr.first == -1 && cr.total == offset {
			m.setProgress(it, offset)
			return name, nil
		}
		return "", httpx.NewStatusError(resp)
	default:
		return "", httpx.NewStatusError(resp)
	}

	if err := rejectWebPage(resp, name); err != nil {
		return "", err
	}
	// The host's own dead end, which no general rule catches — see
	// extractor.File.Reject. Checked against the URL redirects landed on,
	// since that is usually what gives it away.
	if err := m.rejectByHost(it, resp); err != nil {
		return "", err
	}

	// Past every refusal this response could have been: the host is serving
	// the file. That is what a later 503 from it is measured against, and
	// it is keyed on the URL this attempt was admitted under rather than on
	// whatever a redirect landed on — the queue, the evidence and the cap
	// have to name the same machine or the throttle can never fire.
	m.hostGate.serving(hostOf(rawURL))
	m.mu.Lock()
	it.routeResumable = resp.StatusCode == http.StatusPartialContent
	m.mu.Unlock()
	if resp.StatusCode != http.StatusPartialContent {
		routeSource = nil // the whole file, which nothing can split
	}

	total := totalSize(resp, offset)
	if state != nil && total <= 0 {
		total = state.Size
	}
	if disp := resp.Header.Get(httpx.HeaderContentDisposition); disp != "" && !fixedName {
		if fromServer := filenameFromDisposition(disp); fromServer != "" {
			name = chooseName(name, SafeName(fromServer))
		}
	}
	if v := cmp.Or(resp.Header.Get(httpx.HeaderETag), resp.Header.Get(httpx.HeaderLastModified)); v != "" {
		validator = v
	}

	if total > 0 {
		m.mu.Lock()
		it.Size = total
		it.SizeApprox = false
		m.mu.Unlock()

		// The length is authoritative now, and the server may just have
		// corrected the name too. If that file is already sitting in the
		// destination, this transfer has nothing to do — the only check
		// that works for hosts whose listings carry no size at all, or
		// only a rounded one. Checked before the part file is opened, so
		// skipping leaves nothing behind.
		if offset == 0 && m.alreadyOnDisk(it, filepath.Dir(part), rel, name, total, files) {
			return name, errAlreadyComplete
		}
	}

	// O_APPEND is deliberately absent: segments write at explicit offsets.
	flags := os.O_CREATE | os.O_WRONLY
	if offset == 0 && state == nil {
		flags |= os.O_TRUNC
	}
	f, err := files.open(part, flags, 0o644)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", filepath.Base(part), err)
	}
	defer f.Close()
	if flags&os.O_TRUNC != 0 {
		clearTransferState(part, files)
	}

	// A host that serves ciphertext decrypts on the way in, so the part
	// file holds plaintext and everything downstream — resume, the segment
	// sidecar, the finished length — keeps meaning what it says.
	dst, err := writerFor(f, payload)
	if err != nil {
		return "", err
	}

	go watchForStall(attemptCtx, it.downloaded.Load, abort, &stalled, m.stallTimeout(), m.throttle.isPaused)

	// Without a known length there is nothing to divide up.
	if total <= 0 {
		if err := m.streamSequential(attemptCtx, it, dst, resp.Body, offset); err != nil {
			return "", annotateTransfer(name, err, &stalled, m.stallTimeout())
		}
		if resp.StatusCode == http.StatusPartialContent {
			// An unknown total cannot be inferred from the length of one
			// partial response. Keep the bytes and ask for the next range.
			return "", io.ErrUnexpectedEOF
		}
		return name, closeFile(f, name)
	}

	table := newSegmentTable(total, offset)
	if state != nil && state.Size == total {
		table = restoreSegmentTable(total, state.Segments)
	} else {
		primaryIdx = 0
	}
	segs := table.snapshot()
	if primaryIdx >= len(segs) {
		primaryIdx = 0
	}

	m.setProgress(it, table.written())
	if routeSource != nil {
		table.request(segs[primaryIdx], askEnd-offset) // what the response above was asked for
	}

	transfer := &segmentedTransfer{
		manager:    m,
		item:       it,
		file:       dst,
		files:      files,
		table:      table,
		part:       part,
		name:       name,
		validator:  validator,
		maxStreams: streamsFor(maxStreams, total, resp),
		slowBelow:  m.cfg.SlowSpeed,

		routeSource: routeSource,
		group:       group,
	}
	// Establish the sparse-file checkpoint before any range can write. A
	// sparse file without a sidecar looks like a contiguous sequential part
	// on the next run, which could falsely finish with unwritten holes.
	if err := transfer.saveState(); err != nil {
		return "", fmt.Errorf("prepare resume state: %w", err)
	}

	if err := transfer.run(attemptCtx, segs[primaryIdx], resp.Body); err != nil {
		return "", annotateTransfer(name, err, &stalled, m.stallTimeout())
	}
	if err := closeFile(f, name); err != nil {
		return "", err
	}
	return name, nil
}

// streamSequential copies a whole response body onto the end of the file,
// for servers that never told us how long it is.
//
// Buffered like the segmented path, and for the same reason. There is no
// sidecar to keep honest here — a sequential transfer resumes from the
// file's own length — so a dropped connection simply loses whatever the
// buffer was holding, and the next attempt asks for it again.
func (m *Manager) streamSequential(ctx context.Context, it *Item, dst io.WriterAt, body io.Reader, offset int64) (err error) {
	m.setProgress(it, offset)

	out := newBufferedWriterAt(dst, nil)
	defer func() {
		if cerr := out.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("flush: %w", cerr)
		}
	}()

	writer := &offsetWriter{dst: out, at: offset}
	buf, release := borrowChunk()
	defer release()
	_, err = io.CopyBuffer(&progressWriter{item: it, w: writer}, m.throttled(ctx, it.limiter, body), buf)
	return err
}

// onDisk reports how far the part file has got, as the next attempt will
// find it: the segment sidecar's tally where there is one, the playlist
// checkpoints' where the file is a playlist (its own, and each audio
// track's), and otherwise the file's own length. Read before an attempt and
// compared with the position afterwards, it is what separates an attempt
// that got the file further from one that merely received bytes — a server
// that restarts from zero on every request does the second without the
// first, and a retry judged by bytes alone would chase it forever.
func (m *Manager) onDisk(it *Item, part string, files transferFiles) int64 {
	m.mu.Lock()
	tracks := playlistTracksLocked(it, part)
	m.mu.Unlock()
	if len(tracks[0].segments) > 0 {
		var held int64
		for _, t := range tracks {
			if t.part == "" {
				continue
			}
			if st := t.state(files); st != nil {
				held += st.Bytes
			}
		}
		return held
	}
	st, offset := resumeTransfer(part, files)
	if st != nil {
		var held int64
		for _, seg := range st.Segments {
			held += seg.Pos - seg.Start
		}
		return held
	}
	return offset
}

// setProgress resets the byte counter and the rate-sampling baseline.
func (m *Manager) setProgress(it *Item, done int64) {
	m.mu.Lock()
	it.downloaded.Store(done)
	it.lastBytes = done
	it.lastSample = time.Now()
	m.mu.Unlock()
}

// streamsFor caps the connection count for one file. Anything the server
// will not let us range over, or that is too small to be worth dividing,
// gets a single connection.
func streamsFor(configured int, total int64, resp *http.Response) int {
	if configured < 1 {
		return 1
	}
	if total < config.MinSplitFileSize {
		return 1
	}
	if resp.StatusCode != http.StatusPartialContent {
		return 1 // the server ignored our range, so it will ignore the rest
	}
	if strings.EqualFold(resp.Header.Get(httpx.HeaderAcceptRanges), "none") {
		return 1
	}
	return configured
}

// offsetWriter appends at a tracked offset, so the sequential path can share
// a file handle opened for positional writes.
type offsetWriter struct {
	dst io.WriterAt
	at  int64
}

func (w *offsetWriter) Write(p []byte) (int, error) {
	n, err := w.dst.WriteAt(p, w.at)
	w.at += int64(n)
	return n, err
}

// stalledError reports an attempt the stall watchdog aborted: the byte
// counter sat still for the whole timeout. It is a type rather than a
// message because a stall is handled unlike any other failure — the item is
// sent to the back of the queue instead of burning retries in place against
// a host that has stopped serving. See Manager.deferStalledLocked.
type stalledError struct {
	name  string
	after time.Duration
	// moved records that bytes landed before the counter stopped, which
	// makes the stall a connection's failure rather than the transfer's:
	// deferStalledLocked then starts its count over instead of spending it.
	moved bool
}

func (e *stalledError) Error() string {
	return fmt.Sprintf("transfer %s stalled: no data for %s", e.name, e.after)
}

// annotateTransfer turns a failed transfer into a reportable error, naming a
// stall as such rather than as the cancellation it manifests as.
func annotateTransfer(name string, err error, stalled *atomic.Bool, after time.Duration) error {
	if stalled.Load() {
		// Deliberately not wrapping: the underlying error is the context
		// cancellation the watchdog raised, and reporting that as the
		// cause would make a stall look like the user cancelling.
		return &stalledError{name: name, after: after}
	}
	return fmt.Errorf("transfer %s: %w", name, err)
}

// stallTimeout is how long a transfer may sit still before its attempt is
// abandoned. Configured, because "not moving" means different things on a
// throttled host and on a dead connection.
func (m *Manager) stallTimeout() time.Duration {
	if m.cfg != nil && m.cfg.StallTimeout > 0 {
		return m.cfg.StallTimeout
	}
	return config.StallTimeout
}

// closeFile surfaces a deferred-write failure, which only shows up on close.
func closeFile(f *os.File, name string) error {
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// watchForStall aborts the attempt when the sampled byte counter stops
// moving for StallTimeout. It exits as soon as the attempt context is done,
// so a completed transfer leaves nothing running.
//
// progress is whichever counter proves bytes are arriving: the item's own
// for an HTTP transfer, and a fetched-bytes counter for a playlist, whose
// item counter only advances when a whole part lands in order.
func watchForStall(ctx context.Context, progress func() int64, abort context.CancelFunc, stalled *atomic.Bool,
	timeout time.Duration, paused func() bool) {
	interval := max(time.Nanosecond, timeout/3)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	last := progress()
	var idle time.Duration

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// A paused transfer is idle on purpose; holding that against
			// it would abort exactly the transfers the user asked to keep.
			if paused != nil && paused() {
				idle = 0
				continue
			}
			current := progress()
			if current != last {
				last, idle = current, 0
				continue
			}
			if idle += interval; idle >= timeout {
				stalled.Store(true)
				abort()
				return
			}
		}
	}
}

// resolveTarget runs an item's lazy resolver, if it has one, and folds the
// result back into the item.
func (m *Manager) resolveTarget(ctx context.Context, it *Item) error {
	m.mu.Lock()
	resolve := it.resolve
	m.mu.Unlock()
	if resolve == nil {
		return nil
	}

	ctx = extractor.WithResolveNote(ctx, func(text string) { m.note(it, text) })
	defer m.note(it, "")
	var target *extractor.Target
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		m.note(it, "")
		var err error
		target, err = resolve(ctx)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err == nil {
			break
		}
		// A resolver's HTTP requests have already exhausted their own
		// retries. Give the whole resolution a bounded chance to recover,
		// including when refreshing a link before resuming a partial file.
		// Leased routes and opted-in proxy recovery own their retries.
		if httpx.RouteID(ctx) != "" || !retryableResolve(err) {
			return err
		}
		if m.cfg == nil || attempt >= m.cfg.MaxRetries || m.proxyRecovers(it) {
			return err
		}
		wait := transferRetryDelay(attempt)
		m.note(it, fmt.Sprintf("could not obtain download link — retrying in %s (%d of %d)",
			wait.Round(time.Second), attempt+1, m.cfg.MaxRetries))
		m.log.Info("retrying download link", "item", it.ID, "attempt", attempt+1, "wait", wait, "err", err)
		if err := util.SleepCtx(ctx, wait); err != nil {
			return err
		}
	}
	if target == nil || target.URL == "" {
		return errors.New("resolver returned no download URL")
	}

	m.mu.Lock()
	it.URL, it.discard = target.URL, target.Discard
	if len(target.Headers) > 0 {
		it.Headers = target.Headers
	}
	if target.Name != "" && !it.fixedName {
		// A resolver names the file after a title, as an extractor does.
		it.Name = util.TitleName(util.Unescape(target.Name))
	}
	if target.Size > 0 {
		it.Size = target.Size
	}
	// A playlist read again: its segments and key were signed with the
	// rest, and the stale ones would fail where these will not.
	// Its audio and subtitles are read with it, and a reading that has
	// none clears what an earlier one had.
	if len(target.Segments) > 0 {
		it.Segments = target.Segments
		it.SegmentKey = target.SegmentKey
		it.Audio = target.Audio
		it.Subtitles = target.Subtitles
	}
	m.mu.Unlock()
	return nil
}

// retryableResolve admits only temporary failures: parser errors and a
// host's refusal are final, while queue waits and route recovery belong to
// their callers. retryableTransfer is deliberately broader for body I/O.
func retryableResolve(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || isErr[*extractor.WaitError](err) ||
		isErr[*extractor.RefusedError](err) || isErr[*httpx.RouteError](err) || isErr[*httpx.ChallengeError](err) {
		return false
	}
	if isErr[*httpx.StatusError](err) {
		return httpx.HasStatus(err, http.StatusRequestTimeout, http.StatusTooManyRequests,
			http.StatusInternalServerError, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout)
	}
	return transientRouteFailure(err) || errors.Is(err, io.EOF)
}

// proxyRecovers reports that a failure of the item on the normal connection
// is for the proxy pool to recover from: the item opted in
// (File.ProxyFallback), and a pool is open and enabled.
func (m *Manager) proxyRecovers(it *Item) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return it.proxyFallback && m.proxyEnabled && m.proxies != nil
}

// note records a short, transient explanation of what an item is waiting
// for, so a download that is deliberately pausing does not look stalled.
func (m *Manager) note(it *Item, text string) {
	m.mu.Lock()
	it.Note = text
	m.mu.Unlock()
	m.markDirty()
}

// setPath records where the finished file landed, relative to the root.
func (m *Manager) setPath(it *Item, rel string) {
	m.mu.Lock()
	it.Path = filepath.ToSlash(rel)
	m.mu.Unlock()
}

// progressWriter counts bytes on their way to disk.
type progressWriter struct {
	item *Item
	w    io.Writer
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if n > 0 {
		p.item.downloaded.Add(int64(n))
	}
	return n, err
}

// totalSize works out the full length of the resource from the response.
func totalSize(resp *http.Response, offset int64) int64 {
	if resp.StatusCode == http.StatusPartialContent {
		cr := resp.Header.Get(httpx.HeaderContentRange)
		if total, ok := parseContentRangeTotal(cr); ok {
			return total
		}
		return -1
	}
	if resp.ContentLength >= 0 {
		return offset + resp.ContentLength
	}
	return -1
}

// filenameFromDisposition extracts the filename, preferring the RFC 5987
// encoded form that Go's mime parser folds into "filename" for us.
func filenameFromDisposition(v string) string { return util.DispositionName(v) }

// chooseName keeps the extractor's name unless the server's is strictly
// more informative — that is, it carries an extension and ours does not.
func chooseName(current, fromServer string) string {
	switch {
	case fromServer == "":
		return current
	case current == "" || current == "download":
		return fromServer
	case filepath.Ext(current) == "" && filepath.Ext(fromServer) != "":
		return fromServer
	default:
		return current
	}
}

// busyHostError means a request for file bytes was answered with a web page.
//
// For a host that hands out several storage servers, or signs a link per
// visit, that is transient and asking again lands somewhere else. For a URL
// with nothing to re-resolve it usually means the opposite — the URL is a
// web page, and no extractor recognised the site — so the two are worded
// apart once the retries have been spent.
type busyHostError struct{ url string }

func (e *busyHostError) Error() string {
	return fmt.Sprintf("%s: the host returned a web page instead of the file "+
		"(its storage server is busy, or the link has expired)", e.url)
}

// busyNote says what an item is waiting for, in the terms of what was
// actually observed. A host with a resolver may really be busy, because the
// next attempt asks a freshly signed link or another mirror — "busy" is a
// fair reading of a page where a file was expected. An item without one asks
// the identical URL the identical way, so calling that a busy host is a guess
// dressed as a diagnosis; the page is the only fact in evidence, and the
// attempts are capped, so the note reports both and lets the count show that
// this ends.
func busyNote(rotates bool, wait time.Duration, attempt int) string {
	if rotates {
		return fmt.Sprintf("host busy — retrying in %s (attempt %d)",
			wait.Round(time.Second), attempt)
	}
	return fmt.Sprintf("got a web page, not a file — retrying in %s (attempt %d of %d)",
		wait.Round(time.Second), attempt, config.BusyRetryLimit)
}

// pageNotAFile explains the same answer for a URL that cannot be resolved
// again, where repeating the request can only produce the same page.
func pageNotAFile(err *busyHostError) error {
	return fmt.Errorf("%s: this URL serves a web page, not a file — no extractor here "+
		"recognises the site, so there is nothing to read the media location out of",
		err.url)
}

// rejectWebPage catches a host answering a file request with a web page.
//
// Gofile does exactly this when the storage server holding a file is busy:
// the download link 302s back to its own web page, and because redirects are
// followed that arrives as a few kilobytes of HTML with a 200. Written to
// disk unchallenged it would replace a multi-gigabyte video with the page
// shell — and, since Content-Length matches what was written, be recorded as
// a complete download.
func rejectWebPage(resp *http.Response, name string) error {
	// A ranged answer is the real thing; only a plain 200 is suspect.
	if resp.StatusCode == http.StatusPartialContent {
		return nil
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get(httpx.HeaderContentType))
	if mediaType != "text/html" && mediaType != "application/xhtml+xml" {
		return nil
	}
	// Unless a web page is genuinely what was asked for.
	switch strings.ToLower(filepath.Ext(name)) {
	case ".html", ".htm", ".xhtml":
		return nil
	}
	return &busyHostError{url: resp.Request.URL.Redacted()}
}

// errDeadResource marks a rejection by the extractor's own Reject: the host
// answered with something that is not the file and never will be.
var errDeadResource = errors.New("the host says this file is gone")

// rejectByHost applies the extractor's own response guard, if it set one.
func (m *Manager) rejectByHost(it *Item, resp *http.Response) error {
	m.mu.Lock()
	reject := it.reject
	m.mu.Unlock()
	if reject == nil {
		return nil
	}

	final := ""
	if resp.Request != nil && resp.Request.URL != nil {
		final = resp.Request.URL.String()
	}
	if err := reject(final, resp.Header); err != nil {
		return fmt.Errorf("%w: %w", errDeadResource, err)
	}
	return nil
}

// overloadedHost reports whether a host answered that it is temporarily
// unable to serve the request.
//
// 503 alone, and deliberately so. It is the one status that *means* this —
// the server saying it is overloaded or down for maintenance and that the
// condition is temporary — whereas the other fives are a server that broke
// while trying (500) or a gateway that could not reach what it fronts (502,
// 504). Those are worth repeating, which the ordinary retry budget already
// does; they are not evidence that the host is being asked for too much,
// and throttling a host on them would slow downloads over a proxy hiccup.
func overloadedHost(err error) (*httpx.StatusError, bool) {
	se, ok := errors.AsType[*httpx.StatusError](err)
	if !ok || se.Code != http.StatusServiceUnavailable {
		return nil, false
	}
	return se, true
}

// hostQueuedError reports that a host is already giving out every slot it
// has, so this item's turn has not come.
//
// It is not a failure and is never reported as one: runItem puts the item
// back in the queue, where the dispatcher passes over it until the host has
// room. A type rather than a message because that handling is what makes
// the difference between a queue held up by one struggling host and a queue
// that carries on everywhere else.
type hostQueuedError struct {
	host  string
	limit int
	// wait is how long the host is to be left alone, and turn which of its
	// allowed turns this item has just spent. Both are zero for an item
	// that was simply not at the front of the queue.
	wait time.Duration
	turn int
}

func (e *hostQueuedError) Error() string {
	if e.limit > 0 {
		return fmt.Sprintf("%s is taking %s at a time", e.host, plural(e.limit, "download"))
	}
	return fmt.Sprintf("%s is not taking downloads just now", e.host)
}

// waitingNote says what an item is waiting for, in one wording for every
// item that is waiting.
//
// An item that has just been refused and one that has simply not reached the
// front of the queue are the same thing to a reader: both are waiting for a
// turn at a host that is taking fewer downloads than the queue would give
// it. The refusal count and the countdown behind them are bookkeeping — how
// much patience is left, and when the host may be asked again — and putting
// those in the row only invited the question of what they meant. If the
// patience does run out the item fails and says so, which is the point at
// which the count is worth anything.
func waitingNote(host string, limit int) string {
	if limit > 0 {
		return fmt.Sprintf("waiting for a slot at %s, which is taking %s at a time",
			host, plural(limit, "download"))
	}
	// A host that has served nothing has no cap to name: it is not taking
	// downloads at all rather than taking few.
	return fmt.Sprintf("waiting for %s, which is not taking downloads just now", host)
}

// hostLabel names the host that refused. The item's own URL is where the
// link resolved to and so is the machine that answered; the URL carried by
// the refusal itself stands in when there is no item URL to read, which is
// the case for a host that refused before anything was resolved.
func hostLabel(itemHost string, se *httpx.StatusError) string {
	if itemHost != "" {
		return itemHost
	}
	if u, err := url.Parse(se.URL); err == nil && u.Host != "" {
		return u.Hostname()
	}
	return "the host"
}

// plural renders a count with its noun, so a note reads "1 download" rather
// than "1 downloads".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// addressRefusedError is a link refused because another address was using
// it, after the resolver has dropped it: a client error, but one the next
// attempt does not meet, since it has a new link.
type addressRefusedError struct{ err error }

func (e *addressRefusedError) Error() string { return e.err.Error() }
func (e *addressRefusedError) Unwrap() error { return e.err }

// refusedForAddress reports the storage host's answer to a link bound to an
// address other than the one using it, which is 409 Conflict. Only links
// whose resolver says they are so bound (Target.Discard) are read this way.
func refusedForAddress(err error) bool {
	return httpx.HasStatus(err, http.StatusConflict)
}

// discarder is the item's current link's Discard, if it has one.
func (m *Manager) discarder(it *Item) func() {
	m.mu.Lock()
	defer m.mu.Unlock()
	return it.discard
}

// isErr reports whether err's chain holds an error of type T, for the many
// classifiers here that ask only what kind of failure it was.
func isErr[T error](err error) bool {
	_, ok := errors.AsType[T](err)
	return ok
}

// retryableTransfer reports whether a failed pass is worth repeating. A
// definitive client error (404, 403, ...) is not.
func retryableTransfer(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if isErr[*addressRefusedError](err) {
		return true
	}
	// The host said the resource is gone, or answers a range with the whole
	// file. Asking again gets the same answer.
	if errors.Is(err, errDeadResource) || errors.Is(err, errRangeIgnored) {
		return false
	}
	if isErr[*busyHostError](err) {
		return true
	}
	if se, ok := errors.AsType[*httpx.StatusError](err); ok {
		switch se.Code {
		case http.StatusRequestTimeout, http.StatusTooManyRequests:
			return true
		}
		return se.Code < 400 || se.Code >= 500
	}
	// I/O and connection failures mid-body: worth resuming.
	return true
}

// transferRetryDelay backs off between whole-transfer retries, which are
// costlier than a single request and so start from a longer base.
func transferRetryDelay(attempt int) time.Duration {
	return util.Backoff(attempt, config.TransferRetryBase, config.TransferRetryMax)
}

// rangedRequest builds the request for a file's bytes from first up to end,
// exclusive, or to the end of the file where end is not positive. It carries
// the item's headers and the validator the bytes on disk were fetched under,
// if any, as If-Range. It asks for the raw bytes: a transparently
// compressed body would make the progress total disagree with what lands on
// disk.
func (m *Manager) rangedRequest(ctx context.Context, rawURL string, headers httpx.Header, first, end int64, validator string) (*http.Request, error) {
	req, err := m.client.NewRequest(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	headers.Apply(req)
	req.Header.Set(httpx.HeaderAccept, httpx.AcceptAny)
	req.Header.Set(httpx.HeaderAcceptEncoding, httpx.EncodingIdentity)
	span := "bytes=" + strconv.FormatInt(first, 10) + "-"
	if end > 0 {
		span += strconv.FormatInt(end-1, 10)
	}
	req.Header.Set(httpx.HeaderRange, span)
	if validator != "" {
		req.Header.Set(httpx.HeaderIfRange, validator)
	}
	return req, nil
}

// retryAfter waits out the backoff before another attempt at a failed
// transfer. It returns nil when it is time to try again, and otherwise what
// ends the transfer: err itself, once it is not worth retrying or the retry
// budget is spent, or the context's error if that ends first.
func (m *Manager) retryAfter(ctx context.Context, attempt int, err error) error {
	return m.retryAnnounced(ctx, attempt, err, nil)
}

// retryAnnounced is retryAfter that first tells announce the wait, once the
// retry is decided and before it is waited out: a log that a retry is coming
// is written when it is, not only once the backoff has passed, and a
// transfer cancelled during the wait has still said so.
func (m *Manager) retryAnnounced(ctx context.Context, attempt int, err error, announce func(wait time.Duration)) error {
	if attempt >= m.cfg.MaxRetries || !retryableTransfer(err) {
		return err
	}
	wait := transferRetryDelay(attempt)
	if announce != nil {
		announce(wait)
	}
	return util.SleepCtx(ctx, wait)
}

// waitThenRefresh waits out a pause in a transfer that is not a failure,
// under a note saying why, then clears the note and resolves the item
// again: a signed link may have expired meanwhile, and a host with several
// servers may hand out another.
func (m *Manager) waitThenRefresh(ctx context.Context, it *Item, note string, wait time.Duration) error {
	m.note(it, note)
	if err := util.SleepCtx(ctx, wait); err != nil {
		return err
	}
	m.note(it, "")
	return m.resolveTarget(ctx, it)
}

// refusedByHost is the host's own reading of a refused transfer
// (extractor.File.Refused), or nil where it has none. ctx is the request's,
// which names the route the refusal came through.
func (m *Manager) refusedByHost(ctx context.Context, it *Item, err error) error {
	m.mu.Lock()
	refused := it.refused
	m.mu.Unlock()
	se, ok := errors.AsType[*httpx.StatusError](err)
	if refused == nil || !ok {
		return nil
	}
	return refused(ctx, se.Code, se.Header)
}

// errAlreadyComplete reports that the destination already holds this exact
// file, so the transfer stopped before moving any bytes.
var errAlreadyComplete = errors.New("already downloaded")

// alreadyOnDisk reports whether name is already in the destination at
// exactly this length, and if so marks the item finished against it.
//
// Length is the whole test. Comparing contents would mean reading the file
// the transfer is trying to avoid reading, and every host worth skipping
// for serves the same bytes under the same name at the same length.
func (m *Manager) alreadyOnDisk(it *Item, dir, rel, name string, size int64, files transferFiles) bool {
	if size <= 0 {
		return false
	}
	found, ok := onDiskAs(dir, name, size, files)
	if !ok {
		return false
	}
	m.markSkipped(it, rel, found, size)
	return true
}

// markSkipped records that it is already in the destination as rel/name,
// so nothing was transferred, and at size bytes where size is above zero.
func (m *Manager) markSkipped(it *Item, rel, name string, size int64) {
	if size > 0 {
		it.downloaded.Store(size)
	}
	m.mu.Lock()
	if size > 0 {
		it.Size = size
		it.SizeApprox = false
	}
	it.Skipped = true
	m.mu.Unlock()
	m.setPath(it, filepath.Join(rel, name))
}

// identicalOnDisk finds a file already in dir, under name or one of the
// numbered names beside it, that holds exactly the bytes of the finished
// part file. Sizes are compared first, so the contents are read only for a
// file of the same length.
func identicalOnDisk(dir, name, part string, files transferFiles) (string, bool) {
	info, err := files.stat(part)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	same := func(entry string) bool {
		path := filepath.Join(dir, entry)
		if path == filepath.Clean(part) {
			return false // the new file itself, already under a numbered name
		}
		fi, err := files.stat(path)
		return err == nil && fi.Mode().IsRegular() && fi.Size() == info.Size() &&
			sameContent(files, path, part)
	}
	return numberedSiblings(dir, name, files, same)
}

// sameContent reports whether two files hold the same bytes.
func sameContent(files transferFiles, a, b string) bool {
	fa, err := files.open(a, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer fa.Close()
	fb, err := files.open(b, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer fb.Close()
	bufA, releaseA := borrowChunk()
	defer releaseA()
	bufB, releaseB := borrowChunk()
	defer releaseB()
	for {
		na, errA := io.ReadFull(fa, bufA)
		nb, errB := io.ReadFull(fb, bufB)
		if na != nb || !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false
		}
		endA := errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF)
		endB := errors.Is(errB, io.EOF) || errors.Is(errB, io.ErrUnexpectedEOF)
		if endA || endB {
			return endA && endB
		}
		if errA != nil || errB != nil {
			return false
		}
	}
}

// onDiskAs finds the file of this length saved under name or under one of
// the numbered names reserved beside it — "clip (2).mp4" and on.
//
// The numbered names are the whole reason this is more than a Stat. An
// album can hold several different files that share one name, and the
// first run saves them as the name, (2) and (3). Checking only the plain
// name then matches one of them and never the others, so every later read
// of the job downloaded those again as (4), (5) and onwards — two more
// copies of the same files per restart, hundreds of them in all, each new
// enough to read as freshly downloaded.
func onDiskAs(dir, name string, size int64, files transferFiles) (string, bool) {
	return numberedSiblings(dir, name, files, func(entry string) bool {
		fi, err := files.stat(filepath.Join(dir, entry))
		return err == nil && fi.Mode().IsRegular() && fi.Size() == size
	})
}
