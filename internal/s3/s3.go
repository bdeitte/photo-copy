package s3

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/briandeitte/photo-copy/internal/config"
	"github.com/briandeitte/photo-copy/internal/daterange"
	"github.com/briandeitte/photo-copy/internal/logging"
	"github.com/briandeitte/photo-copy/internal/media"
	"github.com/briandeitte/photo-copy/internal/transfer"
)

type Client struct {
	cfg          *config.S3Config
	log          *logging.Logger
	newEstimator func() *transfer.Estimator // overridable for tests; defaults to transfer.NewEstimator

	// Overwrite allows a transfer to replace files that already exist at the
	// destination with different contents. By default they are reported as errors.
	Overwrite bool
}

// rcloneSetup holds the paths resolved during shared rclone preparation.
type rcloneSetup struct {
	binaryPath string
	configPath string
}

// prepareRclone discovers the rclone binary and writes a temporary config file.
// The caller must remove configPath when done.
func (c *Client) prepareRclone() (*rcloneSetup, error) {
	binDir, err := rcloneBinDir()
	if err != nil {
		return nil, err
	}
	rclonePath, err := findRcloneBinary(binDir)
	if err != nil {
		return nil, err
	}
	configPath, err := writeRcloneConfig(c.cfg.AccessKeyID, c.cfg.SecretAccessKey, c.cfg.Region)
	if err != nil {
		return nil, err
	}
	return &rcloneSetup{binaryPath: rclonePath, configPath: configPath}, nil
}

// buildFilterArgs combines media include flags and date range flags.
func buildFilterArgs(mediaOnly bool, dr *daterange.DateRange) []string {
	var flags []string
	if mediaOnly {
		flags = append(flags, buildMediaIncludeFlags()...)
	}
	dateFlags := buildDateRangeFlags(dr)
	flags = append(flags, dateFlags...)
	return flags
}

// conflictFlags returns the flags that keep rclone from replacing a file that has
// different contents at the destination. Without them a different photo with the
// same name, or an edited local copy, would be replaced without notice.
func (c *Client) conflictFlags() []string {
	if c.Overwrite {
		return nil
	}
	// --no-update-modtime keeps files that differ only in their modification time
	// from being treated as conflicts.
	return []string{"--immutable", "--no-update-modtime"}
}

func NewClient(cfg *config.S3Config, log *logging.Logger) *Client {
	return &Client{cfg: cfg, log: log, newEstimator: transfer.NewEstimator}
}

func (c *Client) Upload(ctx context.Context, inputDir, bucket, prefix string, mediaOnly bool, limit int, dateRange *daterange.DateRange, storageClass string) (*transfer.Result, error) {
	result := transfer.NewResult("s3", "upload", inputDir)

	setup, err := c.prepareRclone()
	if err != nil {
		return result, err
	}
	defer func() { _ = os.Remove(setup.configPath) }()

	if mediaOnly {
		// rclone reports an unreadable directory itself.
		found, err := media.Scan(ctx, inputDir, media.IsSupportedFile)
		if err != nil {
			c.log.Debug("looking for unsupported files: %v", err)
		} else {
			found.Links = nil // rclone reports these too
			result.AddWarnings(found.Warnings()...)
		}
	}

	filterFlags := buildFilterArgs(mediaOnly, dateRange)
	dateFlags := buildDateRangeFlags(dateRange)

	args := buildUploadArgs(setup.configPath, inputDir, bucket, prefix, storageClass)
	args = append(args, filterFlags...)

	if limit > 0 {
		filesFromPath, limited, err := c.buildFilesFrom(ctx, setup.binaryPath, setup.configPath, inputDir, args, limit)
		if err != nil {
			return result, fmt.Errorf("building file list for limit: %w", err)
		}
		result.Limited = limited
		if filesFromPath == "" {
			result.Finish()
			return result, nil
		}
		defer func() { _ = os.Remove(filesFromPath) }()
		// Replace include flags with --files-from (they're mutually exclusive in rclone)
		args = buildUploadArgs(setup.configPath, inputDir, bucket, prefix, storageClass)
		args = append(args, filesFromFlag, filesFromPath)
		if len(dateFlags) > 0 {
			args = append(args, dateFlags...)
		}
		filterFlags = []string{filesFromFlag, filesFromPath}
	}

	args = append(args, c.conflictFlags()...)

	c.log.Info("Counting local files...")
	total := c.countFiles(ctx, setup.binaryPath, setup.configPath, inputDir, filterFlags)
	if total > 0 {
		c.log.Info("Found %d files. Comparing with S3 destination (this may take a while)...", total)
	} else {
		c.log.Info("Comparing with S3 destination (this may take a while)...")
	}
	c.log.Debug("running: %s %s", setup.binaryPath, strings.Join(args, " "))
	_, err = c.runRcloneWithProgress(ctx, setup.binaryPath, args, total, "uploaded", result)
	result.Finish()
	return result, err
}

