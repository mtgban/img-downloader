package mirror

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/mtgban/img-downloader/internal/web"
	"github.com/mtgban/simplecloud"
)

const (
	fetchRetries = 6
	// How often the crawl snapshots state, so an interrupted run resumes.
	// Each snapshot rewrites the whole document (about 40 MB at full scale),
	// so this trades writes against the work a kill can cost.
	stateSaveInterval = 2 * time.Minute
	requestInterval   = 100 * time.Millisecond
	// budget for persisting state/manifest after the run context is already done
	saveTimeout = 30 * time.Second
	// A backfill fetches for hours and only ever logs errors, so without this
	// a healthy run is indistinguishable from a hung one. Timed rather than
	// every N images because the per-image rate varies more than threefold
	// between a local run and a CI runner, so any count tuned for one is
	// either silent or deafening on the other.
	progressInterval = 30 * time.Second
	// A source host that is down, blocking us, or has moved its URL shape fails
	// everything, while a healthy one still 404s the odd image it never
	// published. Counting consecutive failures separates the two: any success
	// resets it, so scattered misses cannot accumulate however long the run
	// goes, and a host that breaks midway still trips despite the hours of
	// successes behind it, which a cumulative rate would drown out. A whole set
	// can have no images, so a streak of nothing but not-published answers
	// aborts only once the host fails to serve an image it had (stillServes).
	maxConsecutiveFailures = 50
	// The largest source image a fetch will read. Card scans and product
	// shots run to a few MB at most, so anything past this is not an image
	// worth storing, and reading it whole would only spend memory.
	maxImageBytes = 32 << 20
)

// ErrTooManyFailures aborts a run against a source that is failing every
// request, as opposed to one merely missing the occasional image.
var ErrTooManyFailures = errors.New("mirror: source failing persistently")

// isNotPublishedStatus reports whether a status means the host answered and
// has no image at this URL.
//
// 404 and 410 say so plainly. 403 is here because a bucket fronted without
// public ListBucket answers a key that is not there with AccessDenied rather
// than Not Found, which is how TCGplayer's CDN reports a product it holds no
// artwork for: 709917 is 403 while 635366, 693377 and 697969 beside it are
// 200, so the refusal is per object rather than of the host.
//
// A 403 that really is the host refusing us outright would be every request,
// not one in seven, and that trips the consecutive-failure breaker, which
// takes back the markers the streak wrote, since the host then refuses the
// image it served before too. So the ambiguity costs a run that aborts and
// reports why, rather than a corpus quietly retired.
func isNotPublishedStatus(status int) bool {
	switch status {
	case http.StatusNotFound, http.StatusGone, http.StatusForbidden:
		return true
	}
	return false
}

// notPublishedError is a source answering that it has no image at this URL.
// Permanent for that URL, unlike a transport error or a 5xx.
type notPublishedError struct{ status int }

func (e notPublishedError) Error() string { return fmt.Sprintf("HTTP %d", e.status) }

// undecodableError is a source answering with something that is not an image.
//
// It counts as not-published rather than as a failure, because that is what it
// is: TCGplayer answers a missing product image with a 70 byte "Not Found" page
// under HTTP 200 and a Content-Type of image/jpeg, so the status code says
// nothing and the body is the only honest part of the response. Retrying cannot
// turn that into an image.
//
// As a failure it would block its set's bundle: a key already in state keeps
// its old entry when the refetch fails, so the key stays in the set's digests
// and the rebuild asks for an object at a path that was never written.
type undecodableError struct{ err error }

func (e undecodableError) Error() string { return e.err.Error() }
func (e undecodableError) Unwrap() error { return e.err }

// isNotPublished reports whether the source has answered that it has no usable
// image at this URL, whether it said so with a status code or by serving
// something that is not an image.
func isNotPublished(err error) bool {
	var np notPublishedError
	if errors.As(err, &np) {
		return true
	}
	var ud undecodableError
	return errors.As(err, &ud)
}

// hostStat tracks one source host's failure streak for the circuit breaker.
// streak lists the keys marked not-published during the current streak, so a
// trip can take them back.
type hostStat struct {
	consecutive int
	streak      []string
}

