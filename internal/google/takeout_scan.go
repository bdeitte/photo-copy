package google

import (
	"archive/zip"
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/briandeitte/photo-copy/internal/media"
)

// normalizedBasename returns a case-folded NFC-normalized basename for dedup comparisons.
func normalizedBasename(s string) string {
	return norm.NFC.String(strings.ToLower(s))
}

// editedSuffixes are localized suffixes Google appends to edited photos.
// The JSON sidecar matches the original filename without the suffix.
var editedSuffixes = []string{
	"-edited",
	"-bearbeitet",  // German
	"-modifié",     // French
	"-edytowane",   // Polish
	"-bewerkt",     // Dutch
	"-modificato",  // Italian
	"-ha editado",  // Spanish
}

// supplementalSuffix is what newer Takeout exports add between the media
// filename and ".json". Long sidecar names are cut short, so any leading part of
// it can appear, down to a single ".".
const supplementalSuffix = ".supplemental-metadata"

// counterRe matches the "(n)" Google appends to tell duplicate filenames apart.
var counterRe = regexp.MustCompile(`^(.+)(\(\d+\))$`)

// trimSupplemental removes a complete or cut-off supplementalSuffix from the end
// of a sidecar name.
func trimSupplemental(name string) string {
	if i := strings.LastIndex(name, "."); i > 0 && strings.HasPrefix(supplementalSuffix, name[i:]) {
		return name[:i]
	}
	return name
}

// matchJSONToMedia finds the media filename that a JSON sidecar belongs to.
// Returns empty string if no match is found.
//
// Google Takeout uses two sidecar naming formats:
//   - Old: "photo.jpg.json"
//   - New: "photo.jpg.supplemental-metadata.json"
//
// Three rules apply to both:
//   - The name before ".json" is cut to 46 characters, which can remove part of
//     the supplemental suffix or of the media filename itself.
//   - The counter of a duplicate moves to the end: "photo(1).jpg" has the sidecar
//     "photo.jpg(1).json" or "photo.jpg.supplemental-metadata(1).json".
//   - An edited file ("photo-edited.jpg") has no sidecar of its own. It is only
//     returned here when the original is absent; see shareSidecarsWithEdited.
func matchJSONToMedia(jsonName string, mediaNames []string) string {
	const jsonExt = ".json"
	if !strings.HasSuffix(strings.ToLower(jsonName), jsonExt) {
		return ""
	}
	fullBase := jsonName[:len(jsonName)-len(jsonExt)]

	// Move a counter from the end of the sidecar name to before the media
	// extension: "photo.jpg.supplemental-metadata(1)" -> "photo(1).jpg".
	mediaName := trimSupplemental(fullBase)
	swappedStem := ""
	if m := counterRe.FindStringSubmatch(mediaName); m != nil {
		name := trimSupplemental(m[1])
		ext := filepath.Ext(name)
		swappedStem = strings.TrimSuffix(name, ext) + m[2]
		mediaName = swappedStem + ext
	}

	if m := findMedia(mediaName, mediaNames); m != "" {
		return m
	}

	// The media filename itself may have been cut off, so match on what is left.
	if utf8.RuneCountInString(fullBase) == 46 {
		if m := findMediaByPrefix(fullBase, mediaNames); m != "" {
			return m
		}
		if swappedStem != "" {
			return findMediaByPrefix(swappedStem, mediaNames)
		}
	}

	return ""
}

// originalOfEdited returns the filename an edited copy was made from, such as
// "photo.jpg" for "photo-edited.jpg" or "photo(1).jpg" for "photo-edited(1).jpg".
// Returns empty string if name has no edited suffix.
func originalOfEdited(name string) string {
	name = norm.NFC.String(name)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	counter := ""
	if m := counterRe.FindStringSubmatch(stem); m != nil {
		stem, counter = m[1], m[2]
	}
	for _, suffix := range editedSuffixes {
		if original, ok := strings.CutSuffix(stem, norm.NFC.String(suffix)); ok {
			return original + counter + ext
		}
	}
	return ""
}

