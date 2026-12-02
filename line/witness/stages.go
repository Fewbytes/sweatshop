package witness

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/Fewbytes/sweatshop/line/report"
)

// clearStageTimings removes a stage-timings file the checkout already has (the
// candidate may commit one), so a check can only report timings it wrote itself.
func clearStageTimings(checkout string) {
	if err := os.Remove(filepath.Join(checkout, report.StageTimingsFile)); err != nil && !os.IsNotExist(err) {
		log.Printf("witness: remove stale stage timings in %s: %v", checkout, err)
	}
}

// readStages returns the stages the check wrote to its stage-timings file, or
// one stage named after the check covering its whole run when it wrote none. A
// malformed file is logged and treated as none: timings never change a verdict.
//
// The file is agent-authored, so a symlink or special file is refused rather
// than followed (it could point at the witness's signing key).
func readStages(checkout, check string, elapsed time.Duration) []report.Stage {
	whole := []report.Stage{{Name: check, DurationMS: elapsed.Milliseconds()}}
	path := filepath.Join(checkout, report.StageTimingsFile)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return whole
	}
	if err != nil || !info.Mode().IsRegular() {
		log.Printf("witness: check %s: stage timings %s: not a regular file (%v)", check, path, err)
		return whole
	}
	f, err := os.Open(path)
	if err != nil {
		log.Printf("witness: check %s: stage timings: %v", check, err)
		return whole
	}
	defer f.Close()
	// One byte past the parser's limit, so an oversized file is rejected, not truncated.
	data, err := io.ReadAll(io.LimitReader(f, report.MaxStageTimingsBytes+1))
	if err != nil {
		log.Printf("witness: check %s: read stage timings: %v", check, err)
		return whole
	}
	stages, err := report.ParseStageTimings(data)
	if err != nil {
		log.Printf("witness: check %s: %v", check, err)
		return whole
	}
	if len(stages) == 0 {
		return whole
	}
	return stages
}
