package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mtgban/img-downloader/internal/mirror"
	"github.com/mtgban/img-downloader/internal/source"
)

// appendStepSummary appends a run's counts, beside the previous run's where
// there is one, to the GitHub Actions step summary at path.
func appendStepSummary(path string, game source.Game, dryRun bool, cur mirror.Report, prev *mirror.Report) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	writeSummary(f, game, dryRun, cur, prev)
	return f.Close()
}

// writeSummary renders the step summary as a markdown table.
func writeSummary(w io.Writer, game source.Game, dryRun bool, cur mirror.Report, prev *mirror.Report) {
	title := "mirror " + string(game)
	if dryRun {
		title += " (dry run)"
	}
	fmt.Fprintf(w, "### %s\n\n", title)
	if cur.Error != "" {
		fmt.Fprintf(w, "**Failed:** `%s`\n\n", strings.ReplaceAll(cur.Error, "\n", "; "))
	}

	rows := []struct {
		name  string
		count func(mirror.Report) int
	}{
		{"wanted", func(r mirror.Report) int { return r.Wanted }},
		{"pending", func(r mirror.Report) int { return r.Pending }},
		{"fetched", func(r mirror.Report) int { return r.Fetched }},
		{"not published", func(r mirror.Report) int { return r.NotPublished }},
		{"fetch failed", func(r mirror.Report) int { return r.FetchFailed }},
		{"bundles rebuilt", func(r mirror.Report) int { return r.BundlesRebuilt }},
		{"bundles held", func(r mirror.Report) int { return r.BundlesHeld }},
		{"orphans", func(r mirror.Report) int { return r.Orphans }},
		{"pruned", func(r mirror.Report) int { return r.Pruned }},
	}
	if prev == nil {
		fmt.Fprint(w, "| | this run |\n|---|--:|\n")
		for _, r := range rows {
			fmt.Fprintf(w, "| %s | %d |\n", r.name, r.count(cur))
		}
		fmt.Fprint(w, "\nNo previous run report.\n")
		return
	}

	fmt.Fprintf(w, "| | this run | change | previous run, %s |\n|---|--:|--:|--:|\n", prev.FinishedAt)
	for _, r := range rows {
		c, p := r.count(cur), r.count(*prev)
		fmt.Fprintf(w, "| %s | %d | %+d | %d |\n", r.name, c, c-p, p)
	}
	if prev.Error != "" {
		fmt.Fprint(w, "\nThe previous run failed.\n")
	}
}
