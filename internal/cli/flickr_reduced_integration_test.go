//go:build integration

package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/briandeitte/photo-copy/internal/testutil/mockserver"
)

// reducedWarning is part of the summary warning about reduced-size copies.
const reducedWarning = "saved at a reduced size"

// flickrSizesFixture is a Flickr account with one item whose available sizes and
// download responses can change between runs.
type flickrSizesFixture struct {
	mock      *mockserver.FlickrMock
	outputDir string

	sizes      []map[string]any // "path" is turned into a "source" URL
	download   http.HandlerFunc // overrides the default of returning the path
	sizeCalls  int
	downloaded []string // paths requested
}

// fakeMedia returns name as file contents that are not plain text, which the download
// rejects. files removes the added byte.
func fakeMedia(name string) []byte { return []byte("\x00" + name) }

func newFlickrSizesFixture(t *testing.T) *flickrSizesFixture {
	t.Helper()
	f := &flickrSizesFixture{outputDir: t.TempDir()}
	configDir := t.TempDir()
	setupFlickrConfig(t, configDir)

	photos := []map[string]string{{"id": "1", "secret": "aaa", "server": "1", "title": "item"}}
	f.mock = mockserver.NewFlickr(t).
		OnGetPhotos(mockserver.RespondJSON(200, flickrPhotosResponse(photos, 1, 1, 1))).
		OnGetSizes(func(w http.ResponseWriter, r *http.Request) {
			f.sizeCalls++
			var sizes []map[string]any
			for _, s := range f.sizes {
				sizes = append(sizes, map[string]any{
					"label": s["label"], "width": s["width"], "height": s["height"], "media": s["media"],
					"source": f.mock.Server.URL + "/download/" + s["path"].(string),
				})
			}
			mockserver.RespondJSON(200, map[string]any{
				"sizes": map[string]any{"size": sizes}, "stat": "ok",
			})(w, r)
		}).
		OnDownload(func(w http.ResponseWriter, r *http.Request) {
			name := strings.TrimPrefix(r.URL.Path, "/download/")
			f.downloaded = append(f.downloaded, name)
			if f.download != nil {
				f.download(w, r)
				return
			}
			_, _ = w.Write(fakeMedia(name))
		}).
		Start()

	setTestEnv(t, configDir)
	t.Setenv("PHOTO_COPY_FLICKR_API_URL", f.mock.APIURL)
	return f
}

// run downloads and returns the report. It resets the recorded requests first.
func (f *flickrSizesFixture) run(t *testing.T) string {
	t.Helper()
	f.sizeCalls = 0
	f.downloaded = nil
	if err := executeCmd(t, "flickr", "download", "--no-metadata", f.outputDir); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	reports, err := filepath.Glob(filepath.Join(f.outputDir, "photo-copy-report-*"))
	if err != nil || len(reports) != 1 {
		t.Fatalf("reports = %v (err %v), want 1", reports, err)
	}
	data, err := os.ReadFile(reports[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(reports[0]); err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// files returns the names and contents of the downloaded files.
func (f *flickrSizesFixture) files(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(f.outputDir)
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string]string)
	for _, e := range entries {
		if e.Name() == "transfer.log" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(f.outputDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = strings.TrimPrefix(string(data), "\x00")
	}
	return files
}

func (f *flickrSizesFixture) wantOnlyFile(t *testing.T, name, content string) {
	t.Helper()
	files := f.files(t)
	if len(files) != 1 || files[name] != content {
		t.Errorf("files = %v, want only %s containing %q", files, name, content)
	}
}

func TestFlickrDownload_ReducedSizeIsReplacedByOriginal(t *testing.T) {
	f := newFlickrSizesFixture(t)
	reduced := []map[string]any{
		{"label": "Square", "width": 75, "height": 75, "media": "photo", "path": "square.jpg"},
		{"label": "Medium 800", "width": "800", "height": "600", "media": "photo", "path": "medium.jpg"},
		{"label": "Small", "width": 240, "height": 180, "media": "photo", "path": "small.jpg"},
	}

	// Without an original, the largest size is kept and reported.
	f.sizes = reduced
	report := f.run(t)
	f.wantOnlyFile(t, "1_aaa.jpg", "medium.jpg")
	if !strings.Contains(report, reducedWarning) {
		t.Errorf("first run should warn about the reduced size, got report:\n%s", report)
	}

	// While that has not changed, the copy is kept without downloading it again,
	// and the warning stays.
	report = f.run(t)
	f.wantOnlyFile(t, "1_aaa.jpg", "medium.jpg")
	if len(f.downloaded) != 0 {
		t.Errorf("downloaded %v again, want nothing", f.downloaded)
	}
	if !strings.Contains(report, reducedWarning) {
		t.Errorf("second run should still warn about the reduced size, got report:\n%s", report)
	}

	// Once the original is available it replaces the reduced copy, even if its
	// extension differs.
	f.sizes = append(slices.Clone(reduced),
		map[string]any{"label": "Original", "width": 4000, "height": 3000, "media": "photo", "path": "original.png"})
	report = f.run(t)
	f.wantOnlyFile(t, "1_aaa.png", "original.png")
	if !strings.Contains(report, "No warnings.") {
		t.Errorf("no warnings expected with the original, got report:\n%s", report)
	}

	// The original counts as done.
	report = f.run(t)
	if f.sizeCalls != 0 || len(f.downloaded) != 0 {
		t.Errorf("made %d size requests and downloaded %v, want none", f.sizeCalls, f.downloaded)
	}
	if !strings.Contains(report, "No warnings.") {
		t.Errorf("no warnings expected after the original, got report:\n%s", report)
	}
}

func TestFlickrDownload_ReducedCopySurvivesFailedOriginal(t *testing.T) {
	tests := []struct {
		name       string
		original   http.HandlerFunc
		wantFailed string
	}{
		{"not found", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}, "failed:    0"},
		{"cut off", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write(fakeMedia("partial"))
		}, "failed:    1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFlickrSizesFixture(t)
			large := map[string]any{"label": "Large", "width": 1024, "height": 768, "media": "photo", "path": "large.jpg"}
			f.sizes = []map[string]any{large}
			f.run(t)

			f.sizes = []map[string]any{large,
				{"label": "Original", "width": 4000, "height": 3000, "media": "photo", "path": "original.jpg"}}
			f.download = tt.original
			report := f.run(t)

			f.wantOnlyFile(t, "1_aaa.jpg", "large.jpg")
			if !slices.Equal(f.downloaded, []string{"original.jpg"}) {
				t.Errorf("downloaded %v, want only an attempt at the original", f.downloaded)
			}
			if !strings.Contains(report, tt.wantFailed) {
				t.Errorf("report should contain %q, got:\n%s", tt.wantFailed, report)
			}
			if !strings.Contains(report, reducedWarning) {
				t.Errorf("should still warn about the reduced size, got report:\n%s", report)
			}
		})
	}
}

