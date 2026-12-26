package google

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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

// matchJSONToMedia finds the media filename that a JSON sidecar describes.
// Returns empty string if it describes none of mediaNames.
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
//   - An edited file ("photo-edited.jpg") has no sidecar of its own; the sidecar
//     describes its original. The original's name is returned even if only edited
//     copies are present, so that all of them can find it; see assignSidecars.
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

// originalOfEdited returns the filename an edited copy was made from. A counter
// can be on either side of the suffix: "photo-edited(1).jpg" and
// "photo(1)-edited.jpg" both come from "photo(1).jpg".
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

// findMedia returns the name in mediaNames equal to baseName, or baseName itself
// if only an edited copy of it is present. baseName should be the full media
// filename the JSON refers to (e.g., "photo.jpg").
func findMedia(baseName string, mediaNames []string) string {
	normalized := norm.NFC.String(baseName)
	for _, m := range mediaNames {
		if norm.NFC.String(m) == normalized {
			return m
		}
	}

	for _, m := range mediaNames {
		if originalOfEdited(m) == normalized {
			return normalized
		}
	}

	return ""
}

// findMediaByPrefix matches a truncated JSON base (46 chars) as a prefix of media
// filenames. Unedited files come first, then the originals of edited copies. An
// edited copy's own name is the last resort.
func findMediaByPrefix(prefix string, mediaNames []string) string {
	normalizedPrefix := norm.NFC.String(prefix)
	editedMatch := ""
	for _, m := range mediaNames {
		if !strings.HasPrefix(norm.NFC.String(m), normalizedPrefix) {
			continue
		}
		if originalOfEdited(m) == "" {
			return m
		}
		if editedMatch == "" {
			editedMatch = m
		}
	}

	for _, m := range mediaNames {
		if original := originalOfEdited(m); original != "" && strings.HasPrefix(original, normalizedPrefix) {
			return original
		}
	}

	return editedMatch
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
	fileIndex    int       // position in the zip, since a zip can repeat a path
	folderName   string    // immediate parent folder name
	basename     string
	size         uint64    // uncompressed file size
	crc32        uint32    // checksum of the uncompressed file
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
	media   []*mediaEntry
	outside map[string]int // photos and videos outside "Google Photos", by folder
	zips    map[string]zipID
}

// zipID identifies the contents of a zip file.
type zipID [sha256.Size]byte

// identifyZip combines the name, size, checksum and date of every entry, which is all
// that the import uses. The size and date of the zip file itself can stay the same when
// the contents change.
func identifyZip(r *zip.ReadCloser) zipID {
	h := sha256.New()
	for _, f := range r.File {
		_, _ = fmt.Fprintf(h, "%q %d %08x %d\n", f.Name, f.UncompressedSize64, f.CRC32, f.Modified.UnixNano()) // a hash cannot fail
	}
	return zipID(h.Sum(nil))
}

// openZip opens a zip file that was scanned. It returns an error if the contents have
// changed since then.
func (s *scanIndex) openZip(path string) (*zip.ReadCloser, error) {
	r, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("opening zip %s: %w", path, err)
	}
	if identifyZip(r) != s.zips[path] {
		_ = r.Close()
		return nil, fmt.Errorf("%s changed during the import, so run the import again", path)
	}
	return r, nil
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
// appear in an album folder (same basename, size and checksum).
//
// JSON sidecars are matched to media across all zip files, not just within the
// same zip. Google Takeout splits large exports into multiple zip parts, and a
// folder's media and JSON sidecar may end up in different parts.
func scanZips(ctx context.Context, zipPaths []string) (*scanIndex, error) {
	// Collect all entries across all zips, grouped by folder name.
	// The same folder can appear in multiple zip parts.
	allFolders := make(map[string]*folderContents)
	outside := make(map[string]int)
	zips := make(map[string]zipID)

	for _, zipPath := range zipPaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id, err := scanOneZip(zipPath, allFolders, outside)
		if err != nil {
			return nil, err
		}
		zips[zipPath] = id
	}

	// Match JSON sidecars to media within each folder (across all zips).
	var allMedia []*mediaEntry
	type dedupKey struct {
		basename string
		size     uint64
		crc32    uint32
	}
	keyOf := func(me *mediaEntry) dedupKey {
		return dedupKey{basename: normalizedBasename(me.basename), size: me.size, crc32: me.crc32}
	}
	albumKeys := make(map[dedupKey]bool)

	for _, fc := range allFolders {
		assignSidecars(fc)

		for _, me := range fc.mediaEntries {
			allMedia = append(allMedia, me)
			if !me.isYearFolder {
				albumKeys[keyOf(me)] = true
			}
		}
	}

	// Mark year-folder entries as skipped when an album entry
	// with the same basename and contents exists.
	for _, me := range allMedia {
		if me.isYearFolder && albumKeys[keyOf(me)] {
			me.skip = true
		}
	}

	return &scanIndex{media: allMedia, outside: outside, zips: zips}, nil
}

