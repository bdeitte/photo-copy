package jpegmeta

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/briandeitte/photo-copy/internal/xmp"
)

const panoPacket = `<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">` +
	`<rdf:Description rdf:about="" xmlns:GPano="http://ns.google.com/photos/1.0/panorama/" GPano:ProjectionType="equirectangular"/>` +
	`</rdf:RDF></x:xmpmeta>`

var (
	soi       = []byte{0xFF, 0xD8}
	jfif      = append([]byte{0xFF, 0xE0, 0x00, 0x10}, "JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"...)
	mpf       = append([]byte{0xFF, 0xE2, 0x00, 0x0A}, "MPF\x00II*\x00"...)
	imageData = []byte{0xFF, 0xDA, 0x00, 0x08, 0x01, 0x01, 0x00, 0x00, 0x3F, 0x00, 1, 2, 3, 0xFF, 0xD9}
)

func writeJPEG(t *testing.T, parts ...[]byte) (path string, data []byte) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "photo.jpg")
	data = bytes.Join(parts, nil)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	return path, data
}

func TestSetMetadata_KeepsExistingXMP(t *testing.T) {
	existing := appendXMPSegment(nil, xmpNamespace+panoPacket)
	path, _ := writeJPEG(t, soi, jfif, existing, imageData)

	if err := SetMetadata(path, xmp.Metadata{Title: "Beach"}); err != nil {
		t.Fatal(err)
	}

	packet := readXMPFromJPEG(t, path)
	for _, want := range []string{`GPano:ProjectionType="equirectangular"`, "Beach"} {
		if !strings.Contains(packet, want) {
			t.Errorf("XMP is missing %q, got: %s", want, packet)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(data, []byte(xmpNamespace)); n != 1 {
		t.Errorf("found %d XMP segments, want 1", n)
	}
}

func TestSetMetadata_KeepsExifDateReadable(t *testing.T) {
	exif := buildJPEGWithExifDate(t, exifDateTimeOriginal, "2020:06:15 14:30:00")
	path, _ := writeJPEG(t, soi, jfif, exif[2:])

	if err := SetMetadata(path, xmp.Metadata{Title: "Beach"}); err != nil {
		t.Fatal(err)
	}

	got, err := ReadDate(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2020, 6, 15, 14, 30, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("EXIF date after adding XMP = %v, want %v", got, want)
	}
}

func TestSetMetadata_OnlyAddsBytes(t *testing.T) {
	// These are unusual but valid.
	tests := map[string][][]byte{
		"fill bytes":        {soi, {0xFF, 0xFF}, jfif, imageData},
		"marker, no length": {soi, jfif, {0xFF, 0x01}, imageData},
		"no segments":       {soi, imageData},
		"no image data":     {soi, jfif, {0xFF, 0xD9}},
	}
	for name, parts := range tests {
		t.Run(name, func(t *testing.T) {
			path, before := writeJPEG(t, parts...)
			if err := SetMetadata(path, xmp.Metadata{Title: "T"}); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			segment := appendXMPSegment(nil, xmpNamespace+xmp.BuildDublinCorePacket(xmp.Metadata{Title: "T"}))
			if got := bytes.Replace(after, segment, nil, 1); !bytes.Equal(got, before) {
				t.Errorf("without the XMP segment the file is % x, want % x", got, before)
			}
		})
	}
}

func TestSetMetadata_LeavesFilesItCannotFollowUnchanged(t *testing.T) {
	tests := map[string][][]byte{
		"segment length of 0":         {soi, {0xFF, 0xE0, 0x00, 0x00}, imageData},
		"segment cut off":             {soi, jfif, {0xFF, 0xE2, 0x40, 0x00, 1, 2}},
		"marker cut off":              {soi, jfif, {0xFF, 0xE2, 0x40}},
		"header cut off":              {soi, jfif},
		"XMP after a damaged segment": {soi, {0xFF, 0xE0, 0x00, 0x01}, appendXMPSegment(nil, xmpNamespace+panoPacket), imageData},
		"damaged segment after XMP":   {soi, appendXMPSegment(nil, xmpNamespace+panoPacket), {0xFF, 0xE2, 0x00, 0x01}, imageData},
		"scan header cut off":         {soi, jfif, {0xFF, 0xDA, 0x00, 0x08, 0x01}},
		"scan header without length":  {soi, jfif, {0xFF, 0xDA}},
		"scan header without fields":  {soi, jfif, {0xFF, 0xDA, 0x00, 0x02}, {1, 2, 3, 0xFF, 0xD9}},
		"scan header too short":       {soi, jfif, {0xFF, 0xDA, 0x00, 0x08, 0x03, 0x01, 0x00, 0x00, 0x3F, 0x00}, {1, 2, 3, 0xFF, 0xD9}},
		"scan without components":     {soi, jfif, {0xFF, 0xDA, 0x00, 0x06, 0x00, 0x00, 0x3F, 0x00}, {1, 2, 3, 0xFF, 0xD9}},
		"unreadable XMP":              {soi, appendXMPSegment(nil, xmpNamespace+"<x:xmpmeta"), imageData},
		"XMP after an embedded index": {soi, mpf, appendXMPSegment(nil, xmpNamespace+panoPacket), imageData},
	}
	for name, parts := range tests {
		t.Run(name, func(t *testing.T) {
			path, before := writeJPEG(t, parts...)
			if err := SetMetadata(path, xmp.Metadata{Title: "T"}); err == nil {
				t.Error("expected an error")
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, before) {
				t.Error("the file was changed")
			}
		})
	}
}
