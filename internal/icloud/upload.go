package icloud

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/briandeitte/photo-copy/internal/daterange"
	"github.com/briandeitte/photo-copy/internal/logging"
	"github.com/briandeitte/photo-copy/internal/media"
	"github.com/briandeitte/photo-copy/internal/mediadate"
	"github.com/briandeitte/photo-copy/internal/transfer"
)

// Upload imports photos into Photos.app via osxphotos. macOS only.
func (c *Client) Upload(ctx context.Context, inputDir string, limit int, dateRange *daterange.DateRange) (*transfer.Result, error) {
	result := transfer.NewResult("icloud", "upload", inputDir)

	if runtime.GOOS != "darwin" {
		return result, fmt.Errorf("iCloud upload requires macOS with Photos.app and iCloud Photos sync enabled")
	}

	osxphotosPath, err := FindTool("osxphotos", "PHOTO_COPY_OSXPHOTOS_PATH")
	if err != nil {
		return result, err
	}

	// osxphotos output is matched against these paths, so make them absolute.
	absDir, err := filepath.Abs(inputDir)
	if err != nil {
		return result, fmt.Errorf("resolving input directory: %w", err)
	}

	files, limited, warnings, err := collectFiles(ctx, absDir, limit, dateRange)
	if err != nil {
		return result, fmt.Errorf("scanning files: %w", err)
	}
	result.Limited = limited
	result.AddWarnings(warnings...)

	// Log subdirectories found
	seenDirs := make(map[string]bool)
	for _, f := range files {
		rel, relErr := filepath.Rel(absDir, f)
		if relErr != nil {
			continue
		}
		dir := filepath.Dir(rel)
		if dir != "." && !seenDirs[dir] {
			seenDirs[dir] = true
			c.log.Info("uploading files from subdirectory: %s", dir)
		}
	}

	if len(files) == 0 {
		c.log.Info("no files found to upload")
		result.Finish()
		return result, nil
	}

	// Any file osxphotos does not report on then shows up as a warning.
	result.Expected = len(files)
	c.log.Info("found %d files to import into Photos.app", len(files))

	tracker := &importTracker{log: c.log, result: result, dir: absDir, estimator: transfer.NewEstimator()}

	// Batch files to avoid exceeding OS ARG_MAX limit (~256KB on macOS).
	for rest := files; len(rest) > 0; {
		n := splitPoint(rest, c.batchSize)
		tracker.files, rest = rest[:n], rest[n:]
		tracker.group = nil
		tracker.match = ""

		args := buildUploadArgs(tracker.files)
		c.log.Debug("running: %s %s", osxphotosPath, strings.Join(args, " "))
		if err := runTool(ctx, osxphotosPath, args, tracker.handleLine); err != nil {
			tracker.finish()
			return result, fmt.Errorf("osxphotos failed: %w", err)
		}
	}

	tracker.finish()
	return result, nil
}

// uploadBatchSize limits the number of files passed per osxphotos invocation
// to avoid exceeding the OS ARG_MAX limit (~256KB on macOS).
const uploadBatchSize = 500

func buildUploadArgs(files []string) []string {
	// --verbose makes osxphotos report each file. --skip-dups is needed because it
	// otherwise imports files that are already in the library again. It matches on
	// contents first, but then also on just the filename and size.
	args := []string{"import", "--verbose", "--no-progress", "--skip-dups", "--"}
	return append(args, files...)
}

// splitPoint returns how many files to take from the start of files. That is limit,
// or slightly more to keep files that differ only in their extension together.
// osxphotos makes one live photo out of an image and a video only if it gets both at
// once.
// The files must be in the order that groupByStem gives.
func splitPoint(files []string, limit int) int {
	n := min(limit, len(files))
	for n < len(files) && stem(files[n-1]) == stem(files[n]) {
		n++
	}
	return n
}

// stem returns a path without its extension.
func stem(path string) string { return strings.TrimSuffix(path, filepath.Ext(path)) }

// groupByStem moves files that differ only in their extension next to each other.
// Other names can sort between them, such as a.HEIC-edited.jpg between a.HEIC and a.MOV.
func groupByStem(files []string) {
	first := make(map[string]int)
	for i, f := range files {
		if _, ok := first[stem(f)]; !ok {
			first[stem(f)] = i
		}
	}
	slices.SortStableFunc(files, func(a, b string) int { return cmp.Compare(first[stem(a)], first[stem(b)]) })
}

// collectFiles returns the paths of the media files in inputDir, after applying the
// limit and date range. It reports whether the limit left files out, and warnings
// about other files that are not included.
func collectFiles(ctx context.Context, inputDir string, limit int, dateRange *daterange.DateRange) (files []string, limited bool, warnings []string, err error) {
	found, err := media.Scan(ctx, inputDir, media.IsSupportedFile)
	if err != nil {
		return nil, false, nil, err
	}
	for _, rel := range found.Files {
		if err := ctx.Err(); err != nil {
			return nil, false, nil, err
		}
		path := filepath.Join(inputDir, rel)
		if dateRange != nil {
			fileDate := mediadate.ResolveDate(path)
			if !fileDate.IsZero() && !dateRange.Contains(fileDate) {
				continue
			}
		}
		files = append(files, path)
	}
	groupByStem(files)
	if limit > 0 && len(files) > limit {
		n := splitPoint(files, limit)
		limited = n < len(files)
		files = files[:n]
	}
	return files, limited, found.Warnings(), nil
}

