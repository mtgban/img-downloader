package mirror

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mtgban/simplecloud"
)

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
}

func mkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
}

func TestRebuildBundlesOnlyRebuildsChangedSet(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())
	writeFile(t, filepath.Join(filepath.FromSlash(base), "a.jpg"), []byte("aaa"))
	writeFile(t, filepath.Join(filepath.FromSlash(base), "b.jpg"), []byte("bbb"))

	state := State{
		"card-a": {Digest: "d1", Source: "s"},
		"card-b": {Digest: "d2", Source: "s"},
	}
	want := map[string]Image{
		"card-a": {Key: "card-a", ObjectPath: "a.jpg", SetCode: "NEO"},
		"card-b": {Key: "card-b", ObjectPath: "b.jpg", SetCode: "MID"},
	}
	// NEO already matches its digest, so it is not passed as a code to rebuild.
	manifest := Manifest{"NEO": {Hash: BundleHash(map[string]string{"card-a": "d1"}), Count: 1, Bytes: 99}}

	rebuilt, err := RebuildBundles(context.Background(), &simplecloud.FileBucket{}, base, state, want, manifest, []string{"MID"}, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt != 1 {
		t.Errorf("rebuilt = %d, want 1", rebuilt)
	}
	if manifest["NEO"].Bytes != 99 {
		t.Error("untouched NEO entry must survive unchanged")
	}
	wantHash := BundleHash(map[string]string{"card-b": "d2"})
	if manifest["MID"].Hash != wantHash || manifest["MID"].Count != 1 {
		t.Errorf("MID manifest entry = %+v", manifest["MID"])
	}
	if _, err := os.Stat(filepath.Join(filepath.FromSlash(base), "bundles", "MID-"+wantHash+".zip")); err != nil {
		t.Errorf("MID bundle not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.FromSlash(base), "bundles", "NEO-x.zip")); !os.IsNotExist(err) {
		t.Error("NEO must not be rebuilt")
	}
}

func TestRebuildBundlesIsolatesSetFailures(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())
	writeFile(t, filepath.Join(filepath.FromSlash(base), "good.jpg"), []byte("img-good"))
	// card-bad has state but no backing image file, so its set fails.

	state := State{
		"card-good": {Digest: "d1", Source: "s"},
		"card-bad":  {Digest: "d2", Source: "s"},
	}
	want := map[string]Image{
		"card-good": {Key: "card-good", ObjectPath: "good.jpg", SetCode: "NEO"},
		"card-bad":  {Key: "card-bad", ObjectPath: "missing.jpg", SetCode: "MID"},
	}
	manifest := Manifest{}

	_, err := RebuildBundles(context.Background(), &simplecloud.FileBucket{}, base, state, want, manifest, []string{"NEO", "MID"}, discardLog())
	if err == nil {
		t.Fatal("expected aggregate error for the failed set")
	}
	if _, ok := manifest["NEO"]; !ok {
		t.Error("surviving set NEO missing from manifest")
	}
	if _, ok := manifest["MID"]; ok {
		t.Error("failed set MID must not enter the manifest")
	}
}

