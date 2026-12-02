package mirror

import (
	"net/url"
	"sort"
)

// Image is one wanted mirror entry. A provider supplies every field: the
// mirror stores Key in state and the manifest, fetches URL, and writes the
// bytes to ObjectPath, without knowing which game any of them came from.
type Image struct {
	Key        string
	URL        string
	ObjectPath string
	SetCode    string
}

// NeedFetch returns the keys missing from state, whose source URL changed, or
// whose stored object belongs somewhere else now, sorted.
func NeedFetch(state State, want map[string]Image) []string {
	var out []string
	for key, img := range want {
		prev, found := state[key]
		if !found || prev.Source != img.URL || misfiled(prev, img) {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

// misfiled reports whether the stored object sits somewhere other than where
// this run wants it, which comparing source urls cannot see: a change of
// stored format or layout moves objects without changing the url they are
// fetched from. An entry that records no path is treated as misfiled, so it
// is fetched once more and records one.
//
// A missing marker records that a source had no image rather than an object on
// disk, so it is nothing to move; RetryMissing is what asks those again.
func misfiled(prev StateEntry, img Image) bool {
	return !prev.Missing && prev.ObjectPath != img.ObjectPath
}

// SetDigests groups the already fetched wanted keys by set code.
func SetDigests(state State, want map[string]Image) map[string]map[string]string {
	out := map[string]map[string]string{}
	for key, img := range want {
		entry, found := state[key]
		if !found || entry.Missing {
			continue
		}
		m := out[img.SetCode]
		if m == nil {
			m = map[string]string{}
			out[img.SetCode] = m
		}
		m[key] = entry.Digest
	}
	return out
}

// BundlesToRebuild returns the set codes whose digests no longer match the manifest, sorted.
func BundlesToRebuild(m Manifest, setDigests map[string]map[string]string) []string {
	var out []string
	for code, digests := range setDigests {
		if m[code].Hash != BundleHash(digests) {
			out = append(out, code)
		}
	}
	sort.Strings(out)
	return out
}

// Domains counts the wanted image URLs per source host.
func Domains(want map[string]Image) map[string]int {
	out := map[string]int{}
	for _, img := range want {
		u, err := url.Parse(img.URL)
		if err != nil {
			continue
		}
		out[u.Host]++
	}
	return out
}

// NotPublishedCount counts the wanted keys recorded as having no image at source.
func NotPublishedCount(state State, want map[string]Image) int {
	n := 0
	for key := range want {
		if state[key].Missing {
			n++
		}
	}
	return n
}

// AllSetCodes returns every set code present in a digest map, sorted.
func AllSetCodes(setDigests map[string]map[string]string) []string {
	out := make([]string, 0, len(setDigests))
	for code := range setDigests {
		out = append(out, code)
	}
	sort.Strings(out)
	return out
}

// ShrunkSets splits codes into those safe to rebuild and those whose bundle
// would hold fewer than half the images the manifest records for it.
//
// A set does not lose half its cards between two runs; its want-list losing
// them is the source failing, such as an export that dropped the image field
// the provider reads. Rebuilding then would replace a full bundle with a
// gutted one and delete the full one, and since nothing is refetched the
// images themselves are fine: holding the bundle back keeps serving the one
// the manifest already names until the source recovers.
func ShrunkSets(m Manifest, setDigests map[string]map[string]string, codes []string) (keep, shrunk []string) {
	for _, code := range codes {
		if len(setDigests[code])*2 < m[code].Count {
			shrunk = append(shrunk, code)
		} else {
			keep = append(keep, code)
		}
	}
	return keep, shrunk
}
