package mirror

import (
	"context"

	"github.com/mtgban/simplecloud"
)

// reportName is the document a run's Report is stored in, beside the state.
const reportName = "run-report.json"

// Report is one game's last finished run. A run can end green while its
// counts move the wrong way, and a schedule can stop without failing; this
// is what the next run compares against, and what says when the mirror last
// ran at all.
type Report struct {
	FinishedAt string `json:"finishedAt"`
	Wanted     int    `json:"wanted"`
	Result
	Error string `json:"error,omitempty"`
}

// LoadReport reads the last run's report, nil when there is none.
func LoadReport(ctx context.Context, bucket simplecloud.Reader, base string) (*Report, error) {
	var r Report
	found, err := loadBucketJSON(ctx, bucket, base, reportName, &r)
	if err != nil || !found {
		return nil, err
	}
	return &r, nil
}

// SaveReport writes r as the last run's report, on a context that outlives
// ctx so an interrupted run still records itself.
func SaveReport(ctx context.Context, bucket simplecloud.Writer, base string, r Report) error {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	return saveBucketJSON(saveCtx, bucket, base, reportName, r)
}