func (c *Client) Download(ctx context.Context, bucket, prefix, outputDir string, mediaOnly bool, limit int, dateRange *daterange.DateRange) (*transfer.Result, error) {
	result := transfer.NewResult("s3", "download", outputDir)
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return result, fmt.Errorf("creating output dir: %w", err)
	}

	setup, err := c.prepareRclone()
	if err != nil {
		return result, err
	}
	defer func() { _ = os.Remove(setup.configPath) }()

	src := "s3:" + bucket
	if prefix != "" {
		src += "/" + prefix
	}

	filterFlags := buildFilterArgs(mediaOnly, dateRange)
	dateFlags := buildDateRangeFlags(dateRange)

	args := buildDownloadArgs(setup.configPath, bucket, prefix, outputDir)
	args = append(args, filterFlags...)

	if limit > 0 {
		filesFromPath, limited, err := c.buildFilesFrom(ctx, setup.binaryPath, setup.configPath, src, args, limit)
		if err != nil {
			return result, fmt.Errorf("building file list for limit: %w", err)
		}
		result.Limited = limited
		if filesFromPath == "" {
			result.Finish()
			return result, nil
		}
		defer func() { _ = os.Remove(filesFromPath) }()
		// Replace include flags with --files-from (they're mutually exclusive in rclone)
		args = buildDownloadArgs(setup.configPath, bucket, prefix, outputDir)
		args = append(args, filesFromFlag, filesFromPath)
		if len(dateFlags) > 0 {
			args = append(args, dateFlags...)
		}
		filterFlags = []string{filesFromFlag, filesFromPath}
	}

	// Detect and restore Glacier objects
	var notRestored []transfer.FileError
	glacierFiles, detectErr := detectGlacierFiles(ctx, setup.binaryPath, setup.configPath, src, filterFlags)
	if detectErr != nil {
		return result, detectErr
	}
	if len(glacierFiles) > 0 {
		needRestore, filterErr := filterOutExisting(glacierFiles, outputDir)
		if filterErr != nil {
			return result, filterErr
		}
		if len(needRestore) > 0 {
			c.log.Info("Initiating Glacier restore for %d files (Bulk tier, ~5-12 hours)...", len(needRestore))
			var restoreErr error
			notRestored, restoreErr = initiateRestore(ctx, setup.binaryPath, setup.configPath, src, needRestore, c.log)
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			if restoreErr != nil {
				for _, file := range needRestore {
					notRestored = append(notRestored, transfer.FileError{File: file, Reason: "Glacier restore request failed"})
				}
				c.log.Error("restore request failed: %v", restoreErr)
			}
			if len(notRestored) > 0 {
				c.log.Info("Continuing with download — already-restored files will still be downloaded")
			}
		}
	}

	args = append(args, c.conflictFlags()...)

	c.log.Info("Counting remote files...")
	total := c.countFiles(ctx, setup.binaryPath, setup.configPath, src, filterFlags)
	if total > 0 {
		c.log.Info("Found %d files. Comparing with local directory (this may take a while)...", total)
	} else {
		c.log.Info("Comparing with local directory (this may take a while)...")
	}
	c.log.Debug("running: %s %s", setup.binaryPath, strings.Join(args, " "))
	// ScanDir counts the files on disk, so take only the failures from this result.
	copied := transfer.NewResult("s3", "download", outputDir)
	pending, err := c.runRcloneWithProgress(ctx, setup.binaryPath, args, total, "downloaded", copied)
	result.Failed = copied.Failed
	result.Errors = copied.Errors
	result.Warnings = copied.Warnings

	// A file that was not restored can still be downloaded if it was restored before.
	refused := 0
	for _, f := range notRestored {
		_, statErr := os.Stat(filepath.Join(outputDir, f.File))
		alreadyFailed := slices.ContainsFunc(copied.Errors, func(e transfer.FileError) bool { return e.File == f.File })
		if statErr == nil || alreadyFailed {
			continue
		}
		refused++
		result.RecordError(f.File, f.Reason)
		delete(pending, f.File)
	}
	result.Restoring = len(pending)
	if refused > 0 && err == nil {
		err = fmt.Errorf("restore request failed and %d files could not be downloaded from Glacier; the first is %s: %s",
			refused, result.Errors[len(result.Errors)-refused].File, result.Errors[len(result.Errors)-refused].Reason)
	}
	if result.Restoring > 0 {
		c.log.Info("%d files still restoring from Glacier — re-run this command in a few hours", result.Restoring)
	}
	result.Finish()
	if scanErr := result.ScanDir(); scanErr != nil {
		c.log.Debug("scanning directory: %v", scanErr)
	}
	return result, err
}

