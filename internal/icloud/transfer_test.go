package icloud

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/briandeitte/photo-copy/internal/config"
	"github.com/briandeitte/photo-copy/internal/daterange"
	"github.com/briandeitte/photo-copy/internal/logging"
)

// installFakeTool points envVar at a script that records its arguments and then
// runs body. The returned function reads the recorded arguments.
func installFakeTool(t *testing.T, envVar, body string) func() []string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake tools are shell scripts")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > '%s'\n%s\n", argsFile, body)
	tool := filepath.Join(dir, "tool")
	if err := os.WriteFile(tool, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envVar, tool)
	return func() []string {
		t.Helper()
		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

// heredoc returns shell code that prints text to stdout unchanged.
func heredoc(text string) string {
	return "cat <<'TRANSCRIPT'\n" + strings.TrimSpace(text) + "\nTRANSCRIPT"
}

func newTestClient() *Client {
	cfg := &config.ICloudConfig{AppleID: "user@example.com", CookieDir: "/cookies"}
	return NewClient(cfg, logging.New(false, nil))
}

func argValue(args []string, flag string) string {
	i := slices.Index(args, flag)
	if i < 0 || i+1 >= len(args) {
		return ""
	}
	return args[i+1]
}

func TestDownload_DateRangeArgs(t *testing.T) {
	tests := []struct {
		dateRange     string
		createdBefore string
		createdAfter  string
	}{
		// The end date is inclusive, so the upper bound is its last microsecond.
		{"2020-01-01:2023-12-31", "2020-01-01", "2023-12-31T23:59:59.999999"},
		{"2020-01-01:", "2020-01-01", ""},
		{":2023-12-31", "", "2023-12-31T23:59:59.999999"},
	}
	for _, tt := range tests {
		t.Run(tt.dateRange, func(t *testing.T) {
			readArgs := installFakeTool(t, "PHOTO_COPY_ICLOUDPD_PATH", "")
			dr, err := daterange.Parse(tt.dateRange)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := newTestClient().Download(context.Background(), t.TempDir(), 0, dr); err != nil {
				t.Fatal(err)
			}
			args := readArgs()
			if got := argValue(args, "--skip-created-before"); got != tt.createdBefore {
				t.Errorf("--skip-created-before = %q, want %q", got, tt.createdBefore)
			}
			if got := argValue(args, "--skip-created-after"); got != tt.createdAfter {
				t.Errorf("--skip-created-after = %q, want %q", got, tt.createdAfter)
			}
		})
	}
}

func TestDownload_CountsFilesFromLog(t *testing.T) {
	installFakeTool(t, "PHOTO_COPY_ICLOUDPD_PATH", heredoc(`
2026-12-23 10:00:00 DEBUG    Authenticating...
2026-12-23 10:00:01 INFO     Downloading 8 original photos and videos to /out ...
2026-12-23 10:00:02 DEBUG    /out/2024/01/02/IMG_0001.JPG already exists
2026-12-23 10:00:03 DEBUG    Downloading /out/2024/01/02/IMG 0002.JPG...
2026-12-23 10:00:04 INFO     Downloaded /out/2024/01/02/IMG 0002.JPG
2026-12-23 10:00:05 DEBUG    Skipping IMG_0003.JPG, as it was created 2019-01-01 00:00:00+00:00, before 2020-01-01 00:00:00-06:00.
2026-12-23 10:00:06 DEBUG    Downloading /out/2024/01/02/IMG_0004.JPG...
2026-12-23 10:00:07 ERROR    Connection lost while downloading /out/2024/01/02/IMG_0004.JPG: reset
2026-12-23 10:00:08 DEBUG    Downloading /out/2024/01/02/IMG_0005.JPG...
2026-12-23 10:00:09 ERROR    Error downloading IMG_0005.JPG, retrying after 5 seconds...
2026-12-23 10:00:14 INFO     Downloaded /out/2024/01/02/IMG_0005.JPG
2026-12-23 10:00:15 ERROR    original size does not exist for IMG_0006.JPG. Skipping...
2026-12-23 10:00:16 DEBUG    Downloading /out/2024/01/02/IMG_0007.JPG...
2026-12-23 10:00:17 ERROR    Could not connect to iCloud to download /out/2024/01/02/IMG_0007.JPG: timed out
2026-12-23 10:00:18 INFO     All photos and videos have been downloaded
`))

	result, err := newTestClient().Download(context.Background(), t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}

	if result.Succeeded != 2 || result.Skipped != 1 || result.Failed != 3 {
		t.Errorf("succeeded=%d skipped=%d failed=%d, want 2, 1, 3", result.Succeeded, result.Skipped, result.Failed)
	}
	var failed []string
	for _, e := range result.Errors {
		failed = append(failed, e.File+": "+e.Reason)
	}
	want := []string{
		"IMG_0004.JPG: Connection lost while downloading /out/2024/01/02/IMG_0004.JPG: reset",
		"IMG_0006.JPG: original size does not exist for IMG_0006.JPG. Skipping...",
		"IMG_0007.JPG: Could not connect to iCloud to download /out/2024/01/02/IMG_0007.JPG: timed out",
	}
	if !slices.Equal(failed, want) {
		t.Errorf("errors = %q, want %q", failed, want)
	}
}

func TestDownload_FailureIncludesToolMessage(t *testing.T) {
	for name, redirect := range map[string]string{"stdout": "", "stderr": " >&2"} {
		t.Run(name, func(t *testing.T) {
			installFakeTool(t, "PHOTO_COPY_ICLOUDPD_PATH", "echo 'something specific broke'"+redirect+"\nexit 1")
			_, err := newTestClient().Download(context.Background(), t.TempDir(), 0, nil)
			if err == nil || !strings.Contains(err.Error(), "something specific broke") {
				t.Errorf("error = %v, want it to include the tool's message", err)
			}
		})
	}
}

func TestDownload_SuggestsSigningInOnlyBeforeListing(t *testing.T) {
	tests := []struct {
		name       string
		transcript string
		wantHint   bool
	}{
		{"sign-in failed", `
2026-12-23 10:00:00 DEBUG    Authenticating...
2026-12-23 10:00:01 INFO     Failed to verify two-factor authentication code
`, true},
		{"listing ended early", `
2026-12-23 10:00:00 DEBUG    Authenticating...
2026-12-23 10:00:01 DEBUG    Looking up all photos and videos...
2026-12-23 10:00:02 ERROR    iCloud listed only 1 of 2 items in the library; the listing ended early, so not everything was downloaded. Run icloudpd again to download the rest
`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installFakeTool(t, "PHOTO_COPY_ICLOUDPD_PATH", heredoc(tt.transcript)+"\nexit 1")
			_, err := newTestClient().Download(context.Background(), t.TempDir(), 0, nil)
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := strings.Contains(err.Error(), "photo-copy config icloud"); got != tt.wantHint {
				t.Errorf("sign-in hint shown = %v, want %v: %v", got, tt.wantHint, err)
			}
		})
	}
}