// findMedia checks if baseName matches a media file directly, or with an
// edited suffix stripped. baseName should be the full media filename the JSON
// refers to (e.g., "photo.jpg").
func findMedia(baseName string, mediaNames []string) string {
	normalized := norm.NFC.String(baseName)
	for _, m := range mediaNames {
		if norm.NFC.String(m) == normalized {
			return m
		}
	}

	// Try edited suffix: JSON is "photo.jpg.json" -> baseName is "photo.jpg"
	// Media might be "photo-edited.jpg"
	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)
	for _, suffix := range editedSuffixes {
		candidate := stem + suffix + ext
		candidateNorm := norm.NFC.String(candidate)
		for _, m := range mediaNames {
			if norm.NFC.String(m) == candidateNorm {
				return m
			}
		}
	}

	return ""
}

// findMediaByPrefix matches a truncated JSON base (46 chars) as a prefix of media filenames.
func findMediaByPrefix(prefix string, mediaNames []string) string {
	normalizedPrefix := norm.NFC.String(prefix)
	for _, m := range mediaNames {
		if strings.HasPrefix(norm.NFC.String(m), normalizedPrefix) {
			return m
		}
	}

	// Also try with edited suffixes stripped from the media name
	for _, m := range mediaNames {
		ext := filepath.Ext(m)
		stem := strings.TrimSuffix(m, ext)
		for _, suffix := range editedSuffixes {
			stripped := strings.TrimSuffix(stem, suffix) + ext
			if strings.HasPrefix(norm.NFC.String(stripped), normalizedPrefix) {
				return m
			}
		}
	}

	return ""
}

// yearFolderRe matches Google Takeout's date-based folder names like "Photos from 2022".
// Valid years: 1800–1899 (18xx), 1900–1999 (19xx), and 2000–2099 (20xx).
var yearFolderRe = regexp.MustCompile(`^Photos from (18|19|20)\d{2}$`)

// isYearFolder reports whether name is a Google Takeout year folder.
func isYearFolder(name string) bool {
	return yearFolderRe.MatchString(name)
}

// mediaEntry represents a single media file found in a Takeout zip.
type mediaEntry struct {
	zipPath      string
	entryName    string    // full path within the zip
	folderName   string    // immediate parent folder name
	basename     string
	size         uint64    // uncompressed file size
	isYearFolder bool
	skip         bool      // true if deduped away
	jsonEntry    *zipEntry // matched JSON sidecar, if any
	zipModTime   time.Time // modification time from zip entry header
}

// zipEntry is a lightweight reference to a zip file entry (used for JSON sidecars).
type zipEntry struct {
	zipPath   string
	entryName string
}

// scanIndex holds the results of scanning all Takeout zip files.
type scanIndex struct {
	media []*mediaEntry
}

// folderContents groups media and JSON entries found in a single folder.
// The same folder may span multiple zip parts; jsonEntries stores all
// occurrences so matching can prefer the sidecar from the same zip as
// the media file.
type folderContents struct {
	mediaEntries []*mediaEntry
	jsonEntries  map[string][]*zipEntry // basename -> all zipEntries across zips
}