// filesFromFlag names a file that lists the files to transfer. The plain
// --files-from ignores names that start with "#" or ";".
const filesFromFlag = "--files-from-raw"

// rcloneLogEntry represents a single JSON log line from rclone --use-json-log.
type rcloneLogEntry struct {
	Level  string `json:"level"`
	Msg    string `json:"msg"`
	Object string `json:"object"`
}

// conflictMessage explains why a file was not copied; see Client.Overwrite.
const conflictMessage = "a file with this name but different contents already exists at the destination, so it was not copied (use --overwrite to replace it)"

// runRcloneWithProgress runs rclone and logs its progress. Copied and failed files
// are recorded in result, which can be nil. It returns the set of files that are still
// in Glacier.
func (c *Client) runRcloneWithProgress(ctx context.Context, rclonePath string, args []string, total int, verb string, result *transfer.Result) (glacierPending map[string]bool, err error) {
	cmd := exec.CommandContext(ctx, rclonePath, args...)
	cmd.Stdout = os.Stdout

	stderr, pipeErr := cmd.StderrPipe()
	if pipeErr != nil {
		return nil, fmt.Errorf("creating stderr pipe: %w", pipeErr)
	}

	if startErr := cmd.Start(); startErr != nil {
		return nil, fmt.Errorf("starting rclone: %w", startErr)
	}

	estimator := c.newEstimator()
	copied := 0
	var lastError string
	var nonGlacierErrors int
	// rclone retries failed files, so an object can be logged more than once.
	glacierPending = make(map[string]bool)
	failed := make(map[string]string) // object -> last error
	var failedOrder []string
	links := make(map[string]bool)
	defer func() {
		if result == nil {
			return
		}
		for _, object := range failedOrder {
			if reason, ok := failed[object]; ok {
				result.RecordError(object, reason)
				delete(failed, object)
			}
		}
		if len(links) > 0 {
			result.Warnings = append(result.Warnings, transfer.ValidationWarning{
				Message: fmt.Sprintf("symbolic links were not followed, so what they point to was not copied: %s",
					strings.Join(slices.Sorted(maps.Keys(links)), ", ")),
			})
		}
	}()
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(make([]byte, 0, bufio.MaxScanTokenSize), 1024*1024) // 1MB max line
	for scanner.Scan() {
		line := scanner.Text()

		var entry rcloneLogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			// Not JSON — pass through as-is
			c.log.Debug("rclone: %s", line)
			nonGlacierErrors++
			if lastError == "" {
				lastError = line // preserve first non-JSON line for error reporting
			}
			continue
		}

		if entry.Level == "error" || entry.Level == "warning" {
			if isGlacierError(entry.Msg) {
				// "Attempt 1/3 failed ..." repeats the error of a file.
				key := cmp.Or(entry.Object, entry.Msg)
				if !strings.HasPrefix(entry.Msg, "Attempt ") {
					glacierPending[key] = true
				}
				c.log.Debug("glacier restore pending: %s", entry.Object)
				continue
			}
			if entry.Object != "" && entry.Level == "error" {
				if strings.Contains(entry.Msg, "immutable file modified") {
					entry.Msg = conflictMessage
				}
				if _, ok := failed[entry.Object]; !ok {
					failedOrder = append(failedOrder, entry.Object)
				}
				failed[entry.Object] = entry.Msg
				entry.Msg = entry.Object + ": " + entry.Msg
			}
			c.log.Error("rclone: %s", entry.Msg)
			// This line follows the actual errors and says nothing about them.
			if !strings.HasPrefix(entry.Msg, "Can't retry any of the errors") {
				lastError = entry.Msg
			}
			nonGlacierErrors++
			continue
		}

		if strings.HasPrefix(entry.Msg, "Can't follow symlink") {
			links[entry.Object] = true
		}
		if !strings.HasPrefix(entry.Msg, "Copied") {
			c.log.Debug("rclone: %s", entry.Msg)
			continue
		}

		copied++
		delete(failed, entry.Object)
		if copied == 1 {
			// Anchor the estimator clock to the first completed copy so the
			// rclone scan/compare phase is excluded from the per-item average.
			// Skip Tick() for this event: its transfer duration is unknown
			// because it overlapped with the scan phase. Only Start() is
			// called so the clock is reanchored without counting a data point.
			estimator.Start()
		} else {
			estimator.Tick()
		}
		if result != nil {
			result.RecordSuccess(0)
		}
		filename := filepath.Base(entry.Object)
		if total > 0 {
			remaining := total - copied
			c.log.Info("[%d/%d] %s%s %s", copied, total, estimator.Estimate(remaining), verb, filename)
		} else {
			c.log.Info("[%d] %s%s %s", copied, estimator.Estimate(0), verb, filename)
		}
	}

	if scanErr := scanner.Err(); scanErr != nil {
		_ = cmd.Wait()
		return nil, fmt.Errorf("reading rclone output: %w", scanErr)
	}

	if waitErr := cmd.Wait(); waitErr != nil {
		if len(glacierPending) > 0 && nonGlacierErrors == 0 && ctx.Err() == nil {
			// All errors were glacier-related and context wasn't cancelled — not a real failure
			return glacierPending, nil
		}
		if lastError != "" {
			return glacierPending, fmt.Errorf("rclone failed (%w): %s", waitErr, lastError)
		}
		return glacierPending, fmt.Errorf("rclone failed: %w", waitErr)
	}
	return glacierPending, nil
}

