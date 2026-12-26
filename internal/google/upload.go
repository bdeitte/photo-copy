package google

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/briandeitte/photo-copy/internal/daterange"
	"github.com/briandeitte/photo-copy/internal/media"
	"github.com/briandeitte/photo-copy/internal/mediadate"
	"github.com/briandeitte/photo-copy/internal/transfer"
)

const (
	defaultUploadURL      = "https://photoslibrary.googleapis.com/v1/uploads"
	defaultBatchCreateURL = "https://photoslibrary.googleapis.com/v1/mediaItems:batchCreate"
	defaultDailyLimit     = 10000
)

// uploadURL returns the Google Photos upload endpoint URL.
// Checks the struct field first, then env var, then default.
func (c *Client) uploadURL() string {
	if c.apiBaseURL != "" {
		return c.apiBaseURL + "/v1/uploads"
	}
	if base := os.Getenv("PHOTO_COPY_GOOGLE_API_URL"); base != "" {
		return base + "/v1/uploads"
	}
	return defaultUploadURL
}

// batchCreateURL returns the Google Photos batch create endpoint URL.
// Checks the struct field first, then env var, then default.
func (c *Client) batchCreateURL() string {
	if c.apiBaseURL != "" {
		return c.apiBaseURL + "/v1/mediaItems:batchCreate"
	}
	if base := os.Getenv("PHOTO_COPY_GOOGLE_API_URL"); base != "" {
		return base + "/v1/mediaItems:batchCreate"
	}
	return defaultBatchCreateURL
}

// maxPerRun returns how many files one run may upload.
func (c *Client) maxPerRun() int {
	if c.dailyLimit > 0 {
		return c.dailyLimit
	}
	return defaultDailyLimit
}

