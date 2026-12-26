package media

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/briandeitte/photo-copy/internal/transfer"
)

// Found is the result of scanning a directory for files to upload.
type Found struct {
	Files   []string       // relative paths of the files to upload
	Ignored map[string]int // number of files left out, by lowercase extension
	Links   []string       // relative paths of linked directories, which are not scanned
}

// Scan walks dir recursively and finds the files that accept allows by name.
// dir itself can be a symbolic link. It stops if ctx is cancelled.
func Scan(ctx context.Context, dir string, accept func(name string) bool) (*Found, error) {
	// WalkDir does not follow a link, even if it is the directory to walk.
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}

	found := &Found{Ignored: make(map[string]int)}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return fmt.Errorf("computing relative path: %w", err)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := os.Stat(path)
			if err == nil && target.IsDir() {
				found.Links = append(found.Links, rel)
				return nil
			}
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			// Trying to upload a broken link reports it as a failed file.
		}
		switch {
		case isOwnOrSystemFile(d.Name()):
		case accept(d.Name()):
			found.Files = append(found.Files, rel)
		default:
			found.Ignored[strings.ToLower(filepath.Ext(d.Name()))]++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return found, nil
}

// isOwnOrSystemFile reports whether a file is known not to be the user's data: the
// logs and reports of this program, .DS_Store, and the "._photo.jpg" files that
// macOS adds on some drives, which are not photos despite their extension.
func isOwnOrSystemFile(name string) bool {
	switch name {
	case ".DS_Store", "Thumbs.db", "transfer.log", ".photo-copy-upload.log", ".photo-copy-import.log":
		return true
	}
	return strings.HasPrefix(name, "._") || transfer.IsReport(name)
}

// Warnings describes what was left out, for the transfer summary.
func (f *Found) Warnings() []string {
	var warnings []string
	if len(f.Ignored) > 0 {
		total := 0
		var types []string
		for _, ext := range slices.Sorted(maps.Keys(f.Ignored)) {
			total += f.Ignored[ext]
			name := ext
			if name == "" {
				name = "no extension"
			}
			types = append(types, fmt.Sprintf("%s: %d", name, f.Ignored[ext]))
		}
		warnings = append(warnings, fmt.Sprintf("files not uploaded because their type is not supported here: %d (%s)",
			total, strings.Join(types, ", ")))
	}
	if len(f.Links) > 0 {
		warnings = append(warnings, fmt.Sprintf("linked directories were not scanned, so their files were not uploaded: %s",
			strings.Join(f.Links, ", ")))
	}
	return warnings
}