// countFiles counts source files for progress tracking.
// When a files-from path is present in the args, it counts lines in that file directly.
// Otherwise it runs "rclone lsf" with the appropriate filter flags.
// Returns 0 on error (progress will show [X] instead of [X/Total]).
func (c *Client) countFiles(ctx context.Context, rclonePath, configPath, source string, filterFlags []string) int {
	// If we have a list of files, count its lines directly
	for i, f := range filterFlags {
		if f == filesFromFlag && i+1 < len(filterFlags) {
			return countLinesInFile(filterFlags[i+1])
		}
	}

	lsfArgs := []string{"lsf", source, "--config", configPath, "--files-only", "-R"}
	lsfArgs = append(lsfArgs, filterFlags...)

	c.log.Debug("counting files: %s %s", rclonePath, strings.Join(lsfArgs, " "))
	cmd := exec.CommandContext(ctx, rclonePath, lsfArgs...)
	out, err := cmd.Output()
	if err != nil {
		c.log.Debug("counting files failed: %v", err)
		return 0
	}

	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

// countLinesInFile counts non-empty lines in a file.
func countLinesInFile(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			count++
		}
	}
	return count
}

func buildUploadArgs(configPath, inputDir, bucket, prefix, storageClass string) []string {
	dest := "s3:" + bucket
	if prefix != "" {
		dest += "/" + prefix
	}

	args := []string{
		"copy", inputDir, dest,
		"--config", configPath,
		"-v", "--use-json-log", "--stats", "0",
	}
	if storageClass != "" {
		args = append(args, "--s3-storage-class", storageClass)
	}
	return args
}

