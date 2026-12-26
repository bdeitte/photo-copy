//go:build integration

package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/briandeitte/photo-copy/internal/testutil/mockserver"
)

// These tests check that no file is left out without the user being told.

// startFlickrDownload serves the given photos and points the client at them.
func startFlickrDownload(t *testing.T, photos []map[string]string, download mockserver.HandlerFunc) {
	t.Helper()
	configDir := t.TempDir()
	setupFlickrConfig(t, configDir)
	var mock *mockserver.FlickrMock
	mock = mockserver.NewFlickr(t).
		OnGetPhotos(mockserver.RespondJSON(200, flickrPhotosResponse(photos, 1, 1, len(photos)))).
		OnGetSizes(func(w http.ResponseWriter, r *http.Request) {
			url := mock.Server.URL + "/download/" + r.URL.Query().Get("photo_id") + ".jpg"
			mockserver.RespondJSON(200, flickrSizesResponse(url))(w, r)
		}).
		OnDownload(download).
		Start()
	setTestEnv(t, configDir)
	t.Setenv("PHOTO_COPY_FLICKR_API_URL", mock.APIURL)
}

func TestFlickrDownload_DateRangeIncludesFirstAndLastHours(t *testing.T) {
	local := time.Local
	t.Cleanup(func() { time.Local = local })
	startFlickrDownload(t, []map[string]string{
		{"id": "1", "secret": "a", "server": "1", "datetaken": "2021-01-01 00:30:00"},
		{"id": "2", "secret": "b", "server": "1", "datetaken": "2021-12-31 23:30:00"},
	}, mockserver.RespondBytes(200, testImageData))

	for _, hours := range []int{-8, 8} {
		time.Local = time.FixedZone("test", hours*3600)
		outputDir := t.TempDir()
		if err := executeCmd(t, "flickr", "download", "--date-range", "2021-01-01:2021-12-31", outputDir); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"1_a.jpg", "2_b.jpg"} {
			if _, err := os.Stat(filepath.Join(outputDir, name)); err != nil {
				t.Errorf("UTC%+d: %s was taken in the date range but not downloaded", hours, name)
			}
		}
	}
}

func TestFlickrUpload_ReportsFilesLeftOut(t *testing.T) {
	inputDir := t.TempDir()
	configDir := t.TempDir()
	setupFlickrConfig(t, configDir)
	for _, name := range []string{"a.jpg", "b.jpg", "raw.CR2", "photo.xyz"} {
		if err := os.WriteFile(filepath.Join(inputDir, name), testImageData, 0644); err != nil {
			t.Fatal(err)
		}
	}
	mock := mockserver.NewFlickr(t).OnUpload(mockserver.RespondFlickrUploaded()).Start()
	setTestEnv(t, configDir)
	t.Setenv("PHOTO_COPY_FLICKR_UPLOAD_URL", mock.UploadURL)

	if err := executeCmd(t, "flickr", "upload", "--limit", "1", inputDir); err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, readReport(t, inputDir),
		"succeeded: 1\n", "failed:    0\n",
		"stopped by --limit",
		"type is not supported here: 2 (.cr2: 1, .xyz: 1)")
}

func TestUploads_DateRangeCountsAddUp(t *testing.T) {
	inputDir := t.TempDir()
	configDir := t.TempDir()
	setupFlickrConfig(t, configDir)
	setupGoogleConfig(t, configDir)
	for name, year := range map[string]int{"in.jpg": 2022, "out.jpg": 2019} {
		path := filepath.Join(inputDir, name)
		if err := os.WriteFile(path, testImageData, 0644); err != nil {
			t.Fatal(err)
		}
		date := time.Date(year, 6, 15, 10, 0, 0, 0, time.Local)
		if err := os.Chtimes(path, date, date); err != nil {
			t.Fatal(err)
		}
	}
	flickr := mockserver.NewFlickr(t).OnUpload(mockserver.RespondFlickrUploaded()).Start()
	google := mockserver.NewGoogle(t).
		OnUploadBytes(mockserver.RespondBytes(200, []byte("token"))).
		OnBatchCreate(mockserver.RespondMediaItemCreated()).
		Start()
	setTestEnv(t, configDir)
	t.Setenv("PHOTO_COPY_FLICKR_UPLOAD_URL", flickr.UploadURL)
	t.Setenv("PHOTO_COPY_GOOGLE_API_URL", google.BaseURL)
	t.Setenv("PHOTO_COPY_GOOGLE_TOKEN", "skip")

	for _, service := range []string{"flickr", "google"} {
		err, stderr := executeCmdCapture(t, service, "upload", "--date-range", "2021-01-01:2023-12-31", inputDir)
		if err != nil {
			t.Fatal(err)
		}
		assertContainsAll(t, stderr, "files: 1 succeeded, 1 skipped", "status: OK")
	}
}
