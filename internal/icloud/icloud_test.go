package icloud

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/briandeitte/photo-copy/internal/config"
	"github.com/briandeitte/photo-copy/internal/logging"
)

func TestNewClient(t *testing.T) {
	cfg := &config.ICloudConfig{
		AppleID:   "user@example.com",
		CookieDir: "/tmp/cookies",
	}
	log := logging.New(false, nil)
	client := NewClient(cfg, log)

	if client == nil {
		t.Fatal("expected non-nil client")
	}
}

func TestFindTool_EnvOverride(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "fake-icloudpd")
	if err := os.WriteFile(tmpFile, []byte("#!/bin/sh"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PHOTO_COPY_ICLOUDPD_PATH", tmpFile)
	path, err := FindTool("icloudpd", "PHOTO_COPY_ICLOUDPD_PATH")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if path != tmpFile {
		t.Fatalf("expected env override path, got %s", path)
	}
}

func TestFindTool_EnvOverride_NotFound(t *testing.T) {
	t.Setenv("PHOTO_COPY_ICLOUDPD_PATH", "/nonexistent/path/icloudpd")
	_, err := FindTool("icloudpd", "PHOTO_COPY_ICLOUDPD_PATH")
	if err == nil {
		t.Fatal("expected error for nonexistent env override path")
	}
}

func TestFindTool_EnvOverride_NotExecutable(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "fake-icloudpd")
	if err := os.WriteFile(tmpFile, []byte("not executable"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PHOTO_COPY_ICLOUDPD_PATH", tmpFile)
	_, err := FindTool("icloudpd", "PHOTO_COPY_ICLOUDPD_PATH")
	if err == nil {
		t.Fatal("expected error for non-executable env override path")
	}
}

func TestFindTool_NotInstalled(t *testing.T) {
	t.Setenv("PHOTO_COPY_ICLOUDPD_PATH", "")
	_, err := FindTool("nonexistent-tool-xyz-12345", "PHOTO_COPY_NONEXISTENT_PATH")
	if err == nil {
		t.Fatal("expected error for missing tool")
	}
}

func TestBuildDownloadArgs(t *testing.T) {
	args := buildDownloadArgs("/output", "user@example.com", "/cookies", 0, nil)
	expected := []string{
		"--directory", "/output",
		"--username", "user@example.com",
		"--cookie-directory", "/cookies",
		"--no-progress-bar",
		"--log-level", "debug",
	}
	if len(args) != len(expected) {
		t.Fatalf("expected %d args, got %d: %v", len(expected), len(args), args)
	}
	for i, want := range expected {
		if args[i] != want {
			t.Errorf("arg[%d] = %q, want %q", i, args[i], want)
		}
	}
}

func TestBuildDownloadArgs_WithLimit(t *testing.T) {
	args := buildDownloadArgs("/output", "user@example.com", "/cookies", 50, nil)
	found := false
	for i, a := range args {
		if a == "--recent" && i+1 < len(args) && args[i+1] == "50" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected --recent 50 in args, got: %v", args)
	}
}

func TestCollectFiles_Basic(t *testing.T) {
	tmpDir := t.TempDir()
	for _, name := range []string{"a.jpg", "b.png", "c.txt", "d.mp4"} {
		if err := os.WriteFile(filepath.Join(tmpDir, name), []byte("test"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	files, _, _, err := collectFiles(context.Background(), tmpDir, 0, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(files) != 3 {
		t.Fatalf("expected 3 media files, got %d: %v", len(files), files)
	}
}

func TestCollectFiles_WithLimit(t *testing.T) {
	tmpDir := t.TempDir()
	for _, name := range []string{"a.jpg", "b.jpg", "c.jpg"} {
		if err := os.WriteFile(filepath.Join(tmpDir, name), []byte("test"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	files, _, _, err := collectFiles(context.Background(), tmpDir, 2, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 files with limit, got %d", len(files))
	}
}

func TestFindTool_BundledBinary(t *testing.T) {
	t.Setenv("PHOTO_COPY_ICLOUDPD_PATH", "")
	tmpDir := t.TempDir()
	toolDir := filepath.Join(tmpDir, "tools-bin", "icloudpd")
	_ = os.MkdirAll(toolDir, 0755)

	goos := runtime.GOOS
	goarch := runtime.GOARCH
	binName := fmt.Sprintf("icloudpd-%s-%s", goos, goarch)
	fakeBin := filepath.Join(toolDir, binName)
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh"), 0755)

	path, err := FindTool("icloudpd", "PHOTO_COPY_ICLOUDPD_PATH", tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if path != fakeBin {
		t.Errorf("got %q, want %q", path, fakeBin)
	}
}

func TestFindTool_RosettaFallback(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("Rosetta fallback only applies on darwin/arm64")
	}

	t.Setenv("PHOTO_COPY_ICLOUDPD_PATH", "")
	tmpDir := t.TempDir()
	toolDir := filepath.Join(tmpDir, "tools-bin", "icloudpd")
	_ = os.MkdirAll(toolDir, 0755)

	fakeBin := filepath.Join(toolDir, "icloudpd-darwin-amd64")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh"), 0755)

	path, err := FindTool("icloudpd", "PHOTO_COPY_ICLOUDPD_PATH", tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if path != fakeBin {
		t.Errorf("got %q, want %q", path, fakeBin)
	}
}
