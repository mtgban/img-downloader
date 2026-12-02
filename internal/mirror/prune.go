package mirror

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"

	"github.com/mtgban/simplecloud"
)

// ErrPruneRefused reports a prune not carried out because it would remove
// more than maxPruneFraction of state.
var ErrPruneRefused = errors.New("mirror: prune refused")

// maxPruneFraction is the share of state a prune may remove without
// AllowShrink. Cards leave a game a handful at a time; a want-list missing a
// large share of them is a source failing, and pruning then would delete
// images the next run has to fetch again.
const maxPruneFraction = 0.1

// Orphans is what the mirror holds that the want-list no longer asks for.
type Orphans struct {
	// Keys are state entries for images outside the want-list.
	Keys []string
	// Sets are manifest entries for sets no wanted image belongs to.
	Sets []string
}

// FindOrphans lists the state keys and manifest sets want does not name, sorted.
func FindOrphans(state State, manifest Manifest, want map[string]Image) Orphans {
	var o Orphans
	for key := range state {
		if _, ok := want[key]; !ok {
			o.Keys = append(o.Keys, key)
		}
	}
	wantedSets := map[string]bool{}
	for _, img := range want {
		wantedSets[img.SetCode] = true
	}
	for code := range manifest {
		if !wantedSets[code] {
			o.Sets = append(o.Sets, code)
		}
	}
	sort.Strings(o.Keys)
	sort.Strings(o.Sets)
	return o
}

// Prune deletes each orphan's object and then its entry, returning how many
// entries it removed. An entry whose delete fails is kept, so a later prune
// tries it again. An object a wanted image is stored at is never deleted.
func Prune(ctx context.Context, bucket simplecloud.ReadWriter, base string, state State, manifest Manifest, want map[string]Image, o Orphans, logger *log.Logger) (int, error) {
	wantedPaths := map[string]bool{}
	for _, img := range want {
		wantedPaths[img.ObjectPath] = true
	}

	removed, failed := 0, 0
	for _, key := range o.Keys {
		if ctx.Err() != nil {
			return removed, ctx.Err()
		}
		entry := state[key]
		if entry.ObjectPath != "" && !wantedPaths[entry.ObjectPath] {
			if err := deleteObject(ctx, bucket, JoinPath(base, entry.ObjectPath)); err != nil {
				logger.Printf("prune %s: %v", key, err)
				failed++
				continue
			}
		}
		delete(state, key)
		removed++
	}
	for _, code := range o.Sets {
		if ctx.Err() != nil {
			return removed, ctx.Err()
		}
		if hash := manifest[code].Hash; hash != "" {
			if err := deleteObject(ctx, bucket, JoinPath(base, BundleObjectPath(code, hash))); err != nil {
				logger.Printf("prune bundle %s: %v", code, err)
				failed++
				continue
			}
		}
		delete(manifest, code)
		removed++
	}
	logger.Printf("pruned %d images and sets no longer wanted", removed)
	if failed > 0 {
		return removed, fmt.Errorf("prune failed for %d entries", failed)
	}
	return removed, nil
}

// pruneTooLarge reports whether removing o.Keys would take more than
// maxPruneFraction of state.
func pruneTooLarge(state State, o Orphans) bool {
	return float64(len(o.Keys)) > maxPruneFraction*float64(len(state))
}
