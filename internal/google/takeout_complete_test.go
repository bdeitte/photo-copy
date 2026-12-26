package google

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/briandeitte/photo-copy/internal/transfer"
)

// zipFile is one entry of a test zip. Unlike a map, a slice of these can repeat a
// path and has a fixed order.
type zipFile struct{ name, content string }

func writeZip(t *testing.T, path string, files ...zipFile) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	for _, file := range files {
		entry, err := w.Create(file.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(file.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(w.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
}

func importAll(t *testing.T, takeoutDir, outputDir string) *transfer.Result {
	t.Helper()
	result, err := ImportTakeout(context.Background(), takeoutDir, outputDir, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func assertContents(t *testing.T, dir string, want ...string) {
	t.Helper()
	if got := readOutputContents(t, dir); !slices.Equal(got, want) {
		t.Errorf("output contents = %q, want %q", got, want)
	}
}

func assertWarning(t *testing.T, result *transfer.Result, want string) {
	t.Helper()
	for _, w := range result.Warnings {
		if strings.Contains(w.File+": "+w.Message, want) {
			return
		}
	}
	t.Errorf("no warning contains %q, got %v", want, result.Warnings)
}

func TestImportTakeout_ResumeKeepsSameNameInOneFolder(t *testing.T) {
	takeoutDir, outputDir := t.TempDir(), t.TempDir()
	writeZip(t, filepath.Join(takeoutDir, "a.zip"), zipFile{"Google Photos/Trip/IMG_1.png", "first"})
	writeZip(t, filepath.Join(takeoutDir, "b.zip"), zipFile{"Google Photos/Trip/IMG_1.png", "second"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := ImportTakeout(ctx, takeoutDir, outputDir, nil, true, withAfterExtract(cancel)); !errors.Is(err, context.Canceled) {
		t.Fatalf("first run: error = %v, want context.Canceled", err)
	}
	result := importAll(t, takeoutDir, outputDir)
	if result.Succeeded != 1 || result.Skipped != 1 {
		t.Errorf("second run: succeeded=%d skipped=%d, want 1 and 1", result.Succeeded, result.Skipped)
	}
	assertContents(t, filepath.Join(outputDir, "Trip"), "first", "second")
}

func TestImportTakeout_AlbumLogFromEarlierVersion(t *testing.T) {
	takeoutDir, outputDir := t.TempDir(), t.TempDir()
	writeZip(t, filepath.Join(takeoutDir, "a.zip"),
		zipFile{"Google Photos/Trip/one.png", "one"},
		zipFile{"Google Photos/Trip/two.png", "two"}, zipFile{"Google Photos/Trip/two.png", "other two"})
	log := filepath.Join("Trip", "one.png") + "\n" + filepath.Join("Trip", "two.png") + "\n"
	if err := os.WriteFile(filepath.Join(outputDir, importLogFile), []byte(log), 0644); err != nil {
		t.Fatal(err)
	}
	// Only one of two copies was logged, and it is unknown which one.
	if result := importAll(t, takeoutDir, outputDir); result.Succeeded != 2 || result.Skipped != 1 {
		t.Errorf("succeeded=%d skipped=%d, want 2 and 1", result.Succeeded, result.Skipped)
	}
}

func TestImportTakeout_KeepsEveryDifferentPhoto(t *testing.T) {
	takeoutDir, outputDir := t.TempDir(), t.TempDir()
	writeZip(t, filepath.Join(takeoutDir, "a.zip"),
		zipFile{"Google Photos/Trip/IMG_1.png", "same size 1"},
		zipFile{"Google Photos/Photos from 2020/IMG_1.png", "same size 2"},
		// A zip can hold one path twice.
		zipFile{"Google Photos/Photos from 2020/IMG_2.png", "2a"},
		zipFile{"Google Photos/Photos from 2020/IMG_2.png", "2b"},
		zipFile{"Google Photos/Photos from 2020/PXL_3.MP", "motion photo"},
		zipFile{"Google Photos/Photos from 2020/sub/IMG_4.png", "nested"})

	if result := importAll(t, takeoutDir, outputDir); result.Succeeded != 6 || result.Failed != 0 {
		t.Errorf("succeeded=%d failed=%d, want 6 and 0: %v", result.Succeeded, result.Failed, result.Errors)
	}
	assertContents(t, filepath.Join(outputDir, "Trip"), "same size 1")
	assertContents(t, outputDir, "2a", "2b", "same size 2")
	assertContents(t, filepath.Join(outputDir, "sub"), "nested")
	if _, err := os.Stat(filepath.Join(outputDir, "PXL_3.MP")); err != nil {
		t.Error(err)
	}
}

func TestImportTakeout_RejectsPathOutsideOutput(t *testing.T) {
	takeoutDir, parent := t.TempDir(), t.TempDir()
	writeZip(t, filepath.Join(takeoutDir, "a.zip"), zipFile{"Google Photos/Trip/../../evil.png", "evil"})
	if result := importAll(t, takeoutDir, filepath.Join(parent, "out")); result.Failed != 1 {
		t.Errorf("failed = %d, want 1", result.Failed)
	}
	assertContents(t, parent)
}

func TestImportTakeout_DamagedEntryIsNotSaved(t *testing.T) {
	takeoutDir, outputDir := t.TempDir(), t.TempDir()
	path := filepath.Join(takeoutDir, "a.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	entry, err := w.CreateRaw(&zip.FileHeader{
		Name: "Google Photos/Trip/IMG_1.png", CRC32: 1, CompressedSize64: 4, UncompressedSize64: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(w.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}

	if result := importAll(t, takeoutDir, outputDir); result.Failed != 1 || result.Succeeded != 0 {
		t.Errorf("succeeded=%d failed=%d, want 0 and 1", result.Succeeded, result.Failed)
	}
	if entries, err := os.ReadDir(filepath.Join(outputDir, "Trip")); err != nil || len(entries) != 0 {
		t.Errorf("files left behind: %v (error %v)", entries, err)
	}
}

func TestImportTakeout_ZipLostDuringImport(t *testing.T) {
	takeoutDir, outputDir := t.TempDir(), t.TempDir()
	paths := []string{filepath.Join(takeoutDir, "a.zip"), filepath.Join(takeoutDir, "b.zip")}
	writeZip(t, paths[0], zipFile{"Google Photos/Trip/a.png", "a"})
	writeZip(t, paths[1], zipFile{"Google Photos/Trip/b.png", "b"})
	broken := false
	result, err := ImportTakeout(context.Background(), takeoutDir, outputDir, nil, true, withAfterExtract(func() {
		if broken {
			return
		}
		broken = true
		// The order of the zips is not fixed, so damage both.
		for _, path := range paths {
			if err := os.WriteFile(path, []byte("damaged"), 0644); err != nil {
				t.Error(err)
			}
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if result.Succeeded != 1 || result.Failed != 1 {
		t.Errorf("succeeded=%d failed=%d, want 1 and 1", result.Succeeded, result.Failed)
	}
}

func TestImportTakeout_WarnsAboutWhatIsNotImported(t *testing.T) {
	takeoutDir := t.TempDir()
	writeZip(t, filepath.Join(takeoutDir, "takeout-20240101T000000Z-001.zip"),
		zipFile{"Takeout/Google Fotos/Fotos von 2020/IMG_1.jpg", "a"},
		zipFile{"Takeout/Google Fotos/Fotos von 2020/IMG_2.jpg", "b"})
	writeZip(t, filepath.Join(takeoutDir, "takeout-20240101T000000Z-003.zip"))
	if err := os.WriteFile(filepath.Join(takeoutDir, "takeout-x-001.tgz"), nil, 0644); err != nil {
		t.Fatal(err)
	}

	result := importAll(t, takeoutDir, t.TempDir())
	assertWarning(t, result, `"Takeout/Google Fotos" were not imported`)
	assertWarning(t, result, "is: 2 ")
	assertWarning(t, result, "takeout-20240101T000000Z-002.zip")
	assertWarning(t, result, "takeout-x-001.tgz")
	assertWarning(t, result, "no photos or videos were found")
	if len(result.Warnings) != 4 {
		t.Errorf("got %d warnings, want 4: %v", len(result.Warnings), result.Warnings)
	}
}

func TestImportTakeout_WarnsWhenMetadataIsNotAdded(t *testing.T) {
	takeoutDir, outputDir := t.TempDir(), t.TempDir()
	writeZip(t, filepath.Join(takeoutDir, "a.zip"),
		zipFile{"Google Photos/Trip/a.jpg", "not really a JPEG"},
		zipFile{"Google Photos/Trip/a.jpg.json", `{"title":"a.jpg","photoTakenTime":{"timestamp":"1640000000"}}`})
	result := importAll(t, takeoutDir, outputDir)
	if result.Succeeded != 1 {
		t.Errorf("succeeded = %d, want 1", result.Succeeded)
	}
	assertWarning(t, result, filepath.Join("Trip", "a.jpg")+": saved, but not all metadata was added")
	info, err := os.Stat(filepath.Join(outputDir, "Trip", "a.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Unix() != 1640000000 {
		t.Errorf("file time = %v, want the date from the sidecar", info.ModTime())
	}
}

func TestImportTakeout_KeepsExistingPartFile(t *testing.T) {
	takeoutDir, outputDir := t.TempDir(), t.TempDir()
	mine := filepath.Join(outputDir, "IMG_1.png.part")
	if err := os.WriteFile(mine, []byte("mine"), 0644); err != nil {
		t.Fatal(err)
	}
	// This name is valid, but not with a suffix added to it.
	long := strings.Repeat("a", 250) + ".png"
	writeZip(t, filepath.Join(takeoutDir, "a.zip"),
		zipFile{"Google Photos/IMG_1.png", "photo"}, zipFile{"Google Photos/" + long, "long name"})

	if result := importAll(t, takeoutDir, outputDir); result.Succeeded != 2 {
		t.Errorf("succeeded = %d, want 2: %v", result.Succeeded, result.Errors)
	}
	assertContents(t, outputDir, "long name", "photo")
	if data, err := os.ReadFile(mine); err != nil || string(data) != "mine" {
		t.Errorf("existing file contains %q (error %v), want it unchanged", data, err)
	}
	if left, err := filepath.Glob(filepath.Join(outputDir, ".photo-copy-*.part")); err != nil || len(left) != 0 {
		t.Errorf("temporary files left behind: %v (error %v)", left, err)
	}
}

func TestImportTakeout_OnlyTarFiles(t *testing.T) {
	takeoutDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(takeoutDir, "takeout-001.tgz"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ImportTakeout(context.Background(), takeoutDir, t.TempDir(), nil, false)
	if err == nil || !strings.Contains(err.Error(), "takeout-001.tgz") || !strings.Contains(err.Error(), "choose .zip") {
		t.Errorf("error = %v, want one that names the file and the right format", err)
	}
}

func TestImportTakeout_ZipReplacedDuringImport(t *testing.T) {
	takeoutDir, outputDir := t.TempDir(), t.TempDir()
	names := []string{"a", "b"}
	write := func(content string) {
		for _, name := range names {
			writeZip(t, filepath.Join(takeoutDir, name+".zip"), zipFile{"Google Photos/Trip/" + name + ".png", name + content})
		}
	}
	write(" original")
	replaced := false
	result, err := ImportTakeout(context.Background(), takeoutDir, outputDir, nil, true, withAfterExtract(func() {
		if !replaced {
			replaced = true
			write(" replaced")
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if result.Succeeded != 1 || result.Failed != 1 {
		t.Errorf("succeeded=%d failed=%d, want 1 and 1", result.Succeeded, result.Failed)
	}
	// The original must still be imported once it is back.
	write(" original")
	importAll(t, takeoutDir, outputDir)
	assertContents(t, filepath.Join(outputDir, "Trip"), "a original", "b original")
}

func TestImportTakeout_AnyChangeToZipDuringImport(t *testing.T) {
	const dir = "Google Photos/Trip/"
	photo := zipFile{dir + "b.png", "b"}
	sidecar := zipFile{dir + "b.png.json", `{"photoTakenTime":{"timestamp":"1500000000"}}`}
	newSidecar := zipFile{dir + "b.png.json", `{"photoTakenTime":{"timestamp":"1600000000"}}`}
	extra := zipFile{dir + "new.png", "new"}

	tests := map[string]struct {
		zipName       string // the zip that is replaced
		before, after []zipFile
		other         []zipFile // contents of b.zip if another zip is replaced
		want          []string  // contents after a second import
	}{
		"photo added":                  {"b.zip", []zipFile{photo}, []zipFile{photo, extra}, nil, []string{"a", "b", "new"}},
		"sidecar changed":              {"b.zip", []zipFile{photo, sidecar}, []zipFile{photo, newSidecar}, nil, []string{"a", "b"}},
		"sidecar in other zip changed": {"c.zip", []zipFile{sidecar}, []zipFile{newSidecar}, []zipFile{photo}, []string{"a", "b"}},
		"sidecar in other zip lost":    {"c.zip", []zipFile{sidecar}, []zipFile{}, []zipFile{photo}, []string{"a", "b"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			takeoutDir, outputDir := t.TempDir(), t.TempDir()
			writeZip(t, filepath.Join(takeoutDir, "a.zip"), zipFile{dir + "a.png", "a"})
			if tt.other != nil {
				writeZip(t, filepath.Join(takeoutDir, "b.zip"), tt.other...)
			}
			replaced := filepath.Join(takeoutDir, tt.zipName)
			writeZip(t, replaced, tt.before...)

			result, err := ImportTakeout(context.Background(), takeoutDir, outputDir, nil, false, withAfterExtract(func() {
				writeZip(t, replaced, tt.after...)
			}))
			if err != nil {
				t.Fatal(err)
			}
			if result.Succeeded != 1 || result.Failed != 1 {
				t.Errorf("succeeded=%d failed=%d, want 1 and 1: %v", result.Succeeded, result.Failed, result.Errors)
			}
			importAll(t, takeoutDir, outputDir)
			assertContents(t, filepath.Join(outputDir, "Trip"), tt.want...)
		})
	}
}

func TestImportTakeout_WarnsAboutZipChangedAfterItsUse(t *testing.T) {
	const dir = "Google Photos/Trip/"
	details := zipFile{dir + "b.png.json", `{"photoTakenTime":{"timestamp":"1500000000"}}`}
	tests := map[string]struct {
		zipName string
		before  []zipFile
	}{
		// The first photo comes from the zip that is replaced, and so does the second.
		"zip in use": {"a.zip", []zipFile{{dir + "a.png", "a"}, {dir + "b.png", "b"}}},
		// Nothing in this zip was needed, so it is not opened after the scan.
		"zip not in use": {"c.zip", nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			takeoutDir, outputDir := t.TempDir(), t.TempDir()
			writeZip(t, filepath.Join(takeoutDir, "a.zip"), zipFile{dir + "a.png", "a"}, zipFile{dir + "b.png", "b"})
			replaced := filepath.Join(takeoutDir, tt.zipName)
			writeZip(t, replaced, tt.before...)

			result, err := ImportTakeout(context.Background(), takeoutDir, outputDir, nil, false, withAfterExtract(func() {
				// Renaming keeps the old file readable for whoever has it open.
				newZip := filepath.Join(t.TempDir(), "new.zip")
				writeZip(t, newZip, append([]zipFile{details}, tt.before...)...)
				if err := os.Rename(newZip, replaced); err != nil {
					t.Fatal(err)
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			if result.Succeeded != 2 {
				t.Errorf("succeeded = %d, want 2: %v", result.Succeeded, result.Errors)
			}
			assertWarning(t, result, "during the import: "+tt.zipName)
		})
	}

	t.Run("no change", func(t *testing.T) {
		takeoutDir := t.TempDir()
		writeZip(t, filepath.Join(takeoutDir, "a.zip"), zipFile{dir + "b.png", "b"}, details)
		if result := importAll(t, takeoutDir, t.TempDir()); len(result.Warnings) != 0 {
			t.Errorf("warnings = %v, want none", result.Warnings)
		}
	})
}

func TestImportTakeout_ZipDateChangedDuringImport(t *testing.T) {
	takeoutDir, outputDir := t.TempDir(), t.TempDir()
	// The date of the entry is the date of a photo without other details.
	write := func(date time.Time) {
		var buf bytes.Buffer
		w := zip.NewWriter(&buf)
		entry, err := w.CreateHeader(&zip.FileHeader{Name: "Google Photos/Trip/b.png", Modified: date})
		if err != nil {
			t.Fatal(err)
		}
		_, err = entry.Write([]byte("b"))
		if err := errors.Join(err, w.Close(), os.WriteFile(filepath.Join(takeoutDir, "b.zip"), buf.Bytes(), 0644)); err != nil {
			t.Fatal(err)
		}
	}
	writeZip(t, filepath.Join(takeoutDir, "a.zip"), zipFile{"Google Photos/Trip/a.png", "a"})
	write(time.Date(2020, 1, 2, 3, 4, 6, 0, time.UTC))
	result, err := ImportTakeout(context.Background(), takeoutDir, outputDir, nil, false, withAfterExtract(func() {
		write(time.Date(2021, 1, 2, 3, 4, 6, 0, time.UTC))
	}))
	if err != nil {
		t.Fatal(err)
	}
	if result.Succeeded != 1 || result.Failed != 1 {
		t.Errorf("succeeded=%d failed=%d, want 1 and 1", result.Succeeded, result.Failed)
	}
}