type fetcher struct {
	bucket           simplecloud.ReadWriter
	base             string
	client           *http.Client
	limit            *Limiter
	backoff          func(int) time.Duration
	log              *log.Logger
	maxConsecutive   int
	maxBytes         int64
	progressInterval time.Duration
	saveInterval     time.Duration
	total            int

	mu    sync.Mutex
	state State
	// changes counts writes to state, so the saver can skip an unchanged one
	changes      int
	done         int
	failed       int
	missing      int
	hosts        map[string]*hostStat
	tripped      error
	lastProgress time.Time
	abort        context.CancelFunc
}

func newFetcher(bucket simplecloud.ReadWriter, base string, state State, logger *log.Logger) *fetcher {
	return &fetcher{
		bucket:           bucket,
		base:             base,
		client:           &http.Client{Timeout: 60 * time.Second},
		limit:            &Limiter{Interval: requestInterval},
		backoff:          Backoff,
		log:              logger,
		maxConsecutive:   maxConsecutiveFailures,
		maxBytes:         maxImageBytes,
		progressInterval: progressInterval,
		saveInterval:     stateSaveInterval,
		state:            state,
	}
}

// lastGood is the source URL of the newest image state holds from host, or
// empty when it holds none.
func (f *fetcher) lastGood(host string) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var best StateEntry
	for _, entry := range f.state {
		if entry.Missing || entry.FetchedAt <= best.FetchedAt {
			continue
		}
		u, err := url.Parse(entry.Source)
		if err == nil && u.Host == host {
			best = entry
		}
	}
	return best.Source
}

// stillServes reports whether host answers with an image for one it served
// before, which tells a set it has no images for from a host that is broken.
func (f *fetcher) stillServes(ctx context.Context, host string) bool {
	good := f.lastGood(host)
	if good == "" {
		return false
	}
	data, err := f.download(ctx, host, good)
	if err != nil {
		return false
	}
	_, err = ToWebP(data)
	return err == nil
}

// record accounts one attempt against host and trips the run when that host has
// failed maxConsecutive times without a success in between, unless it only ever
// said it has no image and stillServes one it had. A source reporting no image
// at a URL is recorded in state so later runs skip it. Reports whether the run
// has been aborted.
func (f *fetcher) record(ctx context.Context, host string, img Image, err error) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.hosts == nil {
		f.hosts = map[string]*hostStat{}
	}
	stat := f.hosts[host]
	if stat == nil {
		stat = &hostStat{}
		f.hosts[host] = stat
	}

	if err == nil {
		stat.consecutive, stat.streak = 0, nil
		return f.tripped != nil
	}
	stat.consecutive++
	if isNotPublished(err) {
		f.state[img.Key] = StateEntry{
			FetchedAt: time.Now().UTC().Format(time.RFC3339),
			Source:    img.URL,
			Missing:   true,
		}
		f.missing++
		f.changes++
		stat.streak = append(stat.streak, img.Key)
	} else {
		f.failed++
		// A failure that is not the source answering "no image here" is rare
		// and worth acting on, but the closing summary is only a count: one
		// image in three thousand failing leaves nothing to go on, and the
		// bundle it breaks names a set rather than an image. This is the only
		// place the key, the url and the cause all still exist together.
		//
		// Not-published is deliberately left to its count. There are hundreds
		// of those and they are the expected answer, not a fault.
		f.log.Printf("fetch %s failed: %v (%s)", img.Key, err, img.URL)
	}

	if f.tripped != nil {
		return true
	}
	if stat.consecutive < f.maxConsecutive {
		return false
	}
	if len(stat.streak) == stat.consecutive {
		// Only this host's queue touches stat, so it holds still unlocked.
		f.mu.Unlock()
		serves := f.stillServes(ctx, host)
		f.mu.Lock()
		if serves {
			f.log.Printf("%s has no image for %d in a row but still serves others, going on", host, stat.consecutive)
			stat.consecutive, stat.streak = 0, nil
			return f.tripped != nil
		}
	}
	// A host failing this consistently is broken, not authoritative about what
	// it publishes, so take back the markers this streak wrote. Otherwise an
	// outage would permanently retire every image it happened to answer for,
	// and a sealed URL never changes to trigger a retry.
	for _, key := range stat.streak {
		delete(f.state, key)
		f.missing--
	}
	f.changes++
	// cancelled while asking: the run is ending for a reason of its own
	if ctx.Err() != nil {
		return true
	}
	f.tripped = fmt.Errorf("%w: %s failed %d requests in a row",
		ErrTooManyFailures, host, stat.consecutive)
	f.log.Printf("aborting: %v", f.tripped)
	f.abort()
	return true
}

