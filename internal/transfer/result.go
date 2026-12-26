package transfer

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/briandeitte/photo-copy/internal/logging"
)

// FileError records a per-file failure for the end-of-transfer summary.
type FileError struct {
	File   string
	Reason string
}

// FileSkip records why a file was skipped, for the report.
type FileSkip struct {
	File   string
	Reason string
}

// ValidationWarning describes a post-transfer validation issue.
type ValidationWarning struct {
	File    string // empty for non-file-specific warnings
	Message string
}

// Result collects transfer statistics, errors, and validation results.
type Result struct {
	Service   string
	Operation string // "download", "upload", "import"
	Dir       string // output dir (download) or input dir (upload)

	Expected   int // expected total (e.g., API-reported photo count); 0 if unknown
	Succeeded  int
	Failed     int
	Skipped    int
	Restoring  int // files pending Glacier restore (S3 only)
	TotalBytes int64

	ScanLabel string // when set, PrintSummary uses this label instead of "succeeded" (e.g., "files in directory")
	Limited   bool   // true when transfer was stopped by --limit; suppresses expected-vs-actual warning

	Errors       []FileError
	SkippedFiles []FileSkip // skipped files with a known reason; Skipped counts all of them
	Warnings     []ValidationWarning

	StartTime time.Time
	EndTime   time.Time
}

// limitedNote keeps a run with --limit from looking like a complete transfer.
const limitedNote = "stopped by --limit, so there may be more files"

// NewResult creates a Result and records the start time.
func NewResult(service, operation, dir string) *Result {
	return &Result{
		Service:   service,
		Operation: operation,
		Dir:       dir,
		StartTime: time.Now(),
	}
}

// RecordSuccess increments the success counter and accumulates bytes.
func (r *Result) RecordSuccess(sizeBytes int64) {
	r.Succeeded++
	r.TotalBytes += sizeBytes
}

// RecordError records a per-file failure.
func (r *Result) RecordError(filename, reason string) {
	r.Failed++
	r.Errors = append(r.Errors, FileError{File: filename, Reason: reason})
}

// RecordSkip adds to the skipped count (already-transferred files).
func (r *Result) RecordSkip(count int) {
	r.Skipped += count
}

// RecordSkippedFile counts one skipped file and lists it in the report.
func (r *Result) RecordSkippedFile(filename, reason string) {
	r.Skipped++
	r.SkippedFiles = append(r.SkippedFiles, FileSkip{File: filename, Reason: reason})
}

// AddWarnings adds warnings that are not about one specific file.
func (r *Result) AddWarnings(messages ...string) {
	for _, m := range messages {
		r.Warnings = append(r.Warnings, ValidationWarning{Message: m})
	}
}

// Finish records the end time.
func (r *Result) Finish() {
	r.EndTime = time.Now()
}

// Duration returns the elapsed transfer time.
func (r *Result) Duration() time.Duration {
	if r.EndTime.IsZero() {
		return time.Since(r.StartTime)
	}
	return r.EndTime.Sub(r.StartTime)
}

// Validate runs post-transfer checks: count verification and zero-size file detection.
func (r *Result) Validate() {
	// Check expected vs actual count — includes failed and restoring since those are accounted for
	accounted := r.Succeeded + r.Skipped + r.Failed + r.Restoring
	if r.Expected > 0 && !r.Limited && accounted != r.Expected {
		msg := fmt.Sprintf("expected %d files but processed %d (succeeded=%d, skipped=%d, failed=%d",
			r.Expected, accounted, r.Succeeded, r.Skipped, r.Failed)
		if r.Restoring > 0 {
			msg += fmt.Sprintf(", restoring=%d", r.Restoring)
		}
		msg += ")"
		r.Warnings = append(r.Warnings, ValidationWarning{
			Message: msg,
		})
	}

	// Check for zero-size files in the output directory
	if r.Dir != "" && (r.Operation == "download" || r.Operation == "import") {
		// Unreadable entries only make this check less complete.
		_ = r.walkFiles(func(name string, info fs.FileInfo) {
			if info.Size() == 0 {
				r.Warnings = append(r.Warnings, ValidationWarning{File: name, Message: "zero-size file"})
			}
		})
	}
}

// walkFiles calls fn for every file in r.Dir and its subdirectories, with its
// relative path. It leaves out reports, and entries that cannot be read.
func (r *Result) walkFiles(fn func(name string, info fs.FileInfo)) error {
	return filepath.WalkDir(r.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == r.Dir {
				return err
			}
			return nil
		}
		// WriteReport creates these.
		if d.IsDir() || IsReport(d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil //nolint:nilerr // the file is gone or unreadable
		}
		name, err := filepath.Rel(r.Dir, path)
		if err != nil {
			return err
		}
		fn(name, info)
		return nil
	})
}

// PrintSummary writes a human-readable summary to the logger (stderr).
func (r *Result) PrintSummary(log *logging.Logger) {
	log.Info("")
	log.Info("=== %s %s summary ===", r.Service, r.Operation)

	label := "succeeded"
	if r.ScanLabel != "" {
		label = r.ScanLabel
	}
	parts := []string{fmt.Sprintf("%d %s", r.Succeeded, label)}
	if r.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", r.Skipped))
	}
	if r.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", r.Failed))
	}
	if r.Restoring > 0 {
		parts = append(parts, fmt.Sprintf("%d still restoring", r.Restoring))
	}
	log.Info("files: %s", strings.Join(parts, ", "))

	if r.Expected > 0 {
		log.Info("expected: %d", r.Expected)
	}
	if r.Limited {
		log.Info("%s", limitedNote)
	}
	log.Info("total size: %s", formatBytes(r.TotalBytes))
	log.Info("duration: %s", r.Duration().Truncate(time.Second))

	if len(r.Errors) > 0 {
		log.Info("")
		log.Info("failed files:")
		for _, e := range r.Errors {
			log.Error("  %s: %s", e.File, e.Reason)
		}
	}

	if len(r.Warnings) > 0 {
		log.Info("")
		log.Info("validation warnings:")
		for _, w := range r.Warnings {
			if w.File != "" {
				log.Info("  [%s] %s", w.File, w.Message)
			} else {
				log.Info("  %s", w.Message)
			}
		}
	}

	if len(r.Errors) == 0 && len(r.Warnings) == 0 {
		log.Info("status: OK")
	}
}

