package google

import (
	"archive/zip"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/briandeitte/photo-copy/internal/jpegmeta"
	"github.com/briandeitte/photo-copy/internal/logging"
	"github.com/briandeitte/photo-copy/internal/mp4meta"
	"github.com/briandeitte/photo-copy/internal/transfer"
	"github.com/briandeitte/photo-copy/internal/xmp"
)

const importLogFile = ".photo-copy-import.log"

// importOption configures optional ImportTakeout behavior.
type importOption func(*importConfig)

type importConfig struct {
	afterExtract  func() // called after each successful file extraction; nil in production
	beforeExtract func() // called before each extractFile call; nil in production
}

// withAfterExtract returns an option that calls fn after each successful extraction.
// Used by tests for deterministic cancellation.
func withAfterExtract(fn func()) importOption {
	return func(cfg *importConfig) { cfg.afterExtract = fn }
}

// withBeforeExtract returns an option that calls fn before each extractFile call,
// after the top-of-loop context check. Used by tests to cancel mid-extraction.
func withBeforeExtract(fn func()) importOption {
	return func(cfg *importConfig) { cfg.beforeExtract = fn }
}

// ImportTakeout extracts media files from Google Takeout zip archives in takeoutDir
// into outputDir. Album folders are preserved as subdirectories, year folders are
// flattened, and duplicate year-folder entries are skipped. If noMetadata is false,
// JSON sidecar metadata is embedded into extracted files.
func ImportTakeout(ctx context.Context, takeoutDir, outputDir string, log *logging.Logger, noMetadata bool, opts ...importOption) (*transfer.Result, error) {
	var cfg importConfig
	for _, o := range opts {
		o(&cfg)
	}
	if log == nil {
		log = logging.New(false, nil)
	}

	result := transfer.NewResult("google-takeout", "import", outputDir)

	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return result, fmt.Errorf("creating output dir: %w", err)
	}

	logPath := filepath.Join(outputDir, importLogFile)
	imported, err := loadImportLog(logPath)
	if err != nil {
		return result, fmt.Errorf("reading import log: %w", err)
	}

	entries, err := os.ReadDir(takeoutDir)
	if err != nil {
		return result, fmt.Errorf("reading takeout dir: %w", err)
	}

	var zipFiles, tarFiles []string
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		switch {
		case e.IsDir():
		case strings.HasSuffix(name, ".zip"):
			zipFiles = append(zipFiles, filepath.Join(takeoutDir, e.Name()))
		case strings.HasSuffix(name, ".tgz"), strings.HasSuffix(name, ".tar.gz"):
			tarFiles = append(tarFiles, e.Name())
		}
	}
	if len(tarFiles) > 0 {
		result.AddWarnings(fmt.Sprintf("only zip files are supported, so these were not imported: %s", strings.Join(tarFiles, ", ")))
	}

	if len(zipFiles) == 0 {
		if len(tarFiles) > 0 {
			return result, fmt.Errorf("no zip files found in %s, and these cannot be imported: %s (export again and choose .zip as the file type)",
				takeoutDir, strings.Join(tarFiles, ", "))
		}
		return result, fmt.Errorf("no zip files found in %s", takeoutDir)
	}

	log.Debug("found %d zip files", len(zipFiles))

	// Phase 1: scan all zips to build the index.
	index, err := scanZips(ctx, zipFiles)
	if err != nil {
		return result, fmt.Errorf("scanning takeout zips: %w", err)
	}

	if missing := missingParts(zipFiles); len(missing) > 0 {
		result.AddWarnings(fmt.Sprintf("parts of the export are missing, so their photos were not imported: %s", strings.Join(missing, ", ")))
	}
	for _, folder := range slices.Sorted(maps.Keys(index.outside)) {
		result.AddWarnings(fmt.Sprintf("photos and videos in %q were not imported, because only the folder \"Google Photos\" is: %d "+
			"(exports in other languages can use another name for it, which is not supported)", folder, index.outside[folder]))
	}
	if len(index.media) == 0 {
		result.AddWarnings("no photos or videos were found in the \"Google Photos\" folder of the zip files")
	}

	// Log skipped duplicates and count non-skipped entries.
	var toExtract []*mediaEntry
	for _, me := range index.media {
		if me.skip {
			log.Debug("dedup: skipping year-folder %s/%s (exists in album)", me.folderName, me.basename)
			continue
		}
		toExtract = append(toExtract, me)
	}

	result.Expected = len(toExtract)

	if len(toExtract) == 0 {
		result.Finish()
		return result, nil
	}

	log.Info("found %d media files in Google Takeout", result.Expected)

	alreadyDone := loggedWithoutChecksum(log, imported, toExtract)

	// Group media entries by zip file to open each zip only once.
	type zipGroup struct {
		zipPath string
		entries []*mediaEntry
	}
	groupOrder := make(map[string]int) // zipPath -> index in groups
	var groups []zipGroup
	for _, me := range toExtract {
		idx, ok := groupOrder[me.zipPath]
		if !ok {
			idx = len(groups)
			groupOrder[me.zipPath] = idx
			groups = append(groups, zipGroup{zipPath: me.zipPath})
		}
		groups[idx].entries = append(groups[idx].entries, me)
	}

	estimator := transfer.NewEstimator()
	missingSidecars := 0

	// Phase 2: extract entries, one zip at a time.
	for _, g := range groups {
		if err := ctx.Err(); err != nil {
			return result, err
		}

		r, err := index.openZip(g.zipPath)
		if err != nil {
			log.Error("%v", err)
			for _, me := range g.entries {
				result.RecordError(me.entryName, err.Error())
			}
			continue
		}

		// Build lookup from entry name to *zip.File.
		zipLookup := make(map[string]*zip.File, len(r.File))
		for _, f := range r.File {
			zipLookup[f.Name] = f
		}

		// Read JSON sidecars needed by this group's entries. Sidecars may be
		// in the current zip or in a different zip part. We only load what's
		// needed for this group, so memory usage stays proportional to one
		// zip's worth of entries rather than the entire export.
		var jsonData map[zipEntry][]byte
		var sidecarErrs map[string]error
		if !noMetadata {
			jsonData, sidecarErrs = readGroupSidecars(log, index, g.entries, g.zipPath, zipLookup)
		}

		zipSkipped := 0
		for _, me := range g.entries {
			if err := ctx.Err(); err != nil {
				_ = r.Close()
				return result, err
			}

			f := r.File[me.fileIndex] // openZip checked that the entries are the same

			// Determine destination path: album -> subdirectory, year -> flat.
			// displayPath reflects the actual on-disk name and is used for
			// user-facing logs. The import log uses importKey instead, so that
			// collision-renamed files still skip on rerun.
			var relPath string
			if isFlattened(me) {
				relPath = me.basename
			} else {
				relPath = filepath.Join(me.folderName, me.basename)
			}
			displayPath := relPath

			// Skip files already recorded in the import log.
			key := importKey(me)
			if imported[key] > 0 || alreadyDone[me] {
				log.Debug("skipping %s (already imported)", relPath)
				result.RecordSkip(1)
				zipSkipped++
				continue
			}

			// Without its details, the photo would be logged as done with a wrong date.
			if me.jsonEntry != nil && sidecarErrs[me.jsonEntry.zipPath] != nil {
				err := sidecarErrs[me.jsonEntry.zipPath]
				result.RecordError(me.entryName, fmt.Sprintf("reading its details: %v", err))
				estimator.Tick()
				processed := result.Succeeded + result.Skipped + result.Failed
				log.Error("[%d/%d] %sreading details of %s: %v", processed, result.Expected, estimator.Estimate(result.Expected-processed), me.entryName, err)
				continue
			}

			destPath := filepath.Join(outputDir, relPath)
			destErr := errors.New("path points outside the output directory")
			if filepath.IsLocal(relPath) {
				destErr = os.MkdirAll(filepath.Dir(destPath), 0755)
			}
			if destErr != nil {
				result.RecordError(me.entryName, destErr.Error())
				estimator.Tick()
				processed := result.Succeeded + result.Skipped + result.Failed
				log.Error("[%d/%d] %screating directory for %s: %v", processed, result.Expected, estimator.Estimate(result.Expected-processed), me.entryName, destErr)
				continue
			}

			// Handle filename collisions.
			if _, err := os.Stat(destPath); err == nil {
				ext := filepath.Ext(destPath)
				base := strings.TrimSuffix(destPath, ext)
				collisionErr := false
				for i := 1; ; i++ {
					destPath = fmt.Sprintf("%s_%d%s", base, i, ext)
					if _, serr := os.Stat(destPath); errors.Is(serr, os.ErrNotExist) {
						break
					} else if serr != nil {
						result.RecordError(me.basename, fmt.Sprintf("checking destination: %v", serr))
						estimator.Tick()
						processed := result.Succeeded + result.Skipped + result.Failed
						log.Error("[%d/%d] %schecking destination %s: %v", processed, result.Expected, estimator.Estimate(result.Expected-processed), destPath, serr)
						collisionErr = true
						break
					}
				}
				if collisionErr {
					continue
				}
				// Update displayPath to reflect the collision-renamed filename.
				displayPath = filepath.Join(filepath.Dir(relPath), filepath.Base(destPath))
				log.Debug("duplicate filename %s, saving as %s", me.basename, filepath.Base(destPath))
			} else if !errors.Is(err, os.ErrNotExist) {
				result.RecordError(me.basename, err.Error())
				estimator.Tick()
				processed := result.Succeeded + result.Skipped + result.Failed
				log.Error("[%d/%d] %schecking destination %s: %v", processed, result.Expected, estimator.Estimate(result.Expected-processed), destPath, err)
				continue
			}

			log.Debug("extracting %s -> %s", me.entryName, destPath)

			if cfg.beforeExtract != nil {
				cfg.beforeExtract()
			}
			// The file gets its real name only once it is complete, so that an
			// interrupted run cannot leave something that looks like a good photo.
			var photoDate time.Time
			var metaErr error
			partPath, err := extractFile(ctx, f, filepath.Dir(destPath))
			if err == nil && !noMetadata {
				var jd []byte
				if me.jsonEntry != nil {
					jd = jsonData[*me.jsonEntry]
				}
				if jd == nil {
					missingSidecars++
				}
				photoDate, metaErr = applyTakeoutMetadata(log, me, partPath, jd)
			}
			if err == nil {
				err = os.Rename(partPath, destPath)
			}
			if err != nil {
				if partPath != "" {
					_ = os.Remove(partPath) // the first error is the one to report
				}
				if ctx.Err() != nil {
					_ = r.Close()
					return result, ctx.Err()
				}
				result.RecordError(me.basename, err.Error())
				estimator.Tick()
				processed := result.Succeeded + result.Skipped + result.Failed
				log.Error("[%d/%d] %sextracting %s: %v", processed, result.Expected, estimator.Estimate(result.Expected-processed), me.entryName, err)
				continue
			}
			if metaErr != nil {
				log.Error("setting metadata for %s: %v", displayPath, metaErr)
				result.Warnings = append(result.Warnings, transfer.ValidationWarning{
					File:    displayPath,
					Message: fmt.Sprintf("saved, but not all metadata was added: %v", metaErr),
				})
			}

			info, statErr := os.Stat(destPath)
			if statErr == nil {
				result.RecordSuccess(info.Size())
			} else {
				result.RecordSuccess(0)
			}

			if err := appendImportLog(logPath, key); err != nil {
				log.Error("writing import log for %s: %v", relPath, err)
			}

			estimator.Tick()
			processed := result.Succeeded + result.Skipped + result.Failed
			detail := ""
			if !photoDate.IsZero() {
				detail = fmt.Sprintf(" (%s)", photoDate.Format("2006-01-02"))
			}
			log.Info("[%d/%d] %sextracted %s%s", processed, result.Expected, estimator.Estimate(result.Expected-processed), displayPath, detail)

			if cfg.afterExtract != nil {
				cfg.afterExtract()
			}
		}

		if zipSkipped > 0 {
			processed := result.Succeeded + result.Skipped + result.Failed
			log.Info("[%d/%d] skipped %d already-imported files in %s", processed, result.Expected, zipSkipped, filepath.Base(g.zipPath))
		}

		_ = r.Close()
	}

	// A zip can also change after its last use, or without being used at all, and then
	// have new details for photos that are already logged as done.
	var changed []string
	for _, zipPath := range zipFiles {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		r, err := index.openZip(zipPath)
		if err != nil {
			changed = append(changed, filepath.Base(zipPath))
			continue
		}
		_ = r.Close()
	}
	if len(changed) > 0 {
		result.AddWarnings(fmt.Sprintf("zip files changed or became unreadable during the import: %s. Run the import again to get new photos. "+
			"Photos that are already imported keep the dates and details they have now; to get new ones, import into an empty directory", strings.Join(changed, ", ")))
	}

	if missingSidecars > 0 {
		result.Warnings = append(result.Warnings, transfer.ValidationWarning{
			Message: fmt.Sprintf("%d files had no matching metadata in the Takeout export, so their dates and titles were not set (use --debug to list them)", missingSidecars),
		})
	}

	result.Finish()
	return result, nil
}