// Upload uploads all media files from inputDir to Google Photos.
func (c *Client) Upload(ctx context.Context, inputDir string, limit int, dateRange *daterange.DateRange) (*transfer.Result, error) {
	result := transfer.NewResult("google-photos", "upload", inputDir)

	found, err := media.Scan(ctx, inputDir, media.IsSupportedFile)
	if err != nil {
		return result, fmt.Errorf("collecting media files: %w", err)
	}
	result.AddWarnings(found.Warnings()...)
	files := found.Files

	c.log.Info("found %d media files in %s", len(files), inputDir)

	logPath := filepath.Join(inputDir, ".photo-copy-upload.log")
	uploaded, err := loadUploadLog(logPath)
	if err != nil {
		return result, fmt.Errorf("loading upload log: %w", err)
	}

	// Filter already uploaded files. A file that changed since then, or another
	// one that now has the same name, is uploaded.
	if len(uploaded) > 0 {
		c.log.Info("comparing files with the upload log (this may take a while)...")
	}
	var toUpload []string
	alreadyUploaded := 0
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		logged, ok := uploaded[f]
		if ok && !logged.matches(ctx, filepath.Join(inputDir, f)) {
			c.log.Info("%s changed after it was uploaded, uploading it again", f)
			ok = false
		}
		if ok {
			alreadyUploaded++
		} else {
			toUpload = append(toUpload, f)
		}
	}

	// Filter by date range
	dateFiltered := 0
	if dateRange != nil {
		var filtered []string
		for _, relPath := range toUpload {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			fullPath := filepath.Join(inputDir, relPath)
			fileDate := mediadate.ResolveDate(fullPath)
			switch {
			case fileDate.IsZero():
				c.log.Info("including %s despite date range filter: no date available", filepath.Base(relPath))
				filtered = append(filtered, relPath)
			case dateRange.Contains(fileDate):
				filtered = append(filtered, relPath)
			default:
				dateFiltered++
				c.log.Debug("skipping %s: date %s outside range", filepath.Base(relPath), fileDate.Format("2006-01-02"))
			}
		}
		if dateFiltered > 0 {
			c.log.Info("filtered %d files outside date range", dateFiltered)
			result.RecordSkip(dateFiltered)
		}
		toUpload = filtered
	}

	if err := ctx.Err(); err != nil {
		result.Finish()
		return result, err
	}

	result.RecordSkip(alreadyUploaded)
	if len(toUpload) == 0 {
		if len(files) == 0 {
			c.log.Info("no supported media files found in %s", inputDir)
		} else {
			c.log.Info("nothing to upload: %d files already uploaded, %d outside date range", alreadyUploaded, dateFiltered)
		}
		result.Expected = len(files)
		result.Finish()
		return result, nil
	}

	if limit > 0 && len(toUpload) > limit {
		c.log.Info("limiting upload to %d files (--limit flag)", limit)
		toUpload = toUpload[:limit]
		result.Limited = true
	}

	if left := len(toUpload) - c.maxPerRun(); left > 0 {
		c.log.Info("limiting upload to %d files (daily limit)", c.maxPerRun())
		toUpload = toUpload[:c.maxPerRun()]
		result.AddWarnings(fmt.Sprintf("files not uploaded because Google Photos allows only %d a day: %d. Run this command again tomorrow to upload them.",
			c.maxPerRun(), left))
	}

	result.Expected = len(toUpload) + alreadyUploaded + dateFiltered

	// Log subdirectories after all filtering is done
	seenDirs := make(map[string]bool)
	for _, f := range toUpload {
		dir := filepath.Dir(f)
		if dir != "." && !seenDirs[dir] {
			seenDirs[dir] = true
			c.log.Info("uploading files from subdirectory: %s", dir)
		}
	}

	c.log.Info("uploading %d files (%d already uploaded)", len(toUpload), alreadyUploaded)
	estimator := transfer.NewEstimator()

	for i, relPath := range toUpload {
		if err := ctx.Err(); err != nil {
			result.Finish()
			return result, err
		}

		filename := filepath.Base(relPath)
		fullPath := filepath.Join(inputDir, relPath)
		dateStr := ""
		if fileDate := mediadate.ResolveDate(fullPath); !fileDate.IsZero() {
			dateStr = fmt.Sprintf(" (%s)", fileDate.Format("2006-01-02"))
		}
		c.log.Info("[%d/%d] %suploading %s%s", i+1, len(toUpload), estimator.Estimate(len(toUpload)-(i+1)), relPath, dateStr)
		c.log.Debug("reading file: %s", fullPath)

		uploadToken, file, err := c.uploadBytes(ctx, fullPath, filename)
		if err != nil {
			if ctx.Err() != nil {
				result.Finish()
				return result, ctx.Err()
			}
			if errors.Is(err, errTokenExpired) {
				result.Finish()
				return result, err
			}
			result.RecordError(relPath, err.Error())
			c.log.Error("upload failed for %s: %v", relPath, err)
			estimator.Tick()
			continue
		}

		c.log.Debug("got upload token for %s, creating media item", relPath)
		if err := c.createMediaItem(ctx, uploadToken, filename); err != nil {
			if ctx.Err() != nil {
				result.Finish()
				return result, ctx.Err()
			}
			if errors.Is(err, errTokenExpired) {
				result.Finish()
				return result, err
			}
			result.RecordError(relPath, err.Error())
			c.log.Error("create media item failed for %s: %v", relPath, err)
			estimator.Tick()
			continue
		}

		if err := appendUploadLog(logPath, relPath, file); err != nil {
			c.log.Error("failed to update upload log: %v", err)
		}
		result.RecordSuccess(file.size)
		c.log.Debug("successfully uploaded %s", relPath)
		estimator.Tick()
	}

	result.Finish()
	return result, nil
}

