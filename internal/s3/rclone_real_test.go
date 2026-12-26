package s3

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/briandeitte/photo-copy/internal/config"
	"github.com/briandeitte/photo-copy/internal/logging"
	"github.com/briandeitte/photo-copy/internal/transfer"
)

// startLocalS3 serves a directory over the S3 API with the bundled rclone and
// points the client's rclone remote at it. It returns the directory of the bucket
// named "bucket". Behavior such as overwriting depends on rclone itself, so a fake
// binary cannot test it.
func startLocalS3(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	rclone, err := findRcloneBinary(filepath.Join(root, "tools-bin", "rclone"))
	if err != nil {
		t.Skip(err)
	}
	// Without Git LFS the binary is only a short text file.
	if err := exec.Command(rclone, "version").Run(); err != nil {
		t.Skipf("bundled rclone cannot run here: %v", err)
	}
	t.Chdir(root) // the client finds tools-bin through the working directory

	store := t.TempDir()
	bucket := filepath.Join(store, "bucket")
	if err := os.Mkdir(bucket, 0755); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	server := exec.Command(rclone, "serve", "s3", store, "--addr", addr)
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("local S3 server did not start: %v", err)
		}
	}

	t.Setenv("RCLONE_CONFIG_S3_ENDPOINT", "http://"+addr)
	t.Setenv("RCLONE_CONFIG_S3_PROVIDER", "Rclone")
	return bucket
}

func newLocalClient() *Client {
	return NewClient(&config.S3Config{AccessKeyID: "test", SecretAccessKey: "test", Region: "us-east-1"}, logging.New(false, nil))
}

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Error(err)
	} else if string(got) != want {
		t.Errorf("%s contains %q, want %q", filepath.Base(path), got, want)
	}
}

func assertConflict(t *testing.T, result *transfer.Result, err error, file string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), file) {
		t.Errorf("error = %v, want one that names %s", err, file)
	}
	if len(result.Errors) != 1 || result.Errors[0].File != file || !strings.Contains(result.Errors[0].Reason, "--overwrite") {
		t.Errorf("errors = %v, want one for %s that mentions --overwrite", result.Errors, file)
	}
}

func TestUpload_DoesNotReplaceDifferentFile(t *testing.T) {
	bucket := startLocalS3(t)
	ctx := context.Background()
	client := newLocalClient()

	first := writeFiles(t, map[string]string{"IMG_0001.jpg": "camera A", "same.jpg": "same"})
	if _, err := client.Upload(ctx, first, "bucket", "", true, 0, nil, ""); err != nil {
		t.Fatal(err)
	}

	second := writeFiles(t, map[string]string{"IMG_0001.jpg": "camera B, another photo", "same.jpg": "same", "new.jpg": "new"})
	// The same contents with another modification time are not a conflict.
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(second, "same.jpg"), old, old); err != nil {
		t.Fatal(err)
	}
	result, err := client.Upload(ctx, second, "bucket", "", true, 0, nil, "")
	assertConflict(t, result, err, "IMG_0001.jpg")
	assertContent(t, filepath.Join(bucket, "IMG_0001.jpg"), "camera A")
	assertContent(t, filepath.Join(bucket, "new.jpg"), "new")

	client.Overwrite = true
	if _, err := client.Upload(ctx, second, "bucket", "", true, 0, nil, ""); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(bucket, "IMG_0001.jpg"), "camera B, another photo")
}

func TestDownload_DoesNotReplaceEditedFile(t *testing.T) {
	bucket := startLocalS3(t)
	for name, content := range map[string]string{"photo.jpg": "from S3", "new.jpg": "new"} {
		if err := os.WriteFile(filepath.Join(bucket, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	local := writeFiles(t, map[string]string{"photo.jpg": "my local edit"})
	client := newLocalClient()

	result, err := client.Download(context.Background(), "bucket", "", local, true, 0, nil)
	assertConflict(t, result, err, "photo.jpg")
	assertContent(t, filepath.Join(local, "photo.jpg"), "my local edit")
	assertContent(t, filepath.Join(local, "new.jpg"), "new")
}

func TestUpload_LimitKeepsUnusualNames(t *testing.T) {
	bucket := startLocalS3(t)
	names := map[string]string{"#1.jpg": "hash", ";2.jpg": "semicolon", "3 (a).jpg": "brackets"}
	dir := writeFiles(t, names)

	if _, err := newLocalClient().Upload(context.Background(), dir, "bucket", "", true, 3, nil, ""); err != nil {
		t.Fatal(err)
	}
	for name, content := range names {
		assertContent(t, filepath.Join(bucket, name), content)
	}
}

func TestUpload_WarnsAboutSymbolicLinks(t *testing.T) {
	startLocalS3(t)
	target := writeFiles(t, map[string]string{"a.jpg": "a"})
	dir := writeFiles(t, map[string]string{"b.jpg": "b"})
	if err := os.Symlink(filepath.Join(target, "a.jpg"), filepath.Join(dir, "link.jpg")); err != nil {
		t.Skip(err)
	}

	result, err := newLocalClient().Upload(context.Background(), dir, "bucket", "", true, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0].Message, "link.jpg") {
		t.Errorf("warnings = %v, want one that names link.jpg", result.Warnings)
	}
}

func TestUpload_FileTypes(t *testing.T) {
	bucket := startLocalS3(t)
	dir := writeFiles(t, map[string]string{"IMG_1.CR3": "raw", "IMG_1.xmp": "edits"})

	result, err := newLocalClient().Upload(context.Background(), dir, "bucket", "", true, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(bucket, "IMG_1.CR3"), "raw")
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0].Message, ".xmp: 1") {
		t.Errorf("warnings = %v, want one about the .xmp file", result.Warnings)
	}
}

func TestUpload_LimitCountsUppercaseNamesAndSaysSo(t *testing.T) {
	bucket := startLocalS3(t)
	dir := writeFiles(t, map[string]string{"A.JPG": "a", "B.JPG": "b"})

	result, err := newLocalClient().Upload(context.Background(), dir, "bucket", "", true, 1, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(bucket, "A.JPG"), "a")
	if !result.Limited {
		t.Error("the limit left out a file, but Limited is not set")
	}

	result, err = newLocalClient().Download(context.Background(), "bucket", "", t.TempDir(), true, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Limited || result.Succeeded != 1 {
		t.Errorf("limited=%v succeeded=%d, want false and 1", result.Limited, result.Succeeded)
	}
}