// assignSidecars matches the JSON sidecars in a folder to its media entries.
// Edited copies without a sidecar of their own use their original's.
func assignSidecars(fc *folderContents) {
	mediaNames := make([]string, len(fc.mediaEntries))
	for i, me := range fc.mediaEntries {
		mediaNames[i] = me.basename
	}

	// The same filename can appear in several zips with different sidecars, so
	// keep every candidate. Sorted order keeps the result deterministic.
	sidecars := make(map[string][]*zipEntry) // NFC media filename -> candidates
	for _, jsonBase := range slices.Sorted(maps.Keys(fc.jsonEntries)) {
		if matched := matchJSONToMedia(jsonBase, mediaNames); matched != "" {
			name := norm.NFC.String(matched)
			sidecars[name] = append(sidecars[name], fc.jsonEntries[jsonBase]...)
		}
	}

	for _, me := range fc.mediaEntries {
		candidates := sidecars[norm.NFC.String(me.basename)]
		if len(candidates) == 0 {
			candidates = sidecars[originalOfEdited(me.basename)]
		}
		me.jsonEntry = pickSidecar(candidates, me.zipPath)
	}
}

// pickSidecar returns the candidate from the given zip, or the first one if that
// zip has none. Returns nil if there are no candidates.
func pickSidecar(candidates []*zipEntry, zipPath string) *zipEntry {
	for _, ze := range candidates {
		if ze.zipPath == zipPath {
			return ze
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return nil
}

// scanOneZip scans a single zip file and adds its media and JSON entries to
// allFolders, grouped by folder name. The same folder may span multiple zips. It
// counts media in other places in outside.
func scanOneZip(zipPath string, allFolders map[string]*folderContents, outside map[string]int) (zipID, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return zipID{}, fmt.Errorf("open zip %s: %w", zipPath, err)
	}
	defer func() { _ = r.Close() }()

	for i, f := range r.File {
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
			if media.IsSupportedFile(name) {
				outside[topFolder(name)]++
			}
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

		// Extract files of unknown types too, since this folder holds little else
		// and a photo that is not extracted would be lost without notice.
		if ext := filepath.Ext(lowerBase); ext == ".html" || ext == ".htm" || ext == ".csv" {
			continue
		}

		entry := &mediaEntry{
			zipPath:      zipPath,
			entryName:    name,
			fileIndex:    i,
			folderName:   folder,
			basename:     base,
			size:         f.UncompressedSize64,
			crc32:        f.CRC32,
			isYearFolder: isYearFolder(folder),
			zipModTime:   f.Modified,
		}
		fc.mediaEntries = append(fc.mediaEntries, entry)
	}

	return identifyZip(r), nil
}

// topFolder returns the folder of a zip entry that corresponds to one Google
// product, such as "Takeout/Drive".
func topFolder(name string) string {
	parts := strings.Split(name, "/")
	if parts[0] == "Takeout" && len(parts) > 2 {
		return parts[0] + "/" + parts[1]
	}
	if len(parts) > 1 {
		return parts[0]
	}
	return "the top folder"
}

// zipPartRe matches the name of one part of an export, such as
// "takeout-20240101T000000Z-001.zip".
var zipPartRe = regexp.MustCompile(`^(.*-)(\d{3})\.(?i:zip)$`)

// missingParts returns the names of zip files that are absent although a later part
// of the same export is present.
func missingParts(zipPaths []string) []string {
	parts := make(map[string][]int)
	for _, path := range zipPaths {
		if m := zipPartRe.FindStringSubmatch(filepath.Base(path)); m != nil {
			n, err := strconv.Atoi(m[2])
			if err == nil {
				parts[m[1]] = append(parts[m[1]], n)
			}
		}
	}
	var missing []string
	for _, prefix := range slices.Sorted(maps.Keys(parts)) {
		for n := range slices.Max(parts[prefix]) {
			if n > 0 && !slices.Contains(parts[prefix], n) {
				missing = append(missing, fmt.Sprintf("%s%03d.zip", prefix, n))
			}
		}
	}
	return missing
}