// uploadDir creates a directory holding the named files.
func uploadDir(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("test"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func requireDarwin(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("iCloud upload is macOS only")
	}
}

func TestUpload_Args(t *testing.T) {
	requireDarwin(t)
	readArgs := installFakeTool(t, "PHOTO_COPY_OSXPHOTOS_PATH", "")
	dir := uploadDir(t, "a.jpg")

	if _, err := newTestClient().Upload(context.Background(), dir, 0, nil); err != nil {
		t.Fatal(err)
	}

	want := []string{"import", "--verbose", "--no-progress", "--skip-dups", "--", filepath.Join(dir, "a.jpg")}
	if got := readArgs(); !slices.Equal(got, want) {
		t.Errorf("args = %q, want %q", got, want)
	}
}

func TestUpload_CountsFilesFromOutput(t *testing.T) {
	requireDarwin(t)
	dir := uploadDir(t, "IMG 1.heic", "IMG 1.mov", "dup.jpg", "bad, really.jpg", "terror.jpg")
	// osxphotos imports a live photo pair as one group, writes errors to stderr
	// and prefixes any line that contains "error" with an emoji.
	transcript := strings.ReplaceAll(`
Processing live photo pair: IMG 1.heic, IMG 1.mov
Importing DIR/IMG 1.heic, DIR/IMG 1.mov (1/4)
Imported IMG 1.heic with UUID 11111111-1111-1111-1111-111111111111
Importing DIR/dup.jpg (2/4)
File dup.jpg appears to be a duplicate of photos in the library: old.jpg (22222222) added 2024-01-01
Skipping duplicate dup.jpg
Importing DIR/bad, really.jpg (3/4)
`, "DIR", dir)
	rest := strings.ReplaceAll(`
❌  Importing DIR/terror.jpg (4/4)
❌  Imported terror.jpg with UUID 33333333-3333-3333-3333-333333333333
Done: imported 2 file groups, 1 error, 1 skipped
`, "DIR", dir)
	installFakeTool(t, "PHOTO_COPY_OSXPHOTOS_PATH", heredoc(transcript)+
		"\necho '❌  Error importing file bad, really.jpg' >&2\n"+heredoc(rest))

	result, err := newTestClient().Upload(context.Background(), dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}

	if result.Succeeded != 3 || result.Skipped != 1 || result.Failed != 1 {
		t.Errorf("succeeded=%d skipped=%d failed=%d, want 3, 1, 1", result.Succeeded, result.Skipped, result.Failed)
	}
	if len(result.Errors) != 1 || result.Errors[0].File != "bad, really.jpg" {
		t.Errorf("errors = %v, want one for %q", result.Errors, "bad, really.jpg")
	}
	result.Validate()
	if len(result.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", result.Warnings)
	}
}

func TestUpload_CombinesResultsAcrossBatches(t *testing.T) {
	requireDarwin(t)
	// Reports an outcome for each file it is given, chosen by the file's name,
	// and records the number of files in each run.
	runs := filepath.Join(t.TempDir(), "runs")
	installFakeTool(t, "PHOTO_COPY_OSXPHOTOS_PATH", fmt.Sprintf(`
while [ "$1" != "--" ]; do shift; done
shift
echo $# >> '%s'
i=0
for f in "$@"; do
  i=$((i+1))
  name=${f##*/}
  echo "Importing $f ($i/$#)"
  case "$name" in
    bad*) echo "Error importing file $name" >&2 ;;
    dup*) echo "Skipping duplicate $name" ;;
    *) echo "Imported $name with UUID 1111" ;;
  esac
done`, runs))
	dir := uploadDir(t, "bad1.jpg", "dup1.jpg", "dup2.jpg", "new1.jpg", "new2.jpg")
	client := newTestClient()
	client.batchSize = 2

	result, err := client.Upload(context.Background(), dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(data)); !slices.Equal(got, []string{"2", "2", "1"}) {
		t.Errorf("files per run = %v, want [2 2 1]", got)
	}
	if result.Expected != 5 || result.Succeeded != 2 || result.Skipped != 2 || result.Failed != 1 {
		t.Errorf("expected=%d succeeded=%d skipped=%d failed=%d, want 5, 2, 2, 1",
			result.Expected, result.Succeeded, result.Skipped, result.Failed)
	}
	result.Validate()
	if len(result.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", result.Warnings)
	}
}

func TestUpload_KeepsLivePhotosInOneBatch(t *testing.T) {
	requireDarwin(t)
	// osxphotos gets both files of a live photo in one run, or imports two items.
	// Another name can sort between the two.
	runs := filepath.Join(t.TempDir(), "runs")
	installFakeTool(t, "PHOTO_COPY_OSXPHOTOS_PATH", fmt.Sprintf(`
while [ "$1" != "--" ]; do shift; done
shift
line=""
for f in "$@"; do line="$line ${f##*/}"; done
echo $line >> '%s'`, runs))
	dir := uploadDir(t, "a.HEIC", "a.HEIC-edited.jpg", "a.MOV", "b.jpg", "c.HEIC", "c.MOV", "d.jpg")
	client := newTestClient()
	client.batchSize = 2

	if _, err := client.Upload(context.Background(), dir, 0, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	if want := "a.HEIC a.MOV\na.HEIC-edited.jpg b.jpg\nc.HEIC c.MOV\nd.jpg\n"; string(data) != want {
		t.Errorf("batches:\n%swant:\n%s", data, want)
	}

	// A limit must not cut a live photo in two either.
	if err := os.Remove(runs); err != nil {
		t.Fatal(err)
	}
	result, err := client.Upload(context.Background(), dir, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if data, err = os.ReadFile(runs); err != nil {
		t.Fatal(err)
	}
	if string(data) != "a.HEIC a.MOV\n" || !result.Limited {
		t.Errorf("with a limit of 1: uploaded %q, limited = %v", data, result.Limited)
	}
}

func TestUpload_WarnsWhenFilesAreUnaccountedFor(t *testing.T) {
	requireDarwin(t)
	installFakeTool(t, "PHOTO_COPY_OSXPHOTOS_PATH", "echo 'Done: imported 0 file groups, 0 errors'")

	result, err := newTestClient().Upload(context.Background(), uploadDir(t, "a.jpg", "b.jpg"), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	result.Validate()
	if len(result.Warnings) != 1 {
		t.Errorf("warnings = %v, want one about the 2 missing files", result.Warnings)
	}
}

func TestUpload_FailureIncludesToolMessage(t *testing.T) {
	requireDarwin(t)
	installFakeTool(t, "PHOTO_COPY_OSXPHOTOS_PATH", "echo 'no Photos library' >&2\nexit 1")

	_, err := newTestClient().Upload(context.Background(), uploadDir(t, "a.jpg"), 0, nil)
	if err == nil || !strings.Contains(err.Error(), "no Photos library") {
		t.Errorf("error = %v, want it to include the tool's message", err)
	}
}
