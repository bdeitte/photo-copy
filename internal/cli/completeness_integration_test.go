//go:build integration

package cli

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/briandeitte/photo-copy/internal/mp4meta"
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

	// Now one photo is uploaded, and the other is still outside the range.
	err, stderr := executeCmdCapture(t, "google", "upload", "--date-range", "2021-01-01:2023-12-31", inputDir)
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, stderr, "files: 0 succeeded, 2 skipped", "status: OK")
}

func TestFlickrDownload_RejectsWhatIsNotThePhoto(t *testing.T) {
	photos := []map[string]string{{"id": "1", "secret": "a", "server": "1"}}
	tests := map[string]struct {
		response mockserver.HandlerFunc
		want     string
	}{
		"error page": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html>Bad, bad panda</html>"))
		}, "text instead of the file"},
		"error page without a type": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = nil
			_, _ = w.Write([]byte("<html>Bad, bad panda</html>"))
		}, "text instead of the file"},
		"plain text error": {mockserver.RespondBytes(200, []byte("Service unavailable")), "text instead of the file"},
		"empty file":       {mockserver.RespondStatus(200), "empty file"},
		"placeholder": {func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "photo_unavailable.png") {
				_, _ = w.Write(testImageData)
				return
			}
			http.Redirect(w, r, "/download/photo_unavailable.png", http.StatusFound)
		}, "404"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			outputDir := t.TempDir()
			startFlickrDownload(t, photos, tt.response)
			if err := executeCmd(t, "flickr", "download", outputDir); err != nil {
				t.Fatal(err)
			}
			assertContainsAll(t, readReport(t, outputDir), "failed:    1\n", tt.want)
			// Neither the file nor a log entry may exist, or the photo is never retried.
			for _, unwanted := range []string{"1_a.jpg", "1_a.jpg.part", "transfer.log"} {
				if _, err := os.Stat(filepath.Join(outputDir, unwanted)); !os.IsNotExist(err) {
					t.Errorf("%s should not exist (stat error: %v)", unwanted, err)
				}
			}
		})
	}
}

func TestFlickrDownload_ReportsMissingMetadata(t *testing.T) {
	outputDir := t.TempDir()
	startFlickrDownload(t, []map[string]string{{"id": "1", "secret": "a", "server": "1", "title": "T"}},
		mockserver.RespondBytes(200, []byte("\x00not really a JPEG")))
	if err := executeCmd(t, "flickr", "download", outputDir); err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, readReport(t, outputDir), "succeeded: 1\n", "[1_a.jpg] saved, but not all metadata was added")
}

func TestFlickrDownload_StoppedEarlyReportsPartialResult(t *testing.T) {
	outputDir := t.TempDir()
	configDir := t.TempDir()
	setupFlickrConfig(t, configDir)
	photos := []map[string]string{{"id": "1", "secret": "a", "server": "1"}}
	var mock *mockserver.FlickrMock
	mock = mockserver.NewFlickr(t).
		OnGetPhotos(mockserver.RespondSequence(
			mockserver.RespondJSON(200, flickrPhotosResponse(photos, 1, 2, 2)),
			mockserver.RespondStatus(500))).
		OnGetSizes(func(w http.ResponseWriter, r *http.Request) {
			mockserver.RespondJSON(200, flickrSizesResponse(mock.Server.URL+"/download/1.jpg"))(w, r)
		}).
		OnDownload(mockserver.RespondBytes(200, testImageData)).
		Start()
	setTestEnv(t, configDir)
	t.Setenv("PHOTO_COPY_FLICKR_API_URL", mock.APIURL)

	if err := executeCmd(t, "flickr", "download", outputDir); err == nil {
		t.Fatal("expected an error")
	}
	assertContainsAll(t, readReport(t, outputDir), "succeeded: 1\n", "transfer stopped early")
}