// applyTakeoutMetadata embeds metadata (title, description, creation date) into
// the file at path using the pre-read JSON sidecar data. If jsonData is nil,
// the file has no matched sidecar and metadata is skipped. Returns the photo
// date used (or zero time if none was resolved) so callers can reuse it for
// logging. An error means that some metadata is missing; the file is still good.
func applyTakeoutMetadata(log *logging.Logger, entry *mediaEntry, path string, jsonData []byte) (time.Time, error) {
	if jsonData == nil {
		log.Debug("no JSON sidecar for %s, skipping metadata", entry.basename)
		return time.Time{}, nil
	}

	meta, err := parseTakeoutJSON(jsonData)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing JSON sidecar: %w", err)
	}

	photoDate := meta.PhotoTakenTime
	if photoDate.IsZero() && !entry.zipModTime.IsZero() {
		photoDate = entry.zipModTime
	}
	xmpMeta := xmp.Metadata{
		Title: meta.Title,
		// Google Photos has no titles, so Takeout puts the filename there.
		TitleIsFallback: true,
		Description:     meta.Description,
		CreateDate:      photoDate,
	}

	var errs []error
	switch strings.ToLower(filepath.Ext(entry.basename)) {
	case ".jpg", ".jpeg":
		if !xmpMeta.IsEmpty() {
			errs = append(errs, jpegmeta.SetMetadata(path, xmpMeta))
		}
	case ".mp4", ".mov":
		// The date from the zip file is only the last resort.
		if !meta.PhotoTakenTime.IsZero() || (!photoDate.IsZero() && !mp4meta.HasCreationTime(path)) {
			errs = append(errs, mp4meta.SetCreationTime(path, photoDate))
		}
		if !xmpMeta.IsEmpty() {
			errs = append(errs, mp4meta.SetXMPMetadata(path, xmpMeta))
		}
	}

	// Last, because the steps above replace the file.
	if !photoDate.IsZero() {
		errs = append(errs, os.Chtimes(path, photoDate, photoDate))
	}
	return photoDate, errors.Join(errs...)
}

