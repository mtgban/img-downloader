package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mtgban/img-downloader/internal/mirror"
	"github.com/mtgban/img-downloader/internal/source"
)

func TestWriteSummaryComparesWithThePreviousRun(t *testing.T) {
	var b strings.Builder
	cur := mirror.Report{Wanted: 110, Result: mirror.Result{NotPublished: 7}, Error: "a\nb"}
	prev := mirror.Report{FinishedAt: "2026-12-01T00:00:00Z", Wanted: 100, Result: mirror.Result{NotPublished: 9}}
	writeSummary(&b, source.Magic, false, cur, &prev)
	out := b.String()
	for _, want := range []string{
		"### mirror magic\n",
		"**Failed:** `a; b`",
		"previous run, 2026-12-01T00:00:00Z",
		"| wanted | 110 | +10 | 100 |",
		"| not published | 7 | -2 | 9 |",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("summary lacks %q:\n%s", want, out)
		}
	}
}

func TestWriteSummaryWithoutAPreviousRun(t *testing.T) {
	var b strings.Builder
	writeSummary(&b, source.Lorcana, true, mirror.Report{Wanted: 3}, nil)
	out := b.String()
	for _, want := range []string{"### mirror lorcana (dry run)", "| wanted | 3 |", "No previous run report."} {
		if !strings.Contains(out, want) {
			t.Errorf("summary lacks %q:\n%s", want, out)
		}
	}
}

// Each run stores its report, and the next run's step summary compares
// against it.
func TestRunWritesAReportAndStepSummary(t *testing.T) {
	newMagicSources(t)
	base := filepath.ToSlash(t.TempDir())
	summary := filepath.Join(t.TempDir(), "summary.md")
	t.Setenv("GITHUB_STEP_SUMMARY", summary)
	cfg := opts{game: source.Magic, bucket: base}

	if err := run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	var report mirror.Report
	readJSON(t, filepath.Join(base, "run-report.json"), &report)
	if report.Wanted != 2 || report.Fetched != 1 || report.NotPublished != 1 || report.FinishedAt == "" {
		t.Errorf("report = %+v, want two wanted, one fetched, one not published", report)
	}

	if err := run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(summary)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "No previous run report.") || !strings.Contains(string(data), "| fetched | 0 | -1 | 1 |") {
		t.Errorf("summary over two runs:\n%s", data)
	}
}