func TestRebuildBundlesSnapshotsManifestAsItGoes(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())
	bucket := &simplecloud.FileBucket{}

	// one image per set so every rebuild succeeds cheaply
	state := State{}
	want := map[string]Image{}
	var codes []string
	for i := range bundleSaveEvery + 5 {
		code := fmt.Sprintf("S%02d", i)
		key := "card-" + code
		codes = append(codes, code)
		state[key] = StateEntry{Digest: "d" + code}
		want[key] = Image{Key: key, ObjectPath: key + ".jpg", SetCode: code}
		if err := os.WriteFile(filepath.Join(filepath.FromSlash(base), key+".jpg"), []byte("bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	manifest := Manifest{}
	if _, err := RebuildBundles(context.Background(), bucket, base, state, want, manifest, codes, discardLog()); err != nil {
		t.Fatal(err)
	}

	// the on-disk manifest must have been written mid-loop, not only by the
	// caller afterwards, or a killed run loses every bundle it built
	saved, err := LoadManifest(context.Background(), bucket, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != bundleSaveEvery {
		t.Errorf("snapshotted manifest has %d sets, want %d from the mid-loop save", len(saved), bundleSaveEvery)
	}
}

func TestRebuildBundlesStopsOnCancellation(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())
	bucket := &simplecloud.FileBucket{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	codes := []string{"NEO", "MID", "ARB"}
	_, err := RebuildBundles(ctx, bucket, base, State{}, map[string]Image{}, Manifest{}, codes, discardLog())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled rather than a per-set failure list", err)
	}
}

// TestRebuildBundlesParallelProducesConsistentManifest rebuilds more sets than
// there are workers, each with several images, and checks every manifest
// entry and zip against the values a serial rebuild would produce.
func TestRebuildBundlesParallelProducesConsistentManifest(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())

	state := State{}
	want := map[string]Image{}
	wantHash := map[string]string{}
	var codes []string
	const sets = bundleWorkers*3 + 2
	const imagesPerSet = 3
	for i := range sets {
		code := fmt.Sprintf("SET%02d", i)
		codes = append(codes, code)
		digests := map[string]string{}
		for j := range imagesPerSet {
			key := fmt.Sprintf("card-%s-%d", code, j)
			digest := fmt.Sprintf("digest-%s-%d", code, j)
			state[key] = StateEntry{Digest: digest}
			want[key] = Image{Key: key, ObjectPath: key + ".jpg", SetCode: code}
			digests[key] = digest
			data := []byte(fmt.Sprintf("data-%s-%d", code, j))
			if err := os.WriteFile(filepath.Join(filepath.FromSlash(base), key+".jpg"), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		wantHash[code] = BundleHash(digests)
	}

	manifest := Manifest{}
	rebuilt, err := RebuildBundles(context.Background(), &simplecloud.FileBucket{}, base, state, want, manifest, codes, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt != sets {
		t.Errorf("rebuilt = %d, want %d", rebuilt, sets)
	}
	if len(manifest) != sets {
		t.Fatalf("manifest has %d entries, want %d", len(manifest), sets)
	}
	for _, code := range codes {
		info, ok := manifest[code]
		if !ok {
			t.Errorf("%s missing from manifest", code)
			continue
		}
		if info.Hash != wantHash[code] {
			t.Errorf("%s hash = %s, want %s", code, info.Hash, wantHash[code])
		}
		if info.Count != imagesPerSet {
			t.Errorf("%s count = %d, want %d", code, info.Count, imagesPerSet)
		}
		if _, err := os.Stat(filepath.Join(filepath.FromSlash(base), "bundles", code+"-"+info.Hash+".zip")); err != nil {
			t.Errorf("%s bundle not written: %v", code, err)
		}
	}
}

// gateAfterReads lets the first limit reads through to the wrapped bucket,
// then blocks any further read until the run's context is cancelled, so no
// more than limit sets can ever complete successfully.
type gateAfterReads struct {
	simplecloud.ReadWriter
	limit int32
	reads int32
}

func (g *gateAfterReads) NewReader(ctx context.Context, path string) (io.ReadCloser, error) {
	if atomic.AddInt32(&g.reads, 1) > g.limit {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return g.ReadWriter.NewReader(ctx, path)
}

// cancelOnMatch cancels the run the first time a logged line contains match,
// used to cancel right as the run observes its own progress snapshot rather
// than at an arbitrary, racy point in the middle of the worker pool.
type cancelOnMatch struct {
	match  string
	cancel context.CancelFunc
	once   sync.Once
}

func (c *cancelOnMatch) Write(p []byte) (int, error) {
	if strings.Contains(string(p), c.match) {
		c.once.Do(c.cancel)
	}
	return len(p), nil
}

// TestRebuildBundlesCancelMidRunSnapshotsCompletedWork gates every read past
// the bundleSaveEvery'th so it blocks rather than fails, meaning only
// successes can land before the run is cancelled; cancellation itself is
// triggered off the progress log line for that very snapshot. That removes
// the two usual sources of flakiness (workers racing failures into the
// completion count, and cancelling before or after the snapshot fires) and
// makes the outcome exact: the run must stop with ctx.Canceled having
// rebuilt exactly bundleSaveEvery sets, all of which reached the manifest
// snapshot saved to the bucket.
func TestRebuildBundlesCancelMidRunSnapshotsCompletedWork(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())

	state := State{}
	want := map[string]Image{}
	var codes []string
	total := bundleSaveEvery + 5
	for i := range total {
		code := fmt.Sprintf("S%02d", i)
		key := "card-" + code
		codes = append(codes, code)
		state[key] = StateEntry{Digest: "d" + code}
		want[key] = Image{Key: key, ObjectPath: key + ".jpg", SetCode: code}
		if err := os.WriteFile(filepath.Join(filepath.FromSlash(base), key+".jpg"), []byte("bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bucket := &gateAfterReads{ReadWriter: &simplecloud.FileBucket{}, limit: int32(bundleSaveEvery)}
	logger := log.New(&cancelOnMatch{match: fmt.Sprintf("rebuilt %d/", bundleSaveEvery), cancel: cancel}, "", 0)

	manifest := Manifest{}
	rebuilt, err := RebuildBundles(ctx, bucket, base, state, want, manifest, codes, logger)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if rebuilt != bundleSaveEvery {
		t.Errorf("rebuilt = %d, want exactly %d (only the sets let through before cancellation)", rebuilt, bundleSaveEvery)
	}
	if len(manifest) != bundleSaveEvery {
		t.Errorf("live manifest has %d entries, want %d", len(manifest), bundleSaveEvery)
	}

	saved, err := LoadManifest(context.Background(), &simplecloud.FileBucket{}, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != bundleSaveEvery {
		t.Errorf("snapshotted manifest has %d sets, want the %d completed before cancellation", len(saved), bundleSaveEvery)
	}
}

func TestRebuildBundlesLogsWhyASetFailed(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())
	var buf bytes.Buffer

	// NEO wants an image that was never written, the shape a missing object
	// takes; the summary names only the set, so the cause has to be logged
	state := State{"card-a": StateEntry{Digest: "d1"}}
	want := map[string]Image{"card-a": {Key: "card-a", ObjectPath: "gone/card-a.jpg", SetCode: "NEO"}}

	_, err := RebuildBundles(context.Background(), &simplecloud.FileBucket{}, base, state, want,
		Manifest{}, []string{"NEO"}, log.New(&buf, "", 0))
	if err == nil {
		t.Fatal("expected the rebuild to fail")
	}
	if !strings.Contains(buf.String(), "bundle NEO:") {
		t.Errorf("no per-set cause logged, got:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "card-a.jpg") && !strings.Contains(buf.String(), "no such file") {
		t.Errorf("logged cause names neither the object nor the reason:\n%s", buf.String())
	}
}

// Every entry is named .webp, singles and sealed alike, because every stored
// object is one. The client reads the extension to pick a content type, so a
// bundle that named a mix would be asking it to guess.
func TestBundleEntriesAreAllNamedWebp(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())
	root := filepath.FromSlash(base)
	mkdirAll(t, filepath.Join(root, "singles", "grid", "front", "a", "b"))
	mkdirAll(t, filepath.Join(root, "sealed", "NEO"))
	single := "ab154b52-1234-5678-9abc-def012345678"
	writeFile(t, filepath.Join(root, "singles", "grid", "front", "a", "b", single+".webp"), []byte("webp"))
	writeFile(t, filepath.Join(root, "sealed", "NEO", "541185.webp"), []byte("webp"))

	state := State{single: {Digest: "d1", Source: "s"}, "p-NEO-541185": {Digest: "d2", Source: "s"}}
	want := map[string]Image{
		single:         {Key: single, ObjectPath: "singles/grid/front/a/b/" + single + ".webp", SetCode: "NEO"},
		"p-NEO-541185": {Key: "p-NEO-541185", ObjectPath: "sealed/NEO/541185.webp", SetCode: "NEO"},
	}
	manifest := Manifest{}
	if _, err := RebuildBundles(context.Background(), &simplecloud.FileBucket{}, base, state, want, manifest, []string{"NEO"}, discardLog()); err != nil {
		t.Fatal(err)
	}

	hash := manifest["NEO"].Hash
	data, err := os.ReadFile(filepath.Join(root, "bundles", "NEO-"+hash+".zip"))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	if !names[single+".webp"] {
		t.Errorf("single stored as webp must be named .webp in the bundle; got %v", names)
	}
	if !names["p-NEO-541185.webp"] {
		t.Errorf("sealed must be named .webp in the bundle like everything else; got %v", names)
	}
}

// supersededFixture sets up one set with one image and returns its base, a
// runnable rebuild, and the object path of whatever bundle currently exists.
func supersededFixture(t *testing.T, digest string) (string, State, map[string]Image) {
	t.Helper()
	base := filepath.ToSlash(t.TempDir())
	root := filepath.FromSlash(base)
	single := "ab154b52-1234-5678-9abc-def012345678"
	mkdirAll(t, filepath.Join(root, "singles", "grid", "front", "a", "b"))
	writeFile(t, filepath.Join(root, "singles", "grid", "front", "a", "b", single+".webp"), []byte("webp"))

	state := State{single: {Digest: digest, Source: "s"}}
	want := map[string]Image{
		single: {Key: single, ObjectPath: "singles/grid/front/a/b/" + single + ".webp", SetCode: "NEO"},
	}
	return base, state, want
}

func bundleExists(t *testing.T, base, code, hash string) bool {
	t.Helper()
	_, err := os.Stat(filepath.FromSlash(JoinPath(base, BundleObjectPath(code, hash))))
	return err == nil
}

// Nothing had ever removed a bundle, so every rebuild left a whole generation
// behind. They are stored uncompressed, so a stale generation costs about what
// the set it covers costs.
func TestRebuildBundlesRemovesTheBundleItSupersedes(t *testing.T) {
	base, state, want := supersededFixture(t, "d1")
	manifest := Manifest{}
	if _, err := RebuildBundles(context.Background(), &simplecloud.FileBucket{}, base, state, want, manifest, []string{"NEO"}, discardLog()); err != nil {
		t.Fatal(err)
	}
	first := manifest["NEO"].Hash
	if !bundleExists(t, base, "NEO", first) {
		t.Fatalf("first bundle %q was not written", first)
	}

	// a changed digest changes the bundle hash, so the first one is superseded
	state[want[keysOf(want)[0]].Key] = StateEntry{Digest: "d2", Source: "s"}
	if _, err := RebuildBundles(context.Background(), &simplecloud.FileBucket{}, base, state, want, manifest, []string{"NEO"}, discardLog()); err != nil {
		t.Fatal(err)
	}
	second := manifest["NEO"].Hash
	if second == first {
		t.Fatal("hash did not change, so this test proves nothing")
	}
	if !bundleExists(t, base, "NEO", second) {
		t.Error("the new bundle is missing")
	}
	if bundleExists(t, base, "NEO", first) {
		t.Error("the superseded bundle was left behind")
	}
}

// A rebuild that produces the same hash writes to the path the manifest
// already names. Treating that as superseded would delete the bundle the run
// had just written and leave the manifest pointing at nothing.
func TestRebuildBundlesKeepsAnUnchangedBundle(t *testing.T) {
	base, state, want := supersededFixture(t, "d1")
	manifest := Manifest{}
	if _, err := RebuildBundles(context.Background(), &simplecloud.FileBucket{}, base, state, want, manifest, []string{"NEO"}, discardLog()); err != nil {
		t.Fatal(err)
	}
	hash := manifest["NEO"].Hash

	if _, err := RebuildBundles(context.Background(), &simplecloud.FileBucket{}, base, state, want, manifest, []string{"NEO"}, discardLog()); err != nil {
		t.Fatal(err)
	}
	if manifest["NEO"].Hash != hash {
		t.Fatalf("hash changed to %q, so this test proves nothing", manifest["NEO"].Hash)
	}
	if !bundleExists(t, base, "NEO", hash) {
		t.Error("the rebuild deleted the bundle it had just written")
	}
}

func keysOf(want map[string]Image) []string {
	out := make([]string, 0, len(want))
	for k := range want {
		out = append(out, k)
	}
	return out
}

// A read failing partway through the zip aborts the upload rather than
// storing the bundle written so far.
func TestRebuildBundlesStoresNoTruncatedBundle(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())
	root := filepath.FromSlash(base)
	mkdirAll(t, filepath.Join(root, "s"))
	writeFile(t, filepath.Join(root, "s", "card-a.webp"), []byte("aaa"))

	digests := map[string]string{"card-a": "d1", "card-b": "d2"}
	state := State{"card-a": {Digest: "d1"}, "card-b": {Digest: "d2"}}
	want := map[string]Image{
		"card-a": {Key: "card-a", ObjectPath: "s/card-a.webp", SetCode: "NEO"},
		"card-b": {Key: "card-b", ObjectPath: "s/card-b.webp", SetCode: "NEO"},
	}
	manifest := Manifest{}
	if _, err := RebuildBundles(context.Background(), &simplecloud.FileBucket{}, base, state, want,
		manifest, []string{"NEO"}, discardLog()); err == nil {
		t.Fatal("expected the rebuild to fail")
	}
	if _, err := os.Stat(filepath.Join(root, BundleObjectPath("NEO", BundleHash(digests)))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a truncated bundle was stored: %v", err)
	}
	if _, ok := manifest["NEO"]; ok {
		t.Error("manifest names a bundle that failed")
	}
}

// The manifest records the stored size of the bundle.
func TestRebuildBundlesRecordsTheStoredSize(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())
	root := filepath.FromSlash(base)
	mkdirAll(t, filepath.Join(root, "s"))
	writeFile(t, filepath.Join(root, "s", "card-a.webp"), []byte("aaa"))

	state := State{"card-a": {Digest: "d1"}}
	want := map[string]Image{"card-a": {Key: "card-a", ObjectPath: "s/card-a.webp", SetCode: "NEO"}}
	manifest := Manifest{}
	if _, err := RebuildBundles(context.Background(), &simplecloud.FileBucket{}, base, state, want,
		manifest, []string{"NEO"}, discardLog()); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(root, BundleObjectPath("NEO", manifest["NEO"].Hash)))
	if err != nil {
		t.Fatal(err)
	}
	if manifest["NEO"].Bytes != fi.Size() || manifest["NEO"].Count != 1 {
		t.Errorf("manifest NEO = %+v, stored bundle is %d bytes", manifest["NEO"], fi.Size())
	}
}
