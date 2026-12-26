//go:build integration

package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/briandeitte/photo-copy/internal/config"
)

// installFakeICloudTool points envVar at a shell script with the given body.
func installFakeICloudTool(t *testing.T, envVar, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake tools are shell scripts")
	}
	tool := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"+body), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envVar, tool)
}

func setupICloudConfig(t *testing.T, configDir string) {
	t.Helper()
	cfg := &config.ICloudConfig{AppleID: "user@example.com", CookieDir: configDir}
	if err := config.SaveICloudConfig(configDir, cfg); err != nil {
		t.Fatal(err)
	}
}

func requireICloudUpload(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("iCloud upload is macOS only")
	}
}

func assertContainsAll(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("should contain %q, got:\n%s", want, got)
		}
	}
}

// icloudpd exits with status 1 when iCloud's listing ends early, even though it
// downloaded everything that was listed.
func TestICloudDownload_FailureReportsPartialResult(t *testing.T) {
	outputDir := t.TempDir()
	configDir := t.TempDir()
	setTestEnv(t, configDir)
	setupICloudConfig(t, configDir)
	installFakeICloudTool(t, "PHOTO_COPY_ICLOUDPD_PATH", `cat <<'EOF'
2026-12-23 10:00:00 DEBUG    Looking up all photos and videos...
2026-12-23 10:00:01 DEBUG    Downloading /out/IMG_0001.JPG...
2026-12-23 10:00:02 INFO     Downloaded /out/IMG_0001.JPG
2026-12-23 10:00:03 ERROR    original size does not exist for IMG_0002.JPG. Skipping...
2026-12-23 10:00:04 ERROR    iCloud listed only 2 of 3 items in the library; the listing ended early
EOF
exit 1
`)

	err, stderr := executeCmdCapture(t, "icloud", "download", outputDir)
	if err == nil {
		t.Fatal("expected an error")
	}
	assertContainsAll(t, stderr, "files: 1 succeeded, 1 failed")
	assertContainsAll(t, readReport(t, outputDir),
		"succeeded: 1\n",
		"IMG_0002.JPG: original size does not exist",
		"transfer stopped early: icloudpd failed",
		"the listing ended early")
}

func TestICloudDownload_FailureBeforeAnyFileWritesNoReport(t *testing.T) {
	outputDir := t.TempDir()
	configDir := t.TempDir()
	setTestEnv(t, configDir)
	setupICloudConfig(t, configDir)
	installFakeICloudTool(t, "PHOTO_COPY_ICLOUDPD_PATH", "echo 'cannot sign in'\nexit 1\n")

	err, stderr := executeCmdCapture(t, "icloud", "download", outputDir)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(stderr, "summary") {
		t.Errorf("nothing was processed, so there should be no summary, got:\n%s", stderr)
	}
	entries, readErr := os.ReadDir(outputDir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Errorf("output directory should be empty, got %v", entries)
	}
}

func TestICloudUpload_FailureReportsPartialResult(t *testing.T) {
	requireICloudUpload(t)
	inputDir := t.TempDir()
	setTestEnv(t, t.TempDir())
	for _, name := range []string{"a.jpg", "b.jpg"} {
		if err := os.WriteFile(filepath.Join(inputDir, name), testImageData, 0644); err != nil {
			t.Fatal(err)
		}
	}
	installFakeICloudTool(t, "PHOTO_COPY_OSXPHOTOS_PATH", `
echo 'Imported a.jpg with UUID 1111'
echo 'Photos stopped responding'
exit 1
`)

	err, _ := executeCmdCapture(t, "icloud", "upload", inputDir)
	if err == nil {
		t.Fatal("expected an error")
	}
	assertContainsAll(t, readReport(t, inputDir),
		"succeeded: 1\n",
		"expected 2 files but processed 1",
		"transfer stopped early: osxphotos failed")
}