// HandleResult runs validation, prints summary, and writes report.
// If reportDir is empty, falls back to result.Dir.
func HandleResult(result *Result, log *logging.Logger, reportDir string) {
	if result == nil {
		return
	}
	if reportDir == "" {
		reportDir = result.Dir
	}
	if result.EndTime.IsZero() {
		result.Finish()
	}
	result.Validate()
	result.PrintSummary(log)
	if reportPath, err := result.WriteReport(reportDir); err != nil {
		log.Error("writing report: %v", err)
	} else {
		log.Info("report written to %s", reportPath)
	}
}

// HandleStopped is HandleResult for a transfer that err stopped early. The error is
// added as a warning so that the partial counts do not look like a finished transfer.
// It does nothing if no file was processed.
func HandleStopped(result *Result, log *logging.Logger, reportDir string, err error) {
	if result == nil || result.Succeeded+result.Skipped+result.Failed+result.Restoring == 0 {
		return
	}
	HandleFailed(result, log, reportDir, err)
}

// HandleFailed is HandleStopped for transfers that do not report on every file, so
// having no counts does not mean that nothing was tried.
func HandleFailed(result *Result, log *logging.Logger, reportDir string, err error) {
	if result == nil {
		return
	}
	result.Warnings = append(result.Warnings, ValidationWarning{
		Message: fmt.Sprintf("transfer stopped early: %v", err),
	})
	HandleResult(result, log, reportDir)
}

// IsReport reports whether a file has the name of a report from WriteReport.
func IsReport(name string) bool {
	return strings.HasPrefix(name, "photo-copy-report-") && strings.HasSuffix(name, ".txt")
}

// WriteReport writes a detailed report file and returns its path.
func (r *Result) WriteReport(dir string) (string, error) {
	filename := fmt.Sprintf("photo-copy-report-%s-%s-%s.txt",
		r.Service, r.Operation, r.StartTime.Format("20060102-150405"))
	reportPath := filepath.Join(dir, filename)

	var b strings.Builder
	fmt.Fprintf(&b, "photo-copy %s %s report\n", r.Service, r.Operation)
	fmt.Fprintf(&b, "generated: %s\n", r.EndTime.Format(time.RFC3339))
	fmt.Fprintf(&b, "duration: %s\n", r.Duration().Truncate(time.Second))
	fmt.Fprintf(&b, "directory: %s\n\n", r.Dir)

	fmt.Fprintf(&b, "--- counts ---\n")
	countLabel := "succeeded"
	if r.ScanLabel != "" {
		countLabel = r.ScanLabel
	}
	fmt.Fprintf(&b, "%s: %d\n", countLabel, r.Succeeded)
	fmt.Fprintf(&b, "skipped:   %d\n", r.Skipped)
	fmt.Fprintf(&b, "failed:    %d\n", r.Failed)
	if r.Restoring > 0 {
		fmt.Fprintf(&b, "restoring: %d\n", r.Restoring)
	}
	if r.Expected > 0 {
		fmt.Fprintf(&b, "expected:  %d\n", r.Expected)
	}
	if r.Limited {
		fmt.Fprintf(&b, "%s\n", limitedNote)
	}
	fmt.Fprintf(&b, "total size: %s\n\n", formatBytes(r.TotalBytes))

	fmt.Fprintf(&b, "--- errors ---\n")
	if len(r.Errors) == 0 {
		fmt.Fprintf(&b, "No errors.\n")
	} else {
		for _, e := range r.Errors {
			fmt.Fprintf(&b, "%s: %s\n", e.File, e.Reason)
		}
	}
	fmt.Fprintln(&b)

	if len(r.SkippedFiles) > 0 {
		fmt.Fprintf(&b, "--- skipped files ---\n")
		for _, s := range r.SkippedFiles {
			fmt.Fprintf(&b, "%s: %s\n", s.File, s.Reason)
		}
		fmt.Fprintln(&b)
	}

	fmt.Fprintf(&b, "--- validation ---\n")
	if len(r.Warnings) == 0 {
		fmt.Fprintf(&b, "No warnings.\n")
	} else {
		for _, w := range r.Warnings {
			if w.File != "" {
				fmt.Fprintf(&b, "[%s] %s\n", w.File, w.Message)
			} else {
				fmt.Fprintf(&b, "%s\n", w.Message)
			}
		}
	}

	return reportPath, os.WriteFile(reportPath, []byte(b.String()), 0644)
}

// ScanDir counts files and sizes in r.Dir and its subdirectories. Used by S3 after rclone completes.
// Sets ScanLabel so PrintSummary labels results as directory contents.
func (r *Result) ScanDir() error {
	r.ScanLabel = "files in directory"
	return r.walkFiles(func(_ string, info fs.FileInfo) {
		r.Succeeded++
		r.TotalBytes += info.Size()
	})
}

// formatBytes returns a human-readable byte size.
func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