// readGroupSidecars reads JSON sidecar data needed by a group of media entries.
// Sidecars whose recorded zipPath matches currentZipPath are read directly from
// zipLookup (the already-open zip). Sidecars in other zips are opened on demand.
// Results are keyed by zip and entry name because zip parts can hold different
// sidecars under the same name. zipErrs has the zips that could not be used.
func readGroupSidecars(log *logging.Logger, index *scanIndex, entries []*mediaEntry, currentZipPath string, zipLookup map[string]*zip.File) (jsonData map[zipEntry][]byte, zipErrs map[string]error) {
	jsonData = make(map[zipEntry][]byte)
	zipErrs = make(map[string]error)

	// Separate sidecars into local (same zip, already open) and external.
	externalByZip := make(map[string][]zipEntry)

	for _, me := range entries {
		if me.jsonEntry == nil {
			continue
		}
		if me.jsonEntry.zipPath == currentZipPath {
			// Sidecar is in the current zip — read directly from the open reader.
			jf, ok := zipLookup[me.jsonEntry.entryName]
			if !ok {
				continue
			}
			data := readZipEntry(log, jf, me.jsonEntry.entryName)
			if data != nil {
				jsonData[*me.jsonEntry] = data
			}
		} else {
			// Sidecar is in a different zip part.
			externalByZip[me.jsonEntry.zipPath] = append(
				externalByZip[me.jsonEntry.zipPath],
				*me.jsonEntry,
			)
		}
	}

	// Open each external zip, read the needed sidecars, then close.
	for zp, refs := range externalByZip {
		r, err := index.openZip(zp)
		if err != nil {
			zipErrs[zp] = err
			continue
		}
		lookup := make(map[string]*zip.File, len(r.File))
		for _, f := range r.File {
			lookup[f.Name] = f
		}
		for _, ref := range refs {
			jf, ok := lookup[ref.entryName]
			if !ok {
				continue
			}
			data := readZipEntry(log, jf, ref.entryName)
			if data != nil {
				jsonData[ref] = data
			}
		}
		_ = r.Close()
	}

	return jsonData, zipErrs
}

