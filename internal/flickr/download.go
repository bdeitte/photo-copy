package flickr

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/briandeitte/photo-copy/internal/daterange"
	"github.com/briandeitte/photo-copy/internal/jpegmeta"
	"github.com/briandeitte/photo-copy/internal/mp4meta"
	"github.com/briandeitte/photo-copy/internal/transfer"
	"github.com/briandeitte/photo-copy/internal/xmp"
)

// photosResponse represents the Flickr getPhotos API response.
type photosResponse struct {
	Photos struct {
		Page    int `json:"page"`
		Pages   int `json:"pages"`
		Total   int `json:"total"`
		Photo   []struct {
			ID          string             `json:"id"`
			Secret      string             `json:"secret"`
			Server      string             `json:"server"`
			Title       string             `json:"title"`
			DateTaken   string             `json:"datetaken"`
			DateUpload  string             `json:"dateupload"`
			Description flickrDescription  `json:"description"`
			Tags        string             `json:"tags"`
		} `json:"photo"`
	} `json:"photos"`
	Stat    string `json:"stat"`
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// sizesResponse represents the Flickr getSizes API response.
type sizesResponse struct {
	Sizes struct {
		Size []struct {
			Label  flexString `json:"label"`
			Source string     `json:"source"`
			Width  flexString `json:"width"`
			Height flexString `json:"height"`
			Media  string     `json:"media"`
		} `json:"size"`
	} `json:"sizes"`
	Stat    string `json:"stat"`
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// mediaSize is one downloadable version of a photo or video.
type mediaSize struct {
	URL      string
	Label    string
	Video    bool
	Original bool // the full-quality file, not a resized or converted copy
}

// defaultExt returns the file extension to use when the URL has none.
func (m mediaSize) defaultExt() string {
	if m.Video {
		return ".mp4"
	}
	return ".jpg"
}

// ReducedLogPrefix marks transfer log entries for files that Flickr did not
// provide the original of. The rest of the line is the name of the saved file.
// Later runs check these again and replace the file if the original is available,
// or if the file is a still image of a video and any video is available.
const ReducedLogPrefix = "reduced "

// Download fetches all photos from the authenticated user's Flickr account.
func (c *Client) Download(ctx context.Context, outputDir string, limit int, noMetadata bool, dateRange *daterange.DateRange) (*transfer.Result, error) {
	c.log.Debug("starting Flickr download to %s", outputDir)
	result := transfer.NewResult("flickr", "download", outputDir)

	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return result, fmt.Errorf("creating output dir: %w", err)
	}

	logPath := filepath.Join(outputDir, transferLogFile)
	transferred, reduced, err := loadTransferLog(logPath)
	if err != nil {
		return result, fmt.Errorf("loading transfer log: %w", err)
	}
	c.log.Debug("loaded transfer log with %d entries", len(transferred)+len(reduced))
	estimator := transfer.NewEstimator()
	reducedCount := 0

	page := 1
	for {
		select {
		case <-ctx.Done():
			result.Finish()
			return result, ctx.Err()
		default:
		}

		c.log.Debug("fetching photo list page %d", page)
		resp, err := c.signedAPIGet(ctx, "flickr.people.getPhotos", map[string]string{
			"user_id":  "me",
			"page":     strconv.Itoa(page),
			"per_page": "500",
			"extras":   "date_taken,date_upload,description,tags",
		})
		if err != nil {
			return result, fmt.Errorf("fetching photos page %d: %w", page, err)
		}

		var photosResp photosResponse
		decodeErr := func() error {
			defer func() { _ = resp.Body.Close() }()
			return json.NewDecoder(resp.Body).Decode(&photosResp)
		}()
		if decodeErr != nil {
			return result, fmt.Errorf("decoding photos response: %w", decodeErr)
		}

		if photosResp.Stat != "ok" {
			return result, fmt.Errorf("Flickr API error on page %d: %s (code %d)", page, photosResp.Message, photosResp.Code) //nolint:staticcheck // proper noun
		}

		c.log.Debug("page %d/%d: %d photos/videos", page, photosResp.Photos.Pages, len(photosResp.Photos.Photo))

		if page == 1 {
			result.Expected = photosResp.Photos.Total
			c.log.Info("found %d photos/videos on Flickr", result.Expected)
		}

		pageSkipped := 0
		pageDateFiltered := 0
		for _, photo := range photosResp.Photos.Photo {
			if transferred[photo.ID] {
				result.RecordSkip(1)
				pageSkipped++
				c.log.Debug("skipping already downloaded: %s", photo.ID)
				continue
			}

			// Resolve photo date once for both filtering and metadata
			photoDate := resolvePhotoDate(photo.DateTaken, photo.DateUpload)

			// Date range filtering
			if dateRange != nil {
				if photoDate.IsZero() {
					c.log.Info("including %s despite date range filter: no date available", photo.ID)
				} else if !dateRange.Contains(daterange.WallClock(photoDate)) {
					result.RecordSkip(1)
					pageDateFiltered++
					c.log.Debug("skipping %s: date %s outside range", photo.ID, photoDate.Format("2006-01-02"))
					continue
				}
			}

			reducedFile, isReduced := reduced[photo.ID]
			if isReduced {
				if _, err := os.Stat(filepath.Join(outputDir, reducedFile)); os.IsNotExist(err) {
					c.log.Info("reduced copy %s is missing, downloading %s again", reducedFile, photo.ID)
					isReduced = false
				}
			}
			keepReduced := func() {
				result.RecordSkip(1)
				reducedCount++
				c.log.Debug("original still not available for %s, keeping %s", photo.ID, reducedFile)
			}

			sizes, err := c.availableSizes(ctx, photo.ID)
			if err != nil {
				if isReduced {
					reducedCount++
				}
				result.RecordError(photo.ID, err.Error())
				estimator.Tick()
				processed := result.Succeeded + result.Skipped + result.Failed
				c.log.Error("[%d/%d] %sgetting available sizes for %s: %v", processed, result.Expected, estimator.Estimate(estimateRemaining(limit, result)), photo.ID, err)
				if limitReached(limit, result) {
					break
				}
				continue
			}
			if isReduced {
				// Only the original is worth replacing the saved copy with, unless
				// the copy is a still image of a video. Then any video is better.
				haveStill := isImageFile(reducedFile)
				sizes = slices.DeleteFunc(sizes, func(m mediaSize) bool {
					return !m.Original && (!haveStill || !m.Video)
				})
				if len(sizes) == 0 {
					keepReduced()
					continue
				}
			}

			// Download the best size, falling back to the next one on 404.
			var (
				size        mediaSize
				ext         string
				filename    string
				downloadErr error
			)
			for i, candidate := range sizes {
				if i > 0 {
					c.log.Info("download 404 for %s (%s), trying fallback: %s", photo.ID, size.Label, candidate.Label)
				}
				size = candidate
				ext = extensionFromURL(size.URL, size.defaultExt())
				filename = fmt.Sprintf("%s_%s%s", photo.ID, photo.Secret, ext)
				downloadErr = c.downloadFile(ctx, size.URL, filepath.Join(outputDir, filename))
				if !isNotFound(downloadErr) {
					break
				}
			}
			if isReduced && isNotFound(downloadErr) {
				keepReduced()
				continue
			}
			if downloadErr != nil && isReduced {
				reducedCount++
			}
			if downloadErr != nil {
				result.RecordError(filename, downloadErr.Error())
				estimator.Tick()
				processed := result.Succeeded + result.Skipped + result.Failed
				c.log.Error("[%d/%d] %sdownloading %s: %v", processed, result.Expected, estimator.Estimate(estimateRemaining(limit, result)), filename, downloadErr)
				if limitReached(limit, result) {
					break
				}
				continue
			}

			logEntry := photo.ID
			if !size.Original {
				logEntry = ReducedLogPrefix + filename
				reducedCount++
				c.log.Info("warning: original not available for %s, saved %s instead", photo.ID, size.Label)
			}
			info, statErr := os.Stat(filepath.Join(outputDir, filename))
			if statErr != nil {
				c.log.Error("stat after download for %s: %v", filename, statErr)
				result.RecordSuccess(0)
			} else {
				result.RecordSuccess(info.Size())
			}

			if !noMetadata {
				if photoDate.IsZero() {
					c.log.Info("no date available for %s, skipping date metadata", filename)
				}
				meta := buildPhotoMeta(photo.Title, photo.Description.Content, photo.Tags, photoDate)
				// The upload date must not replace the date that a camera recorded.
				dateIsApproximate := size.Original && resolvePhotoDate(photo.DateTaken, "").IsZero()
				if err := applyMetadata(filepath.Join(outputDir, filename), meta, photoDate, dateIsApproximate); err != nil {
					c.log.Error("setting metadata for %s: %v", filename, err)
					result.Warnings = append(result.Warnings, transfer.ValidationWarning{
						File:    filename,
						Message: fmt.Sprintf("saved, but not all metadata was added: %v", err),
					})
				}
			}

			// Log the file last. If the run is stopped before this, the next one
			// downloads the file again and nothing is missing from it.
			if err := appendTransferLog(logPath, logEntry); err != nil {
				c.log.Error("updating transfer log for %s: %v", filename, err)
			}
			if isReduced && reducedFile != filename {
				if err := os.Remove(filepath.Join(outputDir, reducedFile)); err != nil && !os.IsNotExist(err) {
					c.log.Error("removing reduced copy %s: %v", reducedFile, err)
				}
			}

			estimator.Tick()
			processed := result.Succeeded + result.Skipped + result.Failed
			detail := ""
			switch {
			case photo.Title != "" && !photoDate.IsZero():
				detail = fmt.Sprintf(" %q (%s)", photo.Title, photoDate.Format("2006-01-02"))
			case photo.Title != "":
				detail = fmt.Sprintf(" %q", photo.Title)
			case !photoDate.IsZero():
				detail = fmt.Sprintf(" (%s)", photoDate.Format("2006-01-02"))
			}
			c.log.Info("[%d/%d] %sdownloaded %s%s", processed, result.Expected, estimator.Estimate(estimateRemaining(limit, result)), filename, detail)

			if limitReached(limit, result) {
				break
			}
		}

		if pageSkipped > 0 {
			c.log.Info("[%d/%d] skipped %d already-downloaded photos/videos on page %d", result.Succeeded+result.Skipped+result.Failed, result.Expected, pageSkipped, page)
		}
		if pageDateFiltered > 0 {
			c.log.Info("[%d/%d] skipped %d photos/videos outside date range on page %d", result.Succeeded+result.Skipped+result.Failed, result.Expected, pageDateFiltered, page)
		}

		if result.Limited {
			break
		}

		if page >= photosResp.Photos.Pages {
			break
		}
		page++
	}

	if reducedCount > 0 {
		result.Warnings = append(result.Warnings, transfer.ValidationWarning{
			Message: fmt.Sprintf("%d files are saved at a reduced size because Flickr did not provide the original (marked %q in %s); later runs replace them if it becomes available",
				reducedCount, strings.TrimSpace(ReducedLogPrefix), transferLogFile),
		})
	}

	result.Finish()
	return result, nil
}

// applyMetadata writes metadata and dates into a downloaded file. An error means that
// some of it is missing; the file is still good. If the date is approximate, it does
// not replace one in the file.
func applyMetadata(path string, meta xmp.Metadata, date time.Time, dateIsApproximate bool) error {
	var errs []error
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		if !meta.IsEmpty() {
			errs = append(errs, jpegmeta.SetMetadata(path, meta))
		}
	case ".mp4", ".mov":
		if !date.IsZero() && (!dateIsApproximate || !mp4meta.HasCreationTime(path)) {
			errs = append(errs, mp4meta.SetCreationTime(path, date))
		}
		if !meta.IsEmpty() {
			errs = append(errs, mp4meta.SetXMPMetadata(path, meta))
		}
	}

	// Last, because the steps above replace the file.
	if !date.IsZero() {
		errs = append(errs, os.Chtimes(path, date, date))
	}
	return errors.Join(errs...)
}