// uploadBytes uploads raw file bytes and returns an upload token and what was
// uploaded.
func (c *Client) uploadBytes(ctx context.Context, filePath, filename string) (token string, file uploadedFile, err error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", uploadedFile{}, fmt.Errorf("reading file: %w", err)
	}

	resp, err := c.retryableDo(ctx, func() (*http.Request, error) {
		req, err := http.NewRequest("POST", c.uploadURL(), bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("creating request: %w", err)
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Goog-Upload-File-Name", filename)
		req.Header.Set("X-Goog-Upload-Protocol", "raw")
		return req, nil
	})
	if err != nil {
		return "", uploadedFile{}, fmt.Errorf("upload request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", uploadedFile{}, fmt.Errorf("reading response: %w", err)
	}
	c.log.Debug("upload response body: %s", string(body))

	if resp.StatusCode != http.StatusOK {
		return "", uploadedFile{}, fmt.Errorf("upload failed with status %d: %s", resp.StatusCode, string(body))
	}

	file = uploadedFile{size: int64(len(data)), sha256: fmt.Sprintf("%x", sha256.Sum256(data))}
	return string(body), file, nil
}

// createMediaItem creates a media item in Google Photos from an upload token. It sets
// no description, because that field is for text that people write.
func (c *Client) createMediaItem(ctx context.Context, uploadToken, filename string) error {
	payload := map[string]any{
		"newMediaItems": []map[string]any{
			{
				"simpleMediaItem": map[string]string{
					"uploadToken": uploadToken,
					"fileName":    filename,
				},
			},
		},
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshaling request: %w", err)
	}
	c.log.Debug("createMediaItem request body: %s", string(data))

	resp, err := c.retryableDo(ctx, func() (*http.Request, error) {
		req, err := http.NewRequest("POST", c.batchCreateURL(), bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("creating request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return fmt.Errorf("create request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response: %w", err)
	}
	c.log.Debug("createMediaItem response body: %s", string(body))

	// 207 Multi-Status carries per-item results in the same format as 200.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusMultiStatus {
		return fmt.Errorf("create failed with status %d: %s", resp.StatusCode, string(body))
	}

	return checkMediaItemCreated(body)
}

// batchCreateResponse is the part of the mediaItems:batchCreate response needed
// to tell whether each item was created.
type batchCreateResponse struct {
	NewMediaItemResults []struct {
		Status struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"status"`
	} `json:"newMediaItemResults"`
}

// checkMediaItemCreated returns an error unless the response confirms the item
// was created. Google reports per-item failures inside a successful HTTP
// response, so the HTTP status alone is not enough.
func checkMediaItemCreated(body []byte) error {
	var parsed batchCreateResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Errorf("decoding create response: %w", err)
	}
	if len(parsed.NewMediaItemResults) == 0 {
		return fmt.Errorf("Google Photos did not confirm the item was created: %s", string(body)) //nolint:staticcheck // proper noun
	}
	for _, r := range parsed.NewMediaItemResults {
		if r.Status.Code != 0 {
			return fmt.Errorf("Google Photos rejected the item: %s (code %d)", r.Status.Message, r.Status.Code) //nolint:staticcheck // proper noun
		}
	}
	return nil
}

// uploadedFile identifies the contents of an uploaded file.
type uploadedFile struct {
	size   int64  // unknownSize if an earlier version logged only the path
	sha256 string // empty if an earlier version logged only the path and size
}

const unknownSize = -1

// matches reports whether the file at path still has the contents that were uploaded,
// as far as the log can tell. It reads the whole file, because a different photo can
// have the same size and modification time.
func (u uploadedFile) matches(ctx context.Context, path string) bool {
	if u.size == unknownSize {
		return true
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != u.size {
		return false
	}
	if u.sha256 == "" {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	if _, err := copyWithContext(ctx, hash, f); err != nil {
		return false
	}
	return fmt.Sprintf("%x", hash.Sum(nil)) == u.sha256
}

// uploadLogRe matches an upload log line: path, size and SHA-256, separated by tabs.
// Earlier versions logged only the path, only the path and size, or also a modification
// time before the checksum, which is ignored. The path ends with a file extension, so it
// cannot be confused with the numbers after it.
var uploadLogRe = regexp.MustCompile(`^(.*?)\t(\d+)(?:\t-?\d+)?(?:\t([0-9a-f]{64}))?$`)

// loadUploadLog reads the upload log and returns the uploaded files by relative path.
func loadUploadLog(path string) (map[string]uploadedFile, error) {
	result := make(map[string]uploadedFile)

	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return result, nil
		}
		return nil, fmt.Errorf("opening upload log: %w", err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		m := uploadLogRe.FindStringSubmatch(line)
		if m == nil {
			if line = strings.TrimSpace(line); line != "" {
				result[line] = uploadedFile{size: unknownSize}
			}
			continue
		}
		size, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("reading upload log: %w", err)
		}
		result[m[1]] = uploadedFile{size: size, sha256: m[3]}
	}

	return result, scanner.Err()
}

// appendUploadLog adds an uploaded file to the upload log.
func appendUploadLog(path, filename string, file uploadedFile) (err error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("opening upload log: %w", err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	_, err = fmt.Fprintf(f, "%s\t%d\t%s\n", filename, file.size, file.sha256)
	return err
}
