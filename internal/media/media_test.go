package media

import "testing"

func TestIsSupportedFile(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"photo.jpg", true},
		{"photo.JPEG", true},
		{"video.mp4", true},
		{"video.MOV", true},
		{"photo.heic", true},
		{"photo.webp", true},
		{"photo.png", true},
		{"photo.tiff", true},
		{"photo.gif", true},
		{"video.avi", true},
		{"video.mkv", true},
		{"readme.txt", false},
		{"metadata.json", false},
		{"photo.jpg.bak", false},
		{".DS_Store", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsSupportedFile(tt.name); got != tt.want {
				t.Errorf("IsSupportedFile(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestIsSupportedFile_CaseSensitivity(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"photo.JPG", true},
		{"video.Mp4", true},
		{"photo.HEIC", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsSupportedFile(tt.name); got != tt.want {
				t.Errorf("IsSupportedFile(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestSupportedExtensions_Complete(t *testing.T) {
	exts := SupportedExtensions()

	expected := []string{
		".jpg", ".jpeg", ".jpe", ".jfif", ".png", ".tiff", ".tif", ".gif", ".bmp", ".heic", ".heif", ".avif", ".webp", ".jxl",
		".mp4", ".mov", ".m4v", ".avi", ".mkv", ".webm", ".wmv", ".mpg", ".mpeg", ".mts", ".m2ts", ".3gp", ".3g2",
		".dng", ".cr2", ".cr3", ".crw", ".nef", ".nrw", ".arw", ".sr2", ".srf", ".raf", ".rw2", ".orf", ".pef", ".srw",
		".x3f", ".rwl", ".3fr", ".iiq", ".gpr", ".raw",
	}
	extSet := make(map[string]bool)
	for _, ext := range exts {
		extSet[ext] = true
	}
	for _, ext := range expected {
		if !extSet[ext] {
			t.Errorf("SupportedExtensions() missing %q", ext)
		}
	}
	if len(exts) != len(expected) {
		t.Errorf("SupportedExtensions() returned %d extensions, want %d; got %v", len(exts), len(expected), exts)
	}
}

func TestIsSupportedFile_NoExtension(t *testing.T) {
	if got := IsSupportedFile("README"); got {
		t.Errorf("IsSupportedFile(%q) = true, want false", "README")
	}
}

func TestIsSupportedFile_DotOnly(t *testing.T) {
	if got := IsSupportedFile("."); got {
		t.Errorf("IsSupportedFile(%q) = true, want false", ".")
	}
}