// estimateRemaining returns the number of files left to download/upload for
// time estimation. When a limit is set, remaining is based on the limit
// rather than the total expected count.
func estimateRemaining(limit int, result *transfer.Result) int {
	done := result.Succeeded + result.Failed
	if limit > 0 {
		remaining := limit - done
		if remaining < 0 {
			return 0
		}
		return remaining
	}
	return result.Expected - result.Succeeded - result.Skipped - result.Failed
}

// limitReached checks whether the download limit has been hit and, if so,
// marks the result as limited and logs a summary. Returns true when the
// caller should break out of the photo loop.
func limitReached(limit int, result *transfer.Result) bool {
	if limit <= 0 || result.Succeeded+result.Failed < limit {
		return false
	}
	result.Limited = true
	return true
}

// availableSizes returns the downloadable versions of a photo or video, best first,
// so that the caller can fall back on download errors (e.g. 404).
func (c *Client) availableSizes(ctx context.Context, photoID string) ([]mediaSize, error) {
	resp, err := c.signedAPIGet(ctx, "flickr.photos.getSizes", map[string]string{
		"photo_id": photoID,
	})
	if err != nil {
		return nil, fmt.Errorf("fetching sizes: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var sizesResp sizesResponse
	if err := json.NewDecoder(resp.Body).Decode(&sizesResp); err != nil {
		return nil, fmt.Errorf("decoding sizes response: %w", err)
	}

	if sizesResp.Stat != "ok" {
		return nil, fmt.Errorf("Flickr API error: %s (code %d)", sizesResp.Message, sizesResp.Code) //nolint:staticcheck // proper noun
	}

	type rankedSize struct {
		mediaSize
		rank int // lower is better
		area int
	}
	var ranked []rankedSize
	hasVideo := false
	for _, s := range sizesResp.Sizes.Size {
		label := string(s.Label)
		size := rankedSize{mediaSize: mediaSize{URL: s.Source, Label: label}}
		size.Video = s.Media == "video" || strings.HasPrefix(label, "Video ") || strings.HasSuffix(label, " MP4")
		hasVideo = hasVideo || size.Video
		// Dimensions can be missing, which sorts the size last within its rank.
		width, _ := strconv.Atoi(string(s.Width))
		height, _ := strconv.Atoi(string(s.Height))
		size.area = width * height

		switch {
		case label == "Video Original":
			size.rank = 0
		case size.Video && label != "Video Player":
			size.rank = 1
		case size.Video:
			size.rank = 2
		case label == "Original":
			size.rank = 3
		default:
			size.rank = 4
		}
		ranked = append(ranked, size)
	}
	if len(ranked) == 0 {
		return nil, fmt.Errorf("no sizes available for photo %s", photoID)
	}

	// Flickr lists sizes from small to large, so prefer later ones when the
	// dimensions don't decide.
	slices.Reverse(ranked)
	slices.SortStableFunc(ranked, func(a, b rankedSize) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(b.area, a.area))
	})

	sizes := make([]mediaSize, len(ranked))
	for i, size := range ranked {
		sizes[i] = size.mediaSize
		// The "Original" of a video is only a still image from it.
		sizes[i].Original = size.Label == "Video Original" || (size.Label == "Original" && !hasVideo)
	}
	return sizes, nil
}