func TestFlickrDownload_UploadDateDoesNotReplaceCameraDate(t *testing.T) {
	recorded := time.Date(2015, 3, 4, 5, 6, 7, 0, time.UTC)
	source := filepath.Join(t.TempDir(), "video.mp4")
	if err := os.WriteFile(source, buildMinimalMP4(), 0644); err != nil {
		t.Fatal(err)
	}
	if err := mp4meta.SetCreationTime(source, recorded); err != nil {
		t.Fatal(err)
	}
	video, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}

	outputDir := t.TempDir()
	configDir := t.TempDir()
	setupFlickrConfig(t, configDir)
	// Flickr does not know when the video was taken.
	photos := []map[string]string{{"id": "1", "secret": "a", "server": "1", "datetaken": "1970-01-01 00:00:00", "dateupload": "1592234567"}}
	var mock *mockserver.FlickrMock
	mock = mockserver.NewFlickr(t).
		OnGetPhotos(mockserver.RespondJSON(200, flickrPhotosResponse(photos, 1, 1, 1))).
		OnGetSizes(func(w http.ResponseWriter, r *http.Request) {
			mockserver.RespondJSON(200, flickrMultiSizesResponse([]map[string]string{
				{"label": "Video Original", "source": mock.Server.URL + "/download/video.mp4"},
			}))(w, r)
		}).
		OnDownload(mockserver.RespondBytes(200, video)).
		Start()
	setTestEnv(t, configDir)
	t.Setenv("PHOTO_COPY_FLICKR_API_URL", mock.APIURL)
	if err := executeCmd(t, "flickr", "download", outputDir); err != nil {
		t.Fatal(err)
	}
	got, err := mp4meta.ReadCreationTime(filepath.Join(outputDir, "1_a.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(recorded) {
		t.Errorf("creation time = %v, want the recorded %v", got, recorded)
	}
}

func TestGoogleUpload_UploadsChangedFileAgain(t *testing.T) {
	inputDir := t.TempDir()
	configDir := t.TempDir()
	setupGoogleConfig(t, configDir)
	path := filepath.Join(inputDir, "IMG_0001.jpg")
	mock := mockserver.NewGoogle(t).
		OnUploadBytes(mockserver.RespondBytes(200, []byte("token"))).
		OnBatchCreate(mockserver.RespondMediaItemCreated()).
		Start()
	setTestEnv(t, configDir)
	t.Setenv("PHOTO_COPY_GOOGLE_API_URL", mock.BaseURL)
	t.Setenv("PHOTO_COPY_GOOGLE_TOKEN", "skip")

	// The second run has nothing to do, although the file was written again. For the
	// third, another photo of the same size and date took the name.
	date := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, content := range []string{"first photo", "first photo", "other photo"} {
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, date, date); err != nil {
			t.Fatal(err)
		}
		if err := executeCmd(t, "google", "upload", inputDir); err != nil {
			t.Fatal(err)
		}
	}
	var uploads []string
	for _, r := range mock.Requests() {
		if r.Path == "/v1/uploads" {
			uploads = append(uploads, string(r.Body))
			continue
		}
		// Google Photos shows the description as text that the user wrote.
		if strings.Contains(string(r.Body), "description") {
			t.Errorf("request sets a description: %s", r.Body)
		}
	}
	if want := []string{"first photo", "other photo"}; !slices.Equal(uploads, want) {
		t.Errorf("uploaded %q, want %q", uploads, want)
	}
}

func TestGoogleUpload_ReadsLogsOfEarlierVersions(t *testing.T) {
	inputDir := t.TempDir()
	configDir := t.TempDir()
	setupGoogleConfig(t, configDir)
	for name, content := range map[string]string{
		"path.jpg": "photo", "size.jpg": "photo", "changed.jpg": "longer photo", "was-empty.jpg": "new photo",
		"four.jpg": "photo", "four-changed.jpg": "other",
		// Earlier versions logged only a path, then a path and a size, then also a
		// modification time and a checksum.
		".photo-copy-upload.log": "path.jpg\nsize.jpg\t5\nchanged.jpg\t5\nwas-empty.jpg\t0\n" +
			fmt.Sprintf("four.jpg\t5\t1700000000000000000\t%[1]x\nfour-changed.jpg\t5\t1700000000000000000\t%[1]x\n", sha256.Sum256([]byte("photo"))),
	} {
		if err := os.WriteFile(filepath.Join(inputDir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	mock := mockserver.NewGoogle(t).
		OnUploadBytes(mockserver.RespondBytes(200, []byte("token"))).
		OnBatchCreate(mockserver.RespondMediaItemCreated()).
		Start()
	setTestEnv(t, configDir)
	t.Setenv("PHOTO_COPY_GOOGLE_API_URL", mock.BaseURL)
	t.Setenv("PHOTO_COPY_GOOGLE_TOKEN", "skip")

	if err := executeCmd(t, "google", "upload", inputDir); err != nil {
		t.Fatal(err)
	}
	var uploads []string
	for _, r := range mock.Requests() {
		if r.Path == "/v1/uploads" {
			uploads = append(uploads, string(r.Body))
		}
	}
	if want := []string{"longer photo", "other", "new photo"}; !slices.Equal(uploads, want) {
		t.Errorf("uploaded %q, want %q", uploads, want)
	}
}
