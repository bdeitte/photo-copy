package icloud

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/briandeitte/photo-copy/internal/daterange"
	"github.com/briandeitte/photo-copy/internal/logging"
	"github.com/briandeitte/photo-copy/internal/transfer"
)

// Download downloads photos and videos from iCloud Photos via icloudpd.
func (c *Client) Download(ctx context.Context, outputDir string, limit int, dateRange *daterange.DateRange) (*transfer.Result, error) {
	result := transfer.NewResult("icloud", "download", outputDir)

	icloudpdPath, err := FindTool("icloudpd", "PHOTO_COPY_ICLOUDPD_PATH")
	if err != nil {
		return result, err
	}

	args := buildDownloadArgs(outputDir, c.cfg.AppleID, c.cfg.CookieDir, limit, dateRange)
	c.log.Debug("running: %s %s", icloudpdPath, strings.Join(args, " "))

	tracker := &downloadTracker{log: c.log, result: result}
	err = runTool(ctx, icloudpdPath, args, tracker.handleLine)
	tracker.finishPending()
	result.Finish()
	if errors.Is(err, context.Canceled) {
		return result, err
	}
	if err != nil && tracker.listing {
		return result, fmt.Errorf("icloudpd failed: %w", err)
	}
	if err != nil {
		return result, fmt.Errorf("icloudpd failed: %w (if authentication expired, run 'photo-copy config icloud' to re-authenticate)", err)
	}
	return result, nil
}

func buildDownloadArgs(outputDir, appleID, cookieDir string, limit int, dateRange *daterange.DateRange) []string {
	args := []string{
		"--directory", outputDir,
		"--username", appleID,
		"--cookie-directory", cookieDir,
		"--no-progress-bar",
		// downloadTracker needs the debug lines to see skipped and failed files.
		"--log-level", "debug",
	}

	if limit > 0 {
		args = append(args, "--recent", strconv.Itoa(limit))
	}

	// icloudpd reads these as local time, which matches how DateRange is parsed.
	if dateRange != nil && dateRange.After != nil {
		args = append(args, "--skip-created-before", dateRange.After.Format("2006-01-02"))
	}
	if dateRange != nil && dateRange.Before != nil {
		// icloudpd keeps files created exactly at this time, but Before is exclusive.
		last := dateRange.Before.Add(-time.Microsecond)
		args = append(args, "--skip-created-after", last.Format("2006-01-02T15:04:05.000000"))
	}

	return args
}

var (
	// icloudpdLogRe splits a log line into its level and message.
	icloudpdLogRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} ([A-Z]+)\s+(.*)$`)

	// listingRe matches the first line icloudpd logs once it has signed in.
	listingRe        = regexp.MustCompile(`^Looking up all `)
	downloadStartRe  = regexp.MustCompile(`^Downloading (.+)\.\.\.$`)
	downloadedRe     = regexp.MustCompile(`^Downloaded (.+)$`)
	alreadyExistsRe  = regexp.MustCompile(`^(.+) already exists$`)
	missingVersionRe = regexp.MustCompile(`size does not exist for (.+)\. Skipping\.\.\.$`)
)

// downloadTracker records per-file results from icloudpd's log.
//
// icloudpd logs "Downloading X..." before each file and "Downloaded X" only if
// it succeeded. A file with no "Downloaded" line before the next file starts has
// failed, whatever error was logged for it.
type downloadTracker struct {
	log       *logging.Logger
	result    *transfer.Result
	pending   string // file being downloaded; empty if none
	lastError string // last error logged for the pending file
	listing   bool   // whether icloudpd got past signing in
}

func (d *downloadTracker) handleLine(line string) {
	m := icloudpdLogRe.FindStringSubmatch(line)
	if m == nil {
		d.log.Debug("icloudpd: %s", line)
		return
	}

	level, message := m[1], m[2]
	switch level {
	case "DEBUG":
		d.handleDebug(message)
	case "INFO":
		if m := downloadedRe.FindStringSubmatch(message); m != nil {
			d.pending = ""
			d.result.RecordSuccess(0)
			d.log.Info("[%d] downloaded %s", d.result.Succeeded, m[1])
			return
		}
		d.log.Info("icloudpd: %s", message)
	case "WARNING":
		d.log.Info("icloudpd: warning: %s", message)
	default:
		d.log.Error("icloudpd: %s", message)
		if m := missingVersionRe.FindStringSubmatch(message); m != nil {
			d.finishPending()
			d.result.RecordError(m[1], message)
			return
		}
		d.lastError = message
	}
}

func (d *downloadTracker) handleDebug(message string) {
	d.log.Debug("icloudpd: %s", message)
	if listingRe.MatchString(message) {
		d.listing = true
		return
	}
	if m := downloadStartRe.FindStringSubmatch(message); m != nil {
		d.finishPending()
		d.pending = m[1]
		d.lastError = ""
		return
	}
	if alreadyExistsRe.MatchString(message) {
		d.finishPending()
		d.result.RecordSkip(1)
	}
}

// finishPending records the pending file, if any, as failed.
func (d *downloadTracker) finishPending() {
	if d.pending == "" {
		return
	}
	reason := d.lastError
	if reason == "" {
		reason = "icloudpd did not finish this file"
	}
	d.result.RecordError(filepath.Base(d.pending), reason)
	d.pending = ""
}
