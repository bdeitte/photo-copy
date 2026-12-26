package s3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/briandeitte/photo-copy/internal/logging"
	"github.com/briandeitte/photo-copy/internal/transfer"
)

// isGlacierError returns true if the rclone error message indicates
// the object is in Glacier and needs restore before download.
func isGlacierError(msg string) bool {
	return strings.Contains(msg, "GLACIER, restore first")
}

// parseStorageClasses parses "rclone lsf --format pT" output and returns
// the paths of objects in GLACIER or DEEP_ARCHIVE storage classes.
// Output format is "path;STORAGE_CLASS" per line.
func parseStorageClasses(output string) []string {
	trimmed := strings.Trim(output, "\r\n")
	if trimmed == "" {
		return nil
	}
	var glacier []string
	for _, line := range strings.Split(trimmed, "\n") {
		// Split on the last semicolon — S3 keys can contain semicolons
		idx := strings.LastIndex(line, ";")
		if idx < 0 {
			continue
		}
		path := line[:idx]
		class := strings.TrimSpace(line[idx+1:])
		if class == "GLACIER" || class == "DEEP_ARCHIVE" {
			glacier = append(glacier, path)
		}
	}
	return glacier
}

// filterOutExisting removes files that already exist in the output directory.
// This avoids initiating restore for files already downloaded.
// Returns an error if a non-NotExist filesystem error is encountered.
func filterOutExisting(files []string, outputDir string) ([]string, error) {
	var missing []string
	for _, f := range files {
		_, err := os.Stat(filepath.Join(outputDir, f))
		if err == nil {
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("checking %s: %w", f, err)
		}
		missing = append(missing, f)
	}
	return missing, nil
}

// detectGlacierFiles runs "rclone lsf --format pT" to identify objects
// in GLACIER or DEEP_ARCHIVE storage classes. Returns their relative paths.
// Returns an error on listing failure (auth, config, context cancellation).
func detectGlacierFiles(ctx context.Context, rclonePath, configPath, source string, filterFlags []string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := []string{"lsf", source, "--config", configPath, "--files-only", "-R", "--format", "pT"}
	args = append(args, filterFlags...)

	cmd := exec.CommandContext(ctx, rclonePath, args...)
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Include stderr from the exit error for diagnostics
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("listing storage classes: %w\n%s", err, string(exitErr.Stderr))
		}
		return nil, fmt.Errorf("listing storage classes: %w", err)
	}
	return parseStorageClasses(string(out)), nil
}

// initiateRestore calls "rclone backend restore" to begin Glacier restore
// for the specified files. Uses Bulk tier and 7-day lifetime.
// The files list contains relative paths that need restore. It returns the files that
// S3 refused to restore, or an error if the whole request failed.
func initiateRestore(ctx context.Context, rclonePath, configPath, source string, files []string, log *logging.Logger) ([]transfer.FileError, error) {
	// Write file list to a temp file
	f, err := os.CreateTemp("", "photo-copy-restore-*.txt")
	if err != nil {
		return nil, fmt.Errorf("creating restore file list: %w", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()

	_, writeErr := f.WriteString(strings.Join(files, "\n") + "\n")
	if closeErr := f.Close(); closeErr != nil && writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		return nil, fmt.Errorf("writing restore file list: %w", writeErr)
	}

	args := []string{"backend", "restore", source, "--config", configPath, "-o", "priority=Bulk", "-o", "lifetime=7", filesFromFlag, f.Name()}

	log.Debug("initiating restore: %s %s", rclonePath, strings.Join(args, " "))
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, rclonePath, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("rclone backend restore failed: %w\n%s", err, stderr.String())
	}
	return refusedRestores(out)
}

// refusedRestores returns the objects that S3 refused to restore. rclone reports that
// per object in its output and still exits successfully.
func refusedRestores(output []byte) ([]transfer.FileError, error) {
	if len(bytes.TrimSpace(output)) == 0 {
		return nil, nil
	}
	var objects []struct {
		Status string
		Remote string
	}
	if err := json.Unmarshal(output, &objects); err != nil {
		return nil, fmt.Errorf("reading restore results: %w", err)
	}
	var refused []transfer.FileError
	for _, o := range objects {
		// A restore that an earlier run started is not a problem.
		if o.Status != "OK" && !strings.Contains(o.Status, "RestoreAlreadyInProgress") {
			refused = append(refused, transfer.FileError{File: o.Remote, Reason: "Glacier restore refused: " + o.Status})
		}
	}
	return refused, nil
}
