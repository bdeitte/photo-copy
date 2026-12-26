// Package media finds photos and videos and recognizes their file types.
package media

import (
	"path/filepath"
	"strings"
)

// Files with other extensions are not copied, so leaving one out of these lists
// means that photos are missing from a backup.
var (
	supportedExtensions = extensionSet(
		".jpg", ".jpeg", ".jpe", ".jfif", ".png", ".tiff", ".tif", ".gif", ".bmp",
		".heic", ".heif", ".avif", ".webp", ".jxl",
		".mp4", ".mov", ".m4v", ".avi", ".mkv", ".webm", ".wmv",
		".mpg", ".mpeg", ".mts", ".m2ts", ".3gp", ".3g2",
	)
	rawExtensions = extensionSet(
		".dng", ".cr2", ".cr3", ".crw", ".nef", ".nrw", ".arw", ".sr2", ".srf",
		".raf", ".rw2", ".orf", ".pef", ".srw", ".x3f", ".rwl", ".3fr", ".iiq", ".gpr", ".raw",
	)
)

func extensionSet(exts ...string) map[string]bool {
	set := make(map[string]bool, len(exts))
	for _, ext := range exts {
		set[ext] = true
	}
	return set
}

// IsSupportedFile reports whether filename has a supported media file extension.
func IsSupportedFile(filename string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	return supportedExtensions[ext] || rawExtensions[ext]
}

// IsRaw reports whether filename has the extension of a camera RAW format.
func IsRaw(filename string) bool {
	return rawExtensions[strings.ToLower(filepath.Ext(filename))]
}

// SupportedExtensions returns the set of supported file extensions (lowercase, with leading dot).
func SupportedExtensions() []string {
	exts := make([]string, 0, len(supportedExtensions)+len(rawExtensions))
	for ext := range supportedExtensions {
		exts = append(exts, ext)
	}
	for ext := range rawExtensions {
		exts = append(exts, ext)
	}
	return exts
}
