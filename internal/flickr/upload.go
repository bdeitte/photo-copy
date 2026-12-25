package flickr

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/briandeitte/photo-copy/internal/daterange"
	"github.com/briandeitte/photo-copy/internal/media"
	"github.com/briandeitte/photo-copy/internal/mediadate"
	"github.com/briandeitte/photo-copy/internal/transfer"
)

// Upload uploads media files from inputDir to Flickr.
func (c *Client) Upload(ctx context.Context, inputDir string, limit int, dateRange *daterange.DateRange) (*transfer.Result, error) {
	c.log.Debug("starting Flickr upload from %s", inputDir)
	result := transfer.NewResult("flickr", "upload", inputDir)

	var files []string
	seenDirs := make(map[string]bool)
	err := filepath.WalkDir(inputDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if media.IsSupportedFile(d.Name()) {
			rel, relErr := filepath.Rel(inputDir, path)
			if relErr != nil {
				return fmt.Errorf("computing relative path: %w", relErr)
			}
			dir := filepath.Dir(rel)
			if dir != "." && !seenDirs[dir] {
				seenDirs[dir] = true
				c.log.Info("uploading files from subdirectory: %s", dir)
			}
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return result, fmt.Errorf("scanning input dir: %w", err)
	}

	if len(files) == 0 {
		c.log.Info("no supported media files found in %s", inputDir)
		result.Finish()
		return result, nil
	}

	// Filter by date range (before applying limit)
	if dateRange != nil {
		var filtered []string
		dateFiltered := 0
		for _, relPath := range files {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			filePath := filepath.Join(inputDir, relPath)
			fileDate := mediadate.ResolveDate(filePath)
			switch {
			case fileDate.IsZero():
				c.log.Info("including %s despite date range filter: no date available", relPath)
				filtered = append(filtered, relPath)
			case dateRange.Contains(fileDate):
				filtered = append(filtered, relPath)
			default:
				dateFiltered++
				c.log.Debug("skipping %s: date %s outside range", relPath, fileDate.Format("2006-01-02"))
			}
		}
		if dateFiltered > 0 {
			c.log.Info("filtered %d files outside date range", dateFiltered)
			result.RecordSkip(dateFiltered)
		}
		files = filtered
	}

	if len(files) == 0 {
		c.log.Info("no supported media files found in %s (after filtering)", inputDir)
		result.Finish()
		return result, nil
	}

	if limit > 0 && len(files) > limit {
		c.log.Info("limiting upload to %d of %d files", limit, len(files))
		files = files[:limit]
	}

	result.Expected = len(files)
	c.log.Info("found %d media files to upload", len(files))
	estimator := transfer.NewEstimator()

	consecutiveFailures := 0
	for i, relPath := range files {
		select {
		case <-ctx.Done():
			result.Finish()
			return result, ctx.Err()
		default:
		}

		fullPath := filepath.Join(inputDir, relPath)
		if err := c.uploadFile(ctx, fullPath); err != nil {
			result.RecordError(relPath, err.Error())
			estimator.Tick()
			remaining := len(files) - (i + 1)
			c.log.Error("[%d/%d] %suploading %s: %v", i+1, len(files), estimator.Estimate(remaining), relPath, err)
			consecutiveFailures++
			if consecutiveFailures >= maxConsecutiveFailures {
				c.log.Error("aborting: %d consecutive upload failures", consecutiveFailures)
				result.Finish()
				// Uploads have no resume log, so say where to continue from.
				firstFailed := files[i+1-consecutiveFailures]
				return result, fmt.Errorf("aborted after %d consecutive upload failures starting at %s; the remaining %d files were not tried",
					consecutiveFailures, firstFailed, remaining)
			}
			continue
		}

		consecutiveFailures = 0
		info, statErr := os.Stat(fullPath)
		if statErr != nil {
			c.log.Error("stat after upload for %s: %v", relPath, statErr)
			result.RecordSuccess(0)
		} else {
			result.RecordSuccess(info.Size())
		}
		estimator.Tick()
		remaining := len(files) - (i + 1)
		dateStr := ""
		if fileDate := mediadate.ResolveDate(fullPath); !fileDate.IsZero() {
			dateStr = fmt.Sprintf(" (%s)", fileDate.Format("2006-01-02"))
		}
		c.log.Info("[%d/%d] %suploaded %s%s", i+1, len(files), estimator.Estimate(remaining), relPath, dateStr)
	}

	result.Finish()
	return result, nil
}

func (c *Client) uploadFile(ctx context.Context, filePath string) error {
	c.throttle()
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	part, err := writer.CreateFormFile("photo", filepath.Base(filePath))
	if err != nil {
		return err
	}
	if _, err := io.Copy(part, f); err != nil {
		return err
	}

	upURL := c.flickrUploadURL()
	params := map[string]string{}
	if _, err := oauthSign("POST", upURL, params, c.cfg); err != nil {
		return fmt.Errorf("signing upload request: %w", err)
	}

	for k, v := range params {
		if strings.HasPrefix(k, "oauth_") {
			if err := writer.WriteField(k, v); err != nil {
				return fmt.Errorf("writing form field %s: %w", k, err)
			}
		}
	}

	if err := writer.Close(); err != nil {
		return fmt.Errorf("closing multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", upURL, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	c.log.Debug("HTTP POST %s (multipart upload: %s)", upURL, filepath.Base(filePath))
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Debug("HTTP error: %v", err)
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := io.ReadAll(resp.Body)
	c.log.Debug("HTTP response: %d %s", resp.StatusCode, resp.Status)
	c.log.Debug("upload response body: %s", string(respBody))

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("upload failed HTTP %d: %s", resp.StatusCode, string(respBody))
	}
	if readErr != nil {
		return fmt.Errorf("reading upload response: %w", readErr)
	}

	return checkUploadResponse(respBody)
}

// checkUploadResponse returns an error unless the response confirms the upload.
// Flickr reports upload failures such as an exceeded quota with HTTP 200 and
// stat="fail" in the XML body, so the HTTP status alone is not enough.
func checkUploadResponse(body []byte) error {
	var rsp struct {
		XMLName xml.Name `xml:"rsp"`
		Stat    string   `xml:"stat,attr"`
		Err     struct {
			Code int    `xml:"code,attr"`
			Msg  string `xml:"msg,attr"`
		} `xml:"err"`
	}
	if err := xml.Unmarshal(body, &rsp); err != nil {
		return fmt.Errorf("unexpected upload response: %w: %s", err, string(body))
	}
	if rsp.Stat != "ok" {
		return fmt.Errorf("Flickr rejected the upload: %s (code %d)", rsp.Err.Msg, rsp.Err.Code) //nolint:staticcheck // proper noun
	}
	return nil
}