// isImageFile reports whether filename has the extension of an image format that
// Flickr serves.
func isImageFile(filename string) bool {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".jpg", ".jpeg", ".png", ".gif":
		return true
	}
	return false
}

// isNotFound reports whether err is an HTTP 404 response.
func isNotFound(err error) bool {
	var httpErr *HTTPStatusError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound
}

// downloadFile downloads a URL to a local file path with rate limiting and retry.
// An existing file is only replaced once the download is complete.
func (c *Client) downloadFile(ctx context.Context, fileURL, destPath string) (err error) {
	resp, err := c.retryableGet(ctx, fileURL)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return &HTTPStatusError{StatusCode: resp.StatusCode, URL: fileURL}
	}
	body := bufio.NewReader(resp.Body)
	start, err := body.Peek(512)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if err := checkIsMedia(resp, start, fileURL); err != nil {
		return err
	}

	partPath := destPath + ".part"
	f, err := os.Create(partPath)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(partPath) // the download error is the one to report
		}
	}()

	n, err := io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("Flickr sent an empty file") //nolint:staticcheck // proper noun
	}
	return os.Rename(partPath, destPath)
}

// checkIsMedia returns an error if a successful response is not a photo or video. start
// is the beginning of the body.
// Saving it would mark the photo as done, so it would never be downloaded.
func checkIsMedia(resp *http.Response, start []byte, fileURL string) error {
	// Flickr can redirect to a placeholder image that says the photo is unavailable.
	if final := resp.Request.URL.Path; strings.Contains(final, "photo_unavailable") {
		return &HTTPStatusError{StatusCode: http.StatusNotFound, URL: fileURL}
	}
	// The header can be missing or wrong. Photos and videos are never plain text.
	if detected := http.DetectContentType(start); len(start) > 0 && strings.HasPrefix(detected, "text/") {
		return fmt.Errorf("Flickr sent text instead of the file: %.100q", start) //nolint:staticcheck // proper noun
	}
	return nil
}

