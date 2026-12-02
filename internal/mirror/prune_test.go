package mirror

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mtgban/simplecloud"
)

func TestFindOrphans(t *testing.T) {
	state := State{"a": {}, "b": {}, "gone": {}}
	manifest := Manifest{"NEO": {}, "OLD": {}}
	want := map[string]Image{"a": {SetCode: "NEO"}, "b": {SetCode: "NEO"}, "new": {SetCode: "MID"}}
	got := FindOrphans(state, manifest, want)
	if !slices.Equal(got.Keys, []string{"gone"}) || !slices.Equal(got.Sets, []string{"OLD"}) {
		t.Errorf("orphans = %+v", got)
	}
}

func TestPruneKeepsAnObjectAWantedImageUses(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())
	shared := filepath.Join(base, "shared.webp")
	if err := os.WriteFile(shared, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := State{"old": {ObjectPath: "shared.webp"}, "new": {ObjectPath: "shared.webp"}}
	want := map[string]Image{"new": {ObjectPath: "shared.webp"}}
	n, err := Prune(context.Background(), &simplecloud.FileBucket{}, base, state, Manifest{}, want,
		FindOrphans(state, Manifest{}, want), discardLog())
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, err %v; want 1", n, err)
	}
	if _, ok := state["old"]; ok {
		t.Error("orphan entry kept")
	}
	if _, err := os.Stat(shared); err != nil {
		t.Errorf("object a wanted image uses was deleted: %v", err)
	}
}

// pruneFixture mirrors ten NEO images and one MID image, then returns the
// want-list without MID.
func pruneFixture(t *testing.T) (simplecloud.ReadWriter, string, map[string]Image, Manifest) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(testImage("imgbytes-" + r.URL.Path))
	}))
	t.Cleanup(srv.Close)

	base := filepath.ToSlash(t.TempDir())
	bucket := &simplecloud.FileBucket{}
	full := map[string]Image{"mid-1": {Key: "mid-1", URL: srv.URL + "/mid-1", ObjectPath: "s/mid-1.webp", SetCode: "MID"}}
	for i := range 10 {
		k := fmt.Sprintf("neo-%d", i)
		full[k] = Image{Key: k, URL: srv.URL + "/" + k, ObjectPath: "s/" + k + ".webp", SetCode: "NEO"}
	}
	if _, err := Run(context.Background(), Opts{Bucket: bucket, Base: base, Want: full, Log: discardLog()}); err != nil {
		t.Fatal(err)
	}
	manifest, err := LoadManifest(context.Background(), bucket, base)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Image{}
	for k, img := range full {
		if img.SetCode == "NEO" {
			want[k] = img
		}
	}
	return bucket, base, want, manifest
}

func TestRunReportsOrphansWithoutPruning(t *testing.T) {
	bucket, base, want, manifest := pruneFixture(t)
	res, err := Run(context.Background(), Opts{Bucket: bucket, Base: base, Want: want, Log: discardLog()})
	if err != nil {
		t.Fatal(err)
	}
	if res.Orphans != 2 || res.Pruned != 0 {
		t.Errorf("res = %+v, want two orphans and nothing pruned", res)
	}
	if _, err := os.Stat(JoinPath(base, BundleObjectPath("MID", manifest["MID"].Hash))); err != nil {
		t.Errorf("bundle removed without -prune: %v", err)
	}
}

func TestRunPrunesWhatIsNoLongerWanted(t *testing.T) {
	bucket, base, want, manifest := pruneFixture(t)
	res, err := Run(context.Background(), Opts{Bucket: bucket, Base: base, Want: want, Prune: true, Log: discardLog()})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pruned != 2 {
		t.Errorf("res = %+v, want two pruned", res)
	}
	for _, p := range []string{"s/mid-1.webp", BundleObjectPath("MID", manifest["MID"].Hash)} {
		if _, err := os.Stat(JoinPath(base, p)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s not deleted: %v", p, err)
		}
	}
	state, err := LoadState(context.Background(), bucket, base)
	if err != nil {
		t.Fatal(err)
	}
	after, err := LoadManifest(context.Background(), bucket, base)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state["mid-1"]; ok {
		t.Error("state still has mid-1")
	}
	if _, ok := after["MID"]; ok {
		t.Error("manifest still has MID")
	}
	if len(state) != 10 || len(after) != 1 {
		t.Errorf("state has %d entries and manifest %d sets, want 10 and 1", len(state), len(after))
	}
}

func TestRunRefusesALargePrune(t *testing.T) {
	bucket, base, want, _ := pruneFixture(t)
	// two of eleven is more than a tenth
	delete(want, "neo-0")
	_, err := Run(context.Background(), Opts{Bucket: bucket, Base: base, Want: want, Prune: true, AllowShrink: true, Log: discardLog()})
	if err != nil {
		t.Fatalf("allow-shrink should lift the limit: %v", err)
	}

	bucket, base, want, _ = pruneFixture(t)
	delete(want, "neo-0")
	res, err := Run(context.Background(), Opts{Bucket: bucket, Base: base, Want: want, Prune: true, Log: discardLog()})
	if !errors.Is(err, ErrPruneRefused) {
		t.Fatalf("err = %v, want ErrPruneRefused", err)
	}
	if res.Pruned != 0 {
		t.Errorf("pruned %d despite the refusal", res.Pruned)
	}
	if _, err := os.Stat(JoinPath(base, "s/mid-1.webp")); err != nil {
		t.Errorf("object deleted despite the refusal: %v", err)
	}
}