func TestFlickrDownload_VideoWithoutOriginalIsReduced(t *testing.T) {
	f := newFlickrSizesFixture(t)
	// For a video, "Original" is only a still image. The video URLs have no
	// file extension.
	f.sizes = []map[string]any{
		{"label": "Original", "width": 1920, "height": 1080, "media": "photo", "path": "still.jpg"},
		{"label": "Video Player", "width": 1920, "height": 1080, "media": "video", "path": "player"},
		{"label": "Site MP4", "width": 640, "height": 360, "media": "video", "path": "site"},
		{"label": "HD MP4", "width": 1280, "height": 720, "media": "video", "path": "hd"},
	}

	report := f.run(t)

	f.wantOnlyFile(t, "1_aaa.mp4", "hd")
	if !strings.Contains(report, reducedWarning) {
		t.Errorf("should warn that the original video was not saved, got report:\n%s", report)
	}
}

// If no video could be downloaded, a still image is kept, but any video is better.
func TestFlickrDownload_StillImageIsReplacedByReducedVideo(t *testing.T) {
	f := newFlickrSizesFixture(t)
	f.sizes = []map[string]any{
		{"label": "Large", "width": 1024, "height": 576, "media": "photo", "path": "still.jpg"},
		{"label": "Site MP4", "width": 640, "height": 360, "media": "video", "path": "site"},
		{"label": "HD MP4", "width": 1280, "height": 720, "media": "video", "path": "hd"},
	}
	missing := map[string]bool{"site": true, "hd": true}
	f.download = func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/download/")
		if missing[name] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(fakeMedia(name))
	}

	f.run(t)
	f.wantOnlyFile(t, "1_aaa.jpg", "still.jpg")

	// While the videos are still missing, the still image is kept.
	report := f.run(t)
	f.wantOnlyFile(t, "1_aaa.jpg", "still.jpg")
	if !slices.Equal(f.downloaded, []string{"hd", "site"}) {
		t.Errorf("downloaded %v, want an attempt at each video only", f.downloaded)
	}
	if !strings.Contains(report, reducedWarning) {
		t.Errorf("should still warn about the reduced copy, got report:\n%s", report)
	}

	missing["hd"] = false
	report = f.run(t)
	f.wantOnlyFile(t, "1_aaa.mp4", "hd")
	if !strings.Contains(report, reducedWarning) {
		t.Errorf("should warn that the original video was not saved, got report:\n%s", report)
	}

	// The reduced video is now only replaced by the original.
	f.run(t)
	f.wantOnlyFile(t, "1_aaa.mp4", "hd")
	if len(f.downloaded) != 0 {
		t.Errorf("downloaded %v again, want nothing", f.downloaded)
	}
}

func TestFlickrDownload_MissingReducedCopyIsDownloadedAgain(t *testing.T) {
	f := newFlickrSizesFixture(t)
	f.sizes = []map[string]any{
		{"label": "Large", "width": 1024, "height": 768, "media": "photo", "path": "large.jpg"},
	}
	f.run(t)
	if err := os.Remove(filepath.Join(f.outputDir, "1_aaa.jpg")); err != nil {
		t.Fatal(err)
	}

	report := f.run(t)

	f.wantOnlyFile(t, "1_aaa.jpg", "large.jpg")
	if !strings.Contains(report, reducedWarning) {
		t.Errorf("should warn about the reduced size, got report:\n%s", report)
	}
}