// extensionFromURL extracts the file extension from a Flickr media URL.
// Falls back to defaultExt if the extension cannot be determined.
func extensionFromURL(rawURL, defaultExt string) string {
	u, err := url.Parse(rawURL)
	if err == nil {
		ext := strings.ToLower(path.Ext(u.Path))
		if ext != "" {
			return ext
		}
	}
	return defaultExt
}

// loadTransferLog reads the transfer log. It returns the set of photo IDs that are
// done and, for photos saved at a reduced size, the saved filename by photo ID.
// A done entry can be the bare photo ID or, in old logs, a filename like
// "ID_SECRET.jpg".
func loadTransferLog(logPath string) (done map[string]bool, reduced map[string]string, err error) {
	done = make(map[string]bool)
	reduced = make(map[string]string)

	f, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return done, reduced, nil
		}
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if filename, ok := strings.CutPrefix(line, ReducedLogPrefix); ok {
			filename = filepath.Base(filename)
			id, _, _ := strings.Cut(filename, "_")
			reduced[id] = filename
			continue
		}
		// An original logged after a reduced copy has replaced it.
		id, _, _ := strings.Cut(line, "_")
		done[id] = true
		delete(reduced, id)
	}
	return done, reduced, scanner.Err()
}

// appendTransferLog appends an entry to the transfer log.
func appendTransferLog(path, entry string) (err error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	_, err = fmt.Fprintln(f, entry)
	return err
}
