package mirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/mtgban/simplecloud"
)

// A run killed partway through would otherwise lose every bundle it just
// built, and since the phase outlasts a CI job's timeout it would repeat that
// work forever without ever converging. Counted rather than timed: what this
// bounds is how many rebuilt sets a kill can cost.
const bundleSaveEvery = 20

// A first run rebuilds every set, reading each one's images back out of the
// bucket, which is hours of otherwise silent work. Every snapshot reports
// itself, and this fills the gaps between them: sets differ in size by orders
// of magnitude, so twenty promo sets pass in seconds while twenty large ones
// take minutes, and a purely counted cadence goes quiet exactly where the run
// is slowest and reassurance is worth most.
const bundleProgressInterval = 30 * time.Second

// Worker count is bounded by memory, not CPU: each worker's upload buffers
// its bundle, up to the B2 writer's chunk size.
const bundleWorkers = 8

// RebuildBundles rebuilds each set's zip, snapshotting the manifest as it goes
// so a killed run resumes rather than restarting. Failures are per set. Sets
// are rebuilt on a bounded worker pool; the snapshot cadence and the
// cancellation/failure handling apply to completions, so their order does not
// depend on which worker finishes which set first.
func RebuildBundles(ctx context.Context, bucket simplecloud.ReadWriter, base string, state State, want map[string]Image, manifest Manifest, codes []string, logger *log.Logger) (int, error) {
	setDigests := SetDigests(state, want)
	if logger == nil {
		logger = log.Default()
	}

	var mu sync.Mutex
	var saveMu sync.Mutex
	rebuilt := 0
	completed := 0
	removed := 0
	var failed []string

	work := make(chan string)
	go func() {
		defer close(work)
		for _, code := range codes {
			select {
			case work <- code:
			case <-ctx.Done():
				return
			}
		}
	}()

	var wg sync.WaitGroup
	lastProgress := time.Now()
	for range bundleWorkers {
		wg.Go(func() {
			for code := range work {
				// stop taking new work once the run is cancelled
				if ctx.Err() != nil {
					return
				}
				info, err := rebuildOne(ctx, bucket, base, want, code, setDigests[code])
				if err != nil {
					// the closing summary can only name the set, and a set code
					// on its own cannot tell a missing object from a transient
					// read. This is the only place the cause still exists.
					logger.Printf("bundle %s: %v", code, err)
				}

				mu.Lock()
				// The entry being replaced names the object the new bundle
				// supersedes, and it is the only record of it: nothing else
				// remembers a hash once the manifest stops naming it.
				var superseded string
				if err != nil {
					failed = append(failed, code)
				} else {
					if prev, found := manifest[code]; found && prev.Hash != "" && prev.Hash != info.Hash {
						superseded = BundleObjectPath(code, prev.Hash)
					}
					manifest[code] = info
					rebuilt++
				}
				completed++
				n := completed
				// copy under the lock so the save below cannot race concurrent manifest writes
				var snapshot Manifest
				if n%bundleSaveEvery == 0 {
					snapshot = make(Manifest, len(manifest))
					for k, v := range manifest {
						snapshot[k] = v
					}
				}
				// A snapshot always announces itself, so the durable
				// checkpoints stay visible in the log rather than being
				// swallowed by the timer.
				now := time.Now()
				report := snapshot != nil || now.Sub(lastProgress) >= bundleProgressInterval
				if report {
					lastProgress = now
				}
				mu.Unlock()

				// Outside the lock: this is a network round trip, and holding
				// the manifest for it would serialise every worker behind it.
				//
				// A bundle nothing points at is dead weight of roughly the
				// size of the set it covers, since bundles are stored
				// uncompressed, and nothing else removes one. Losing
				// the delete is not worth failing a rebuild that may have run
				// for hours: a client asking for a bundle that is gone treats
				// it as one the mirror has not published and moves on.
				if superseded != "" {
					if err := deleteObject(ctx, bucket, JoinPath(base, superseded)); err != nil {
						logger.Printf("could not remove superseded bundle %s: %v", superseded, err)
					} else {
						mu.Lock()
						removed++
						mu.Unlock()
					}
				}

				if report {
					logger.Printf("rebuilt %d/%d bundles", n, len(codes))
				}
				if snapshot != nil {
					saveMu.Lock()
					if err := saveManifestSnapshot(ctx, bucket, base, snapshot); err != nil {
						logger.Println("manifest save failed:", err)
					}
					saveMu.Unlock()
				}
			}
		})
	}
	wg.Wait()

	if removed > 0 {
		logger.Printf("removed %d superseded bundles", removed)
	}

	if ctx.Err() != nil {
		logger.Printf("interrupted after %d of %d bundles", completed, len(codes))
		return rebuilt, ctx.Err()
	}
	if len(failed) > 0 {
		return rebuilt, fmt.Errorf("bundle rebuild failed for %d of %d sets: %s", len(failed), len(codes), strings.Join(failed, ", "))
	}
	return rebuilt, nil
}

// saveManifestSnapshot persists progress on a context that outlives the run's,
// so a snapshot triggered just as the run is cancelled still lands.
func saveManifestSnapshot(ctx context.Context, bucket simplecloud.Writer, base string, manifest Manifest) error {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	return SaveManifest(saveCtx, bucket, base, manifest)
}

// rebuildOne streams one set's zip into the bucket and returns its manifest
// entry. Each image is copied from its object into the upload as the zip is
// written; a failed read aborts the upload, so no truncated bundle is stored.
func rebuildOne(ctx context.Context, bucket simplecloud.ReadWriter, base string, want map[string]Image, code string, digests map[string]string) (ImageInfo, error) {
	paths := make(map[string]string, len(digests))
	names := make([]string, 0, len(digests))
	for key := range digests {
		img, ok := want[key]
		if !ok {
			return ImageInfo{}, fmt.Errorf("key %s missing from want map", key)
		}
		// Every stored object is webp, so every entry is named for one, and
		// the client has one content type to cache under rather than a guess
		// to make from the name.
		name := key + "." + ImageExt
		names = append(names, name)
		paths[name] = JoinPath(base, img.ObjectPath)
	}

	hash := BundleHash(digests)
	writer, err := simplecloud.InitWriter(ctx, bucket, JoinPath(base, BundleObjectPath(code, hash)))
	if err != nil {
		return ImageInfo{}, err
	}
	counted := &countingWriter{w: writer}
	err = WriteBundle(counted, names, func(name string) (io.ReadCloser, error) {
		return simplecloud.InitReader(ctx, bucket, paths[name])
	})
	if err != nil {
		return ImageInfo{}, errors.Join(err, discard(writer))
	}
	if err := writer.Close(); err != nil {
		return ImageInfo{}, err
	}
	return ImageInfo{Hash: hash, Count: len(names), Bytes: counted.n}, nil
}

// countingWriter counts the bytes written through it.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
