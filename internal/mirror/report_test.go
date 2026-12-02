package mirror

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mtgban/simplecloud"
)

func TestReportRoundTripsAndSurvivesCancellation(t *testing.T) {
	base := filepath.ToSlash(t.TempDir())
	bucket := &simplecloud.FileBucket{}

	got, err := LoadReport(context.Background(), bucket, base)
	if err != nil || got != nil {
		t.Fatalf("LoadReport on an empty base = %+v, %v; want nil, nil", got, err)
	}

	// an interrupted run still records itself
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	want := Report{FinishedAt: "2026-12-02T00:00:00Z", Wanted: 3, Result: Result{Fetched: 2}, Error: "boom"}
	if err := SaveReport(ctx, bucket, base, want); err != nil {
		t.Fatal(err)
	}
	got, err = LoadReport(context.Background(), bucket, base)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || *got != want {
		t.Errorf("LoadReport = %+v, want %+v", got, want)
	}
}