// readZipEntry reads the full contents of a zip file entry.
func readZipEntry(log *logging.Logger, f *zip.File, name string) []byte {
	rc, err := f.Open()
	if err != nil {
		log.Error("opening JSON sidecar %s: %v", name, err)
		return nil
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		log.Error("reading JSON sidecar %s: %v", name, err)
		return nil
	}
	return data
}

// extractFile writes a zip entry to a new temporary file in dir and returns its path.
// The zip reader checks the size and checksum. The path is not empty if there is a file
// to remove or rename, even on error.
func extractFile(ctx context.Context, f *zip.File, dir string) (path string, err error) {
	rc, err := f.Open()
	if err != nil {
		return "", fmt.Errorf("opening zip entry: %w", err)
	}
	defer func() { _ = rc.Close() }()

	out, err := createPartFile(dir)
	if err != nil {
		return "", fmt.Errorf("creating temporary file: %w", err)
	}
	_, err = copyWithContext(ctx, out, rc)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return out.Name(), err
}

// createPartFile creates a temporary file. The name is short, so that it is valid for
// every photo, and new, so that no existing file is lost. Unlike os.CreateTemp, it
// gives the file the usual permissions, since the photo keeps them.
func createPartFile(dir string) (*os.File, error) {
	for {
		path := filepath.Join(dir, fmt.Sprintf(".photo-copy-%08x.part", rand.Uint32()))
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
		if !errors.Is(err, os.ErrExist) {
			return f, err
		}
	}
}

