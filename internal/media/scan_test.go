package media

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeEmpty(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScan_ReportsWhatItLeavesOut(t *testing.T) {
	dir := t.TempDir()
	writeEmpty(t, dir, "a.jpg", filepath.Join("sub", "b.CR2"), "edits.AAE", "notes.xmp", "more.xmp",
		"._a.jpg", ".DS_Store", ".photo-copy-upload.log", "transfer.log", "photo-copy-report-x.txt",
		// These only look like files of this program.
		"photo-copy-report-vacation.jpg", ".photo-copy-b.jpg")
	other := t.TempDir()
	writeEmpty(t, other, "c.jpg")
	if err := os.Symlink(other, filepath.Join(dir, "linked")); err != nil {
		t.Skip(err)
	}

	found, err := Scan(context.Background(), dir, IsSupportedFile)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{".photo-copy-b.jpg", "a.jpg", "photo-copy-report-vacation.jpg", filepath.Join("sub", "b.CR2")}; !slices.Equal(found.Files, want) {
		t.Errorf("Files = %q, want %q", found.Files, want)
	}
	warnings := strings.Join(found.Warnings(), "\n")
	for _, want := range []string{": 3 (.aae: 1, .xmp: 2)", "not uploaded: linked"} {
		if !strings.Contains(warnings, want) {
			t.Errorf("warnings should contain %q, got:\n%s", want, warnings)
		}
	}
}

func TestScan_LinkedRoot(t *testing.T) {
	dir := t.TempDir()
	writeEmpty(t, dir, "a.jpg")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skip(err)
	}
	found, err := Scan(context.Background(), link, IsSupportedFile)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(found.Files, []string{"a.jpg"}) || len(found.Warnings()) != 0 {
		t.Errorf("Files = %q, warnings = %q, want only a.jpg", found.Files, found.Warnings())
	}
}

func TestScan_Errors(t *testing.T) {
	dir := t.TempDir()
	writeEmpty(t, dir, "a.jpg")
	if _, err := Scan(context.Background(), filepath.Join(dir, "a.jpg"), IsSupportedFile); err == nil {
		t.Error("expected an error for a file")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Scan(ctx, dir, IsSupportedFile); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}