// osxphotos puts an emoji before any line that contains "error" or "warning",
// even in a filename, so these allow leading symbols.
var (
	importStartRe = regexp.MustCompile(`^\W*Importing (.+) \(\d+/\d+\)$`)
	importedRe    = regexp.MustCompile(`^\W*Imported (.+) with UUID \S+$`)
	matchRe       = regexp.MustCompile(`^\W*File .+ appears to be a duplicate of photos in the library: (.+)$`)
	duplicateRe   = regexp.MustCompile(`^\W*Skipping duplicate (.+)$`)
	importErrorRe = regexp.MustCompile(`^\W*Error importing file (.+)$`)
)

// importTracker records per-file results from osxphotos output.
//
// osxphotos imports related files, such as a live photo's image and video, as one
// group. It lists the whole group when it starts but names only the first file in
// the outcome, so the group has to be remembered to count every file.
type importTracker struct {
	log       *logging.Logger
	result    *transfer.Result
	estimator *transfer.Estimator
	dir       string   // directory being uploaded; files are reported relative to it
	files     []string // files passed to the current osxphotos run
	group     []string // relative paths of the files being imported
	match     string   // library items that the current file is a duplicate of
	unchecked int      // files skipped without being compared with the library
}

func (t *importTracker) handleLine(line string) {
	if m := importStartRe.FindStringSubmatch(line); m != nil {
		t.group = groupPaths(m[1], t.files, t.dir)
		t.match = ""
		t.log.Debug("osxphotos: %s", line)
		return
	}
	if m := importedRe.FindStringSubmatch(line); m != nil {
		for _, name := range t.takeGroup(m[1]) {
			t.result.RecordSuccess(0)
			t.logProgress("uploaded", name)
		}
		return
	}
	if m := matchRe.FindStringSubmatch(line); m != nil {
		t.match = m[1]
		t.log.Debug("osxphotos: %s", line)
		return
	}
	if m := duplicateRe.FindStringSubmatch(line); m != nil {
		t.recordDuplicate(t.takeGroup(m[1]))
		return
	}
	if m := importErrorRe.FindStringSubmatch(line); m != nil {
		t.log.Debug("osxphotos: %s", line)
		for _, name := range t.takeGroup(m[1]) {
			t.log.Error("osxphotos could not import %s", name)
			t.result.RecordError(name, "osxphotos could not import this file")
		}
		return
	}
	t.log.Debug("osxphotos: %s", line)
}

// recordDuplicate records a group that osxphotos skipped. osxphotos compares only
// the first file with the library, so the others may not be in it.
func (t *importTracker) recordDuplicate(group []string) {
	first := group[0]
	reason := "matches an item in the Photos library"
	if t.match != "" {
		reason = "matches " + t.match
	}
	t.match = ""
	t.result.RecordSkippedFile(first, reason)
	t.logProgress("already in Photos, skipped", fmt.Sprintf("%s (%s)", first, reason))

	for _, name := range group[1:] {
		t.unchecked++
		t.result.RecordSkippedFile(name, "not checked, skipped along with "+first)
		t.logProgress("not checked, skipped", fmt.Sprintf("%s (along with %s)", name, first))
	}
}

// finish ends the transfer. Unchecked files share one warning because importing a
// folder of live photos again would otherwise give one for every photo.
func (t *importTracker) finish() {
	if t.unchecked > 0 {
		t.result.Warnings = append(t.result.Warnings, transfer.ValidationWarning{
			Message: fmt.Sprintf("files skipped without being checked: %d. osxphotos compares only the first file "+
				"of a live photo or RAW+JPEG pair with the library, so these may be missing from Photos. "+
				"The report lists them as \"not checked\".", t.unchecked),
		})
	}
	t.result.Finish()
}

func (t *importTracker) logProgress(action, name string) {
	t.estimator.Tick()
	done := t.result.Succeeded + t.result.Skipped + t.result.Failed
	t.log.Info("[%d/%d] %s%s %s", done, t.result.Expected, t.estimator.Estimate(t.result.Expected-done), action, name)
}

// takeGroup returns and clears the current group. If the group is unknown, it
// returns just the name given in the outcome line.
func (t *importTracker) takeGroup(name string) []string {
	group := t.group
	t.group = nil
	if len(group) == 0 {
		return []string{name}
	}
	return group
}

// groupPaths splits a comma-separated list of paths and makes them relative to
// dir, since files in different subdirectories can share a name. It matches
// against the known files because filenames can contain commas themselves.
func groupPaths(list string, files []string, dir string) []string {
	var paths []string
	for list != "" {
		i := slices.IndexFunc(files, func(f string) bool {
			return list == f || strings.HasPrefix(list, f+", ")
		})
		if i < 0 {
			return paths
		}
		path, err := filepath.Rel(dir, files[i])
		if err != nil {
			path = files[i]
		}
		paths = append(paths, path)
		list = strings.TrimPrefix(list[len(files[i]):], ", ")
	}
	return paths
}