// scanZips reads directory entries from all provided zip files, classifies them,
// matches JSON sidecars to media, and deduplicates year-folder entries that also
// appear in an album folder (same basename and uncompressed size).
//
// JSON sidecars are matched to media across all zip files, not just within the
// same zip. Google Takeout splits large exports into multiple zip parts, and a
// folder's media and JSON sidecar may end up in different parts.
func scanZips(ctx context.Context, zipPaths []string) (*scanIndex, error) {
	// Collect all entries across all zips, grouped by folder name.
	// The same folder can appear in multiple zip parts.
	allFolders := make(map[string]*folderContents)

	for _, zipPath := range zipPaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := scanOneZip(zipPath, allFolders); err != nil {
			return nil, err
		}
	}

	// Match JSON sidecars to media within each folder (across all zips).
	var allMedia []*mediaEntry
	type dedupKey struct {
		basename string
		size     uint64
	}
	albumKeys := make(map[dedupKey]bool)

	for _, fc := range allFolders {
		mediaNames := make([]string, len(fc.mediaEntries))
		for i, me := range fc.mediaEntries {
			mediaNames[i] = me.basename
		}

		// Build a map from media basename to all matching media entries
		// (same basename can appear in multiple zips within the same folder).
		mediaByName := make(map[string][]*mediaEntry)
		for _, me := range fc.mediaEntries {
			mediaByName[me.basename] = append(mediaByName[me.basename], me)
		}

		for jsonBase, zes := range fc.jsonEntries {
			matched := matchJSONToMedia(jsonBase, mediaNames)
			if matched == "" {
				continue
			}
			// Assign each media entry its best sidecar: prefer same-zip,
			// fall back to first available cross-zip sidecar.
			for _, me := range mediaByName[matched] {
				var best *zipEntry
				for _, ze := range zes {
					if ze.zipPath == me.zipPath {
						best = ze
						break
					}
					if best == nil {
						best = ze
					}
				}
				me.jsonEntry = best
			}
		}

		shareSidecarsWithEdited(fc.mediaEntries)

		for _, me := range fc.mediaEntries {
			allMedia = append(allMedia, me)
			if !me.isYearFolder {
				albumKeys[dedupKey{basename: normalizedBasename(me.basename), size: me.size}] = true
			}
		}
	}

	// Mark year-folder entries as skipped when an album entry
	// with the same basename and size exists.
	for _, me := range allMedia {
		if me.isYearFolder {
			key := dedupKey{basename: normalizedBasename(me.basename), size: me.size}
			if albumKeys[key] {
				me.skip = true
			}
		}
	}

	return &scanIndex{media: allMedia}, nil
}

// shareSidecarsWithEdited gives edited copies that have no sidecar the one that
// belongs to their original in the same folder.
func shareSidecarsWithEdited(entries []*mediaEntry) {
	sidecars := make(map[string]*zipEntry)
	for _, me := range entries {
		if me.jsonEntry != nil {
			sidecars[norm.NFC.String(me.basename)] = me.jsonEntry
		}
	}
	for _, me := range entries {
		if me.jsonEntry != nil {
			continue
		}
		if original := originalOfEdited(me.basename); original != "" {
			me.jsonEntry = sidecars[original]
		}
	}
}

// scanOneZip scans a single zip file and adds its media and JSON entries to
// allFolders, grouped by folder name. The same folder may span multiple zips.
func scanOneZip(zipPath string, allFolders map[string]*folderContents) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip %s: %w", zipPath, err)
	}
	defer func() { _ = r.Close() }()

	for _, f := range r.File {
		name := f.Name
		// Only handle entries under "Google Photos/" with a subfolder.
		// Google Takeout zips may use either "Google Photos/..." or
		// "Takeout/Google Photos/..." as the top-level path.
		var rest string
		switch {
		case strings.HasPrefix(name, "Takeout/Google Photos/"):
			rest = strings.TrimPrefix(name, "Takeout/Google Photos/")
		case strings.HasPrefix(name, "Google Photos/"):
			rest = strings.TrimPrefix(name, "Google Photos/")
		default:
			continue
		}
		// Skip the top-level directory entry itself.
		if rest == "" || strings.HasSuffix(name, "/") {
			continue
		}

		parts := strings.SplitN(rest, "/", 2)
		if len(parts) != 2 {
			// File directly under "Google Photos/" with no subfolder — treat as album.
			parts = []string{"", rest}
		}
		folder := parts[0]
		base := parts[1]

		if _, ok := allFolders[folder]; !ok {
			allFolders[folder] = &folderContents{
				jsonEntries: make(map[string][]*zipEntry),
			}
		}
		fc := allFolders[folder]

		lowerBase := strings.ToLower(base)
		if strings.HasSuffix(lowerBase, ".json") {
			fc.jsonEntries[base] = append(fc.jsonEntries[base], &zipEntry{zipPath: zipPath, entryName: name})
			continue
		}

		if !media.IsSupportedFile(base) {
			continue
		}

		entry := &mediaEntry{
			zipPath:      zipPath,
			entryName:    name,
			folderName:   folder,
			basename:     base,
			size:         f.UncompressedSize64,
			isYearFolder: isYearFolder(folder),
			zipModTime:   f.Modified,
		}
		fc.mediaEntries = append(fc.mediaEntries, entry)
	}

	return nil
}