// FetchAll downloads keys from want, one goroutine per source host.
func FetchAll(ctx context.Context, bucket simplecloud.ReadWriter, base string, state State, want map[string]Image, keys []string, logger *log.Logger) (fetched, failed int, err error) {
	f := newFetcher(bucket, base, state, logger)
	return f.run(ctx, want, keys)
}

func (f *fetcher) run(ctx context.Context, want map[string]Image, keys []string) (int, int, error) {
	// a derived context so one host tripping the breaker stops every other queue
	runCtx, abort := context.WithCancel(ctx)
	defer abort()
	f.abort = abort
	f.total = len(keys)
	f.lastProgress = time.Now()

	queues := map[string][]string{}
	for _, key := range keys {
		img := want[key]
		u, err := url.Parse(img.URL)
		if err != nil {
			f.log.Printf("%s: bad image URL %q", key, img.URL)
			f.mu.Lock()
			f.failed++
			f.mu.Unlock()
			continue
		}
		queues[u.Host] = append(queues[u.Host], key)
	}

	// Snapshots run on their own goroutine, so a 40 MB upload never stalls
	// a host's queue.
	saverCtx, stopSaver := context.WithCancel(runCtx)
	saverDone := make(chan struct{})
	go func() {
		defer close(saverDone)
		f.saveEvery(saverCtx)
	}()

	var wg sync.WaitGroup
	for host, queue := range queues {
		wg.Go(func() {
			for _, key := range queue {
				// stop taking new work once the run is cancelled or aborted
				if runCtx.Err() != nil {
					return
				}
				err := f.fetchOne(runCtx, host, want[key])
				// a fetch losing a race with cancellation is not a real outcome
				if err != nil && runCtx.Err() != nil {
					return
				}
				if f.record(runCtx, host, want[key], err) {
					return
				}
			}
		})
	}
	wg.Wait()
	stopSaver()
	<-saverDone

	f.mu.Lock()
	done, failed, missing, tripped := f.done, f.failed, f.missing, f.tripped
	f.mu.Unlock()
	// markers count as progress, so persist when either moved
	if done > 0 || missing > 0 {
		if err := f.saveSnapshot(ctx); err != nil {
			return done, failed, err
		}
	}
	f.log.Printf("fetched %d images, %d not published at source, %d failures", done, missing, failed)
	// an interrupt outranks a trip: the operator's stop is the real reason the
	// run ended, and only the parent context can tell the two apart
	if ctx.Err() != nil {
		return done, failed, ctx.Err()
	}
	if tripped != nil {
		return done, failed, tripped
	}
	if failed > 0 {
		return done, failed, fmt.Errorf("%d fetches failed", failed)
	}
	return done, failed, nil
}

func (f *fetcher) fetchOne(ctx context.Context, host string, img Image) error {
	data, err := f.download(ctx, host, img.URL)
	if err != nil {
		return err
	}

	// Convert before hashing, because the digest has to describe what is in
	// the bucket rather than what the source served: it is what the bundle
	// hash is built from, so a digest of the source would leave a re-encoded
	// corpus claiming bundles that no longer match it.
	data, err = ToWebP(data)
	if err != nil {
		return undecodableError{err}
	}

	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])

	if err := writeObject(ctx, f.bucket, JoinPath(f.base, img.ObjectPath), data); err != nil {
		return err
	}

	entry := StateEntry{
		Digest:     digest,
		FetchedAt:  time.Now().UTC().Format(time.RFC3339),
		Source:     img.URL,
		ObjectPath: img.ObjectPath,
	}

	f.mu.Lock()
	f.state[img.Key] = entry
	f.done++
	f.changes++
	done, missing := f.done, f.missing
	now := time.Now()
	report := f.progressInterval > 0 && now.Sub(f.lastProgress) >= f.progressInterval
	if report {
		f.lastProgress = now
	}
	f.mu.Unlock()

	if report {
		f.logProgress(done, missing)
	}
	return nil
}