func buildDownloadArgs(configPath, bucket, prefix, outputDir string) []string {
	src := "s3:" + bucket
	if prefix != "" {
		src += "/" + prefix
	}

	return []string{
		"copy", src, outputDir,
		"--config", configPath,
		"-v", "--use-json-log", "--stats", "0",
	}
}

// buildFilesFrom runs "rclone lsf" on the source to list files, takes the first `limit` entries,
// writes them to a temp file, and returns the path. The caller must remove the file when done.
func (c *Client) buildFilesFrom(ctx context.Context, rclonePath, configPath, source string, copyArgs []string, limit int) (path string, limited bool, err error) {
	// Build lsf args, carrying over any --include and --min-age/--max-age filters from the copy args
	lsfArgs := []string{"lsf", source, "--config", configPath, "--files-only", "-R"}
	for i := 0; i < len(copyArgs); i++ {
		switch copyArgs[i] {
		case "--include":
			if i+1 < len(copyArgs) {
				lsfArgs = append(lsfArgs, "--include", copyArgs[i+1])
				i++
			}
		case "--ignore-case":
			lsfArgs = append(lsfArgs, copyArgs[i])
		case "--min-age", "--max-age":
			if i+1 < len(copyArgs) {
				lsfArgs = append(lsfArgs, copyArgs[i], copyArgs[i+1])
				i++
			}
		}
	}

	c.log.Debug("listing files: %s %s", rclonePath, strings.Join(lsfArgs, " "))
	cmd := exec.CommandContext(ctx, rclonePath, lsfArgs...)
	out, err := cmd.Output()
	if err != nil {
		return "", false, fmt.Errorf("rclone lsf failed: %w", err)
	}

	// Names can start or end with a space.
	trimmed := strings.Trim(string(out), "\r\n")
	if trimmed == "" {
		c.log.Info("no files found to transfer")
		return "", false, nil
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) > limit {
		c.log.Info("limiting transfer to %d of %d files", limit, len(lines))
		lines = lines[:limit]
		limited = true
	} else {
		c.log.Debug("found %d files (within limit of %d)", len(lines), limit)
	}

	f, err := os.CreateTemp("", "photo-copy-files-from-*.txt")
	if err != nil {
		return "", false, err
	}
	_, err = f.WriteString(strings.Join(lines, "\n") + "\n")
	if cerr := f.Close(); cerr != nil && err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", false, err
	}

	return f.Name(), limited, nil
}

// buildDateRangeFlags converts a DateRange into rclone --min-age/--max-age flags.
func buildDateRangeFlags(dr *daterange.DateRange) []string {
	if dr == nil {
		return nil
	}
	var flags []string
	if dr.After != nil {
		// --max-age = "files no older than" = our After bound
		flags = append(flags, "--max-age", dr.After.Format("2006-01-02"))
	}
	if dr.Before != nil {
		// --min-age = "files at least this old" = our Before bound
		// dr.Before is already start of next day (exclusive), which is exactly what
		// rclone needs: --min-age 2024-01-01 includes files from 2023-12-31
		flags = append(flags, "--min-age", dr.Before.Format("2006-01-02"))
	}
	return flags
}

func buildMediaIncludeFlags() []string {
	// --ignore-case is a global rclone flag that applies to all --include patterns.
	flags := []string{"--ignore-case"}
	for _, ext := range media.SupportedExtensions() {
		flags = append(flags, "--include", "*"+ext)
	}
	return flags
}