// isFlattened reports whether an entry is extracted to the output root rather
// than to an album subdirectory.
func isFlattened(me *mediaEntry) bool {
	return me.isYearFolder || me.folderName == ""
}

// importKey returns the import log key for an entry. It includes the source
// folder and the checksum, because different photos can share a filename, even in
// one folder if they are in different zip files.
func importKey(me *mediaEntry) string {
	return fmt.Sprintf("%s\t%08x", pathKey(me), me.crc32)
}

// pathKey is the import log key without the checksum, as earlier versions wrote it.
// Entries with no folder get a leading separator, so a bare filename in the log
// always comes from an even earlier version.
func pathKey(me *mediaEntry) string {
	return me.folderName + string(filepath.Separator) + me.basename
}

// loggedWithoutChecksum returns the entries that a log written by an earlier version
// shows as imported. Those versions logged only the path, or for flattened entries
// only the filename, once per extracted file. If fewer copies were logged than
// exist, it is unknown which ones are missing, so all are extracted again: a
// duplicate is recoverable but a skipped photo is not.
func loggedWithoutChecksum(log *logging.Logger, imported map[string]int, entries []*mediaEntry) map[*mediaEntry]bool {
	copies := make(map[string][]*mediaEntry)
	for _, me := range entries {
		copies[pathKey(me)] = append(copies[pathKey(me)], me)
		if isFlattened(me) {
			copies[me.basename] = append(copies[me.basename], me)
		}
	}
	done := make(map[*mediaEntry]bool)
	for _, name := range slices.Sorted(maps.Keys(copies)) {
		logged := imported[name]
		if logged >= len(copies[name]) {
			for _, me := range copies[name] {
				done[me] = true
			}
		} else if logged > 0 {
			log.Info("%s: import log has %d of %d files with this name, extracting any not logged individually (may create duplicates)", name, logged, len(copies[name]))
		}
	}
	return done
}

// loadImportLog reads the import log and returns how many times each key was
// recorded.
func loadImportLog(logPath string) (map[string]int, error) {
	result := make(map[string]int)

	f, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return result, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			result[line]++
		}
	}
	return result, scanner.Err()
}

// appendImportLog appends an import key to the import log.
func appendImportLog(path, key string) (err error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	_, err = fmt.Fprintln(f, key)
	return err
}

// copyWithContext copies from src to dst, checking for context cancellation
// between chunks to allow prompt cancellation of large file copies.
func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 32*1024)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		nr, er := src.Read(buf)
		if nr > 0 {
			nw, ew := dst.Write(buf[:nr])
			if nw > 0 {
				written += int64(nw)
			}
			if ew != nil {
				return written, ew
			}
		}
		if er != nil {
			if er == io.EOF {
				return written, nil
			}
			return written, er
		}
	}
}