// osxphotos treats a file with the same name and size as a duplicate even if its
// contents differ, so the report has to show what each skipped file matched.
func TestICloudUpload_ReportNamesMatchOfSkippedFile(t *testing.T) {
	requireICloudUpload(t)
	inputDir := t.TempDir()
	setTestEnv(t, t.TempDir())
	if err := os.WriteFile(filepath.Join(inputDir, "IMG_1.TIF"), testImageData, 0644); err != nil {
		t.Fatal(err)
	}
	installFakeICloudTool(t, "PHOTO_COPY_OSXPHOTOS_PATH", `
echo "Importing $6 (1/1)"
echo 'File IMG_1.TIF appears to be a duplicate of photos in the library: IMG_1.TIF (2222) added 2024-01-01 '
echo 'Skipping duplicate IMG_1.TIF'
`)

	err, stderr := executeCmdCapture(t, "icloud", "upload", inputDir)
	if err != nil {
		t.Fatal(err)
	}
	const match = "matches IMG_1.TIF (2222) added 2024-01-01"
	assertContainsAll(t, stderr, "files: 0 succeeded, 1 skipped", match, "status: OK")
	assertContainsAll(t, readReport(t, inputDir), "--- skipped files ---\nIMG_1.TIF: "+match+"\n")
}

// osxphotos checks only the first file of a group and then skips all of it, so a
// live photo's video can be missing from the library.
func TestICloudUpload_WarnsAboutUncheckedFilesInSkippedGroup(t *testing.T) {
	requireICloudUpload(t)
	inputDir := t.TempDir()
	setTestEnv(t, t.TempDir())
	for _, name := range []string{"IMG_1.heic", "IMG_1.mov"} {
		if err := os.WriteFile(filepath.Join(inputDir, name), testImageData, 0644); err != nil {
			t.Fatal(err)
		}
	}
	installFakeICloudTool(t, "PHOTO_COPY_OSXPHOTOS_PATH", `
echo "Importing $6, $7 (1/1)"
echo 'File IMG_1.heic appears to be a duplicate of photos in the library: IMG_1.heic (2222) added 2024-01-01 '
echo 'Skipping duplicate IMG_1.heic'
`)

	err, stderr := executeCmdCapture(t, "icloud", "upload", inputDir)
	if err != nil {
		t.Fatal(err)
	}
	const warning = "files skipped without being checked: 1"
	assertContainsAll(t, stderr, "files: 0 succeeded, 2 skipped", warning)
	if strings.Contains(stderr, "status: OK") {
		t.Errorf("status should not be OK when files were left unchecked, got:\n%s", stderr)
	}
	assertContainsAll(t, readReport(t, inputDir),
		"IMG_1.heic: matches IMG_1.heic (2222) added 2024-01-01\n",
		"IMG_1.mov: not checked, skipped along with IMG_1.heic\n",
		warning)
}

// Cameras reuse filenames, so the report has to tell apart files with the same
// name in different subdirectories.
func TestICloudUpload_ReportUsesRelativePaths(t *testing.T) {
	requireICloudUpload(t)
	inputDir := t.TempDir()
	setTestEnv(t, t.TempDir())
	for _, name := range []string{"2023/IMG_1.heic", "2023/IMG_1.mov", "2024/IMG_1.heic"} {
		path := filepath.Join(inputDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, testImageData, 0644); err != nil {
			t.Fatal(err)
		}
	}
	installFakeICloudTool(t, "PHOTO_COPY_OSXPHOTOS_PATH", `
echo "Importing $6, $7 (1/2)"
echo 'File IMG_1.heic appears to be a duplicate of photos in the library: IMG_1.heic (2222) added 2024-01-01 '
echo 'Skipping duplicate IMG_1.heic'
echo "Importing $8 (2/2)"
echo 'Error importing file IMG_1.heic'
`)

	err, stderr := executeCmdCapture(t, "icloud", "upload", inputDir)
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, stderr, "not checked, skipped 2023/IMG_1.mov (along with 2023/IMG_1.heic)",
		"ERROR: osxphotos could not import 2024/IMG_1.heic\n")
	assertContainsAll(t, readReport(t, inputDir),
		"\n2023/IMG_1.heic: matches IMG_1.heic (2222) added 2024-01-01\n",
		"\n2023/IMG_1.mov: not checked, skipped along with 2023/IMG_1.heic\n",
		"\n2024/IMG_1.heic: osxphotos could not import this file\n")
}