// logProgress reports how far along the crawl is, so a long run shows a pulse.
func (f *fetcher) logProgress(done, missing int) {
	if f.total <= 0 {
		return
	}
	f.log.Printf("fetched %d/%d (%d%%), %d not published at source",
		done, f.total, done*100/f.total, missing)
}

// download GETs the image with per host spacing and backoff on 429/5xx.
func (f *fetcher) download(ctx context.Context, host, srcURL string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		if err := sleepCtx(ctx, f.limit.Reserve(host, time.Now())); err != nil {
			return nil, err
		}

		req, err := web.NewRequest(ctx, srcURL)
		if err != nil {
			return nil, err
		}

		resp, err := f.client.Do(req)
		if err != nil {
			if attempt >= fetchRetries {
				return nil, err
			}
			if err := sleepCtx(ctx, f.backoff(attempt)); err != nil {
				return nil, err
			}
			continue
		}

		switch {
		case resp.StatusCode == http.StatusOK:
			data, err := io.ReadAll(io.LimitReader(resp.Body, f.maxBytes+1))
			resp.Body.Close()
			if err == nil && int64(len(data)) > f.maxBytes {
				return nil, fmt.Errorf("image larger than %d bytes", f.maxBytes)
			}
			return data, err
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			resp.Body.Close()
			if attempt >= fetchRetries {
				return nil, fmt.Errorf("giving up after %d attempts: HTTP %d", attempt+1, resp.StatusCode)
			}
			delay := max(f.backoff(attempt), retryAfter(resp.Header.Get("Retry-After"), time.Now()))
			if err := sleepCtx(ctx, delay); err != nil {
				return nil, err
			}
		default:
			resp.Body.Close()
			if isNotPublishedStatus(resp.StatusCode) {
				return nil, notPublishedError{resp.StatusCode}
			}
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
	}
}

// maxRetryAfter caps how long a Retry-After header can hold one host's queue.
const maxRetryAfter = 5 * time.Minute

// retryAfter reads a Retry-After value, which is either delay seconds or an
// HTTP date, as a wait from now capped at maxRetryAfter. A missing, malformed
// or past value is zero.
func retryAfter(value string, now time.Time) time.Duration {
	var d time.Duration
	if secs, err := strconv.Atoi(value); err == nil {
		d = time.Duration(secs) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		d = at.Sub(now)
	}
	return min(max(d, 0), maxRetryAfter)
}

// sleepCtx waits out d, or returns ctx.Err() early if ctx is cancelled first.
func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// saveEvery snapshots state every saveInterval until ctx is done, skipping
// an interval in which nothing changed.
func (f *fetcher) saveEvery(ctx context.Context) {
	ticker := time.NewTicker(f.saveInterval)
	defer ticker.Stop()
	saved := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		f.mu.Lock()
		changes := f.changes
		f.mu.Unlock()
		if changes == saved {
			continue
		}
		if err := f.saveSnapshot(ctx); err != nil {
			f.log.Println("state save failed:", err)
			continue
		}
		saved = changes
	}
}

// saveSnapshot copies state under the lock and uploads the copy. Callers
// never overlap: the saver goroutine has exited before run's final save.
func (f *fetcher) saveSnapshot(ctx context.Context) error {
	f.mu.Lock()
	snapshot := maps.Clone(f.state)
	f.mu.Unlock()

	// save survives a cancelled run so the crawl stays resumable
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	return SaveState(saveCtx, f.bucket, f.base, snapshot)
}
