package mirror

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/mtgban/simplecloud"
)

// Opts configures one mirror sync pass.
type Opts struct {
	Bucket simplecloud.ReadWriter
	Base   string
	Want   map[string]Image
	DryRun bool
	// SkipSealed excludes sealed keys from this run's fetch list, without
	// dropping them from Want; bundle membership is unaffected.
	SkipSealed bool
	// RebuildBundles rebuilds every set's bundle regardless of what the
	// manifest says is current. The manifest records what a bundle would
	// contain, not that the object exists, so a manifest written while nothing
	// was building bundles describes bundles that were never stored; the diff
	// then finds nothing to do and the run is a silent no-op.
	RebuildBundles bool
	// RetryMissing forgets the images a source answered it had none of, so
	// this run asks again. A not-published marker keys on a URL that never
	// changes, so the diff skips it forever; that is right for art nobody ever
	// published and wrong the day the source finally publishes it.
	RetryMissing bool
	// AllowShrink rebuilds a set's bundle even when it would hold fewer than
	// half the images the manifest records (ShrunkSets), for the rare set that
	// really did lose them.
	AllowShrink bool
	// Prune deletes the images and bundles the want-list no longer names,
	// with their state and manifest entries. Want must be the whole
	// want-list, never one filtered to some sets. AllowShrink lifts the
	// limit on how much one prune may remove.
	Prune bool
	Log   *log.Logger
}

// ErrBundlesHeld reports sets whose bundles were not rebuilt because their
// want-list lost half its images or more.
var ErrBundlesHeld = errors.New("mirror: bundles held back")

// Result reports one pass's work.
type Result struct {
	Pending        int `json:"pending"`
	Fetched        int `json:"fetched"`
	FetchFailed    int `json:"fetchFailed"`
	NotPublished   int `json:"notPublished"`
	BundlesRebuilt int `json:"bundlesRebuilt"`
	BundlesHeld    int `json:"bundlesHeld"`
	// Orphans counts the state and manifest entries the want-list no longer names.
	Orphans int `json:"orphans"`
	Pruned  int `json:"pruned"`
}

// Run performs one incremental mirror pass; DryRun only prints the plan.
func Run(ctx context.Context, opts Opts) (Result, error) {
	var res Result
	logger := opts.Log
	if logger == nil {
		logger = log.Default()
	}

	state, err := LoadState(ctx, opts.Bucket, opts.Base)
	if err != nil {
		return res, err
	}
	manifest, err := LoadManifest(ctx, opts.Bucket, opts.Base)
	if err != nil {
		return res, err
	}

	if opts.RetryMissing {
		logger.Printf("re-asking for %d images previously not published at source", forgetMissing(state))
	}

	orphans := FindOrphans(state, manifest, opts.Want)
	res.Orphans = len(orphans.Keys) + len(orphans.Sets)
	if res.Orphans > 0 && !opts.Prune {
		logger.Printf("%d images and %d sets are no longer wanted; -prune removes them",
			len(orphans.Keys), len(orphans.Sets))
	}

	fetches := NeedFetch(state, opts.Want)
	if opts.SkipSealed {
		fetches = dropSealed(fetches)
	}
	res.Pending = len(fetches)
	logger.Printf("%d images to fetch, %d wanted", len(fetches), len(opts.Want))
	if opts.DryRun {
		logger.Print("dry run: no fetch or bundle work performed")
		return res, nil
	}

	fetched, failed, fetchErr := FetchAll(ctx, opts.Bucket, opts.Base, state, opts.Want, fetches, logger)
	res.Fetched, res.FetchFailed = fetched, failed
	res.NotPublished = NotPublishedCount(state, opts.Want)

	// a run that stopped early skips bundle work: rebuilding from a half-fetched
	// set would only produce a bundle the next run has to redo anyway. Ordinary
	// scattered failures do not qualify, since those images stay absent from
	// state and the bundle hash already accounts for their absence.
	var bundleErr, heldErr, pruneErr error
	stopped := ctx.Err() != nil || errors.Is(fetchErr, ErrTooManyFailures)
	if stopped {
		logger.Print("run stopped early, skipping bundle rebuild")
	} else {
		digests := SetDigests(state, opts.Want)
		var codes []string
		if opts.RebuildBundles {
			codes = AllSetCodes(digests)
			logger.Printf("rebuilding every bundle: %d sets", len(codes))
		} else {
			codes = BundlesToRebuild(manifest, digests)
		}
		if !opts.AllowShrink {
			var held []string
			codes, held = ShrunkSets(manifest, digests, codes)
			for _, code := range held {
				logger.Printf("bundle %s: holding back, %d images where the manifest has %d",
					code, len(digests[code]), manifest[code].Count)
			}
			if len(held) > 0 {
				res.BundlesHeld = len(held)
				heldErr = fmt.Errorf("%w: %s lost half their images or more; rerun with -allow-shrink if that is right",
					ErrBundlesHeld, strings.Join(held, ", "))
			}
		}
		res.BundlesRebuilt, bundleErr = RebuildBundles(ctx, opts.Bucket, opts.Base, state, opts.Want, manifest, codes, logger)
	}

	if opts.Prune && res.Orphans > 0 {
		switch {
		case stopped || ctx.Err() != nil:
			logger.Print("run stopped early, skipping prune")
		case heldErr != nil:
			// a want-list that gutted a set is not one to delete by
			logger.Print("bundles were held back, skipping prune")
		case !opts.AllowShrink && pruneTooLarge(state, orphans):
			pruneErr = fmt.Errorf("%w: %d of %d images are no longer wanted, more than a tenth; rerun with -allow-shrink if that is right",
				ErrPruneRefused, len(orphans.Keys), len(state))
		default:
			res.Pruned, pruneErr = Prune(ctx, opts.Bucket, opts.Base, state, manifest, opts.Want, orphans, logger)
		}
	}

	// manifest and state persist even when the run was interrupted or work failed
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	if err := SaveManifest(saveCtx, opts.Bucket, opts.Base, manifest); err != nil {
		return res, err
	}
	if err := SaveState(saveCtx, opts.Bucket, opts.Base, state); err != nil {
		return res, err
	}

	return res, errors.Join(fetchErr, bundleErr, heldErr, pruneErr)
}

// forgetMissing drops every not-published marker from state, returning how
// many, so the diff queues those images again.
func forgetMissing(state State) int {
	n := 0
	for key, entry := range state {
		if entry.Missing {
			delete(state, key)
			n++
		}
	}
	return n
}

// dropSealed removes sealed keys from a NeedFetch result in place.
func dropSealed(keys []string) []string {
	out := keys[:0]
	for _, k := range keys {
		if !IsSealedKey(k) {
			out = append(out, k)
		}
	}
	return out
}
