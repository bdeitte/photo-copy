//go:build integration

package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/briandeitte/photo-copy/internal/config"
)

// installFakeRclone puts a shell script with the given body where the S3 commands
// look for rclone.
func installFakeRclone(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake rclone is a shell script")
	}
	configDir := t.TempDir()
	setTestEnv(t, configDir)
	if err := config.SaveS3Config(configDir, &config.S3Config{AccessKeyID: "test", SecretAccessKey: "test", Region: "us-east-1"}); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	dir := filepath.Join(work, "tools-bin", "rclone")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rclone-"+runtime.GOOS+"-"+runtime.GOARCH), []byte("#!/bin/sh\n"+body), 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
}

func TestS3_FailureBeforeAnyFileWritesReport(t *testing.T) {
	installFakeRclone(t, "echo 'bucket access denied' >&2\nexit 1\n")
	inputDir := t.TempDir()
	if err := executeCmd(t, "s3", "upload", inputDir, "bucket"); err == nil {
		t.Error("upload: expected an error")
	}
	assertContainsAll(t, readReport(t, inputDir), "transfer stopped early: ", "bucket access denied")

	outputDir := filepath.Join(t.TempDir(), "new")
	if err := executeCmd(t, "s3", "download", "bucket", outputDir); err == nil {
		t.Error("download: expected an error")
	}
	assertContainsAll(t, readReport(t, outputDir), "transfer stopped early: ", "bucket access denied")
}

func TestS3Download_RefusedRestoreIsFailure(t *testing.T) {
	installFakeRclone(t, `case "$*" in
*"--format pT"*) printf 'ok.jpg;GLACIER\nrefused.jpg;GLACIER\n' ;;
lsf*) printf 'ok.jpg\nrefused.jpg\n' ;;
backend*) echo '[{"Status":"OK","Remote":"ok.jpg"},{"Status":"AccessDenied","Remote":"refused.jpg"}]' ;;
copy*)
  for f in ok.jpg refused.jpg; do
    echo '{"level":"error","msg":"Failed to copy: failed to open source object: Object in GLACIER, restore first","object":"'$f'"}' >&2
  done
  exit 1 ;;
esac
`)
	outputDir := t.TempDir()
	if err := executeCmd(t, "s3", "download", "bucket", outputDir); err == nil {
		t.Error("expected an error")
	}
	assertContainsAll(t, readReport(t, outputDir),
		"failed:    1\n", "restoring: 1\n", "refused.jpg: Glacier restore refused: AccessDenied")
}

func TestS3Download_StoppedCopyKeepsRestoringCount(t *testing.T) {
	// The copy fails after it reports the accepted file and before the refused one.
	installFakeRclone(t, `case "$*" in
*"--format pT"*) printf 'ok.jpg;GLACIER\nrefused.jpg;GLACIER\n' ;;
lsf*) printf 'ok.jpg\nrefused.jpg\n' ;;
backend*) echo '[{"Status":"OK","Remote":"ok.jpg"},{"Status":"AccessDenied","Remote":"refused.jpg"}]' ;;
copy*)
  echo '{"level":"error","msg":"Failed to copy: failed to open source object: Object in GLACIER, restore first","object":"ok.jpg"}' >&2
  echo 'connection lost' >&2
  exit 1 ;;
esac
`)
	outputDir := t.TempDir()
	if err := executeCmd(t, "s3", "download", "bucket", outputDir); err == nil {
		t.Error("expected an error")
	}
	assertContainsAll(t, readReport(t, outputDir),
		"failed:    1\n", "restoring: 1\n", "refused.jpg: Glacier restore refused: AccessDenied", "connection lost")
}
