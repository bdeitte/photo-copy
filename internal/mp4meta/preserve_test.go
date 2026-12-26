package mp4meta

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/briandeitte/photo-copy/internal/xmp"
)

const adobePacket = `<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">` +
	`<rdf:Description rdf:about="" xmlns:xmp="http://ns.adobe.com/xap/1.0/" xmp:Rating="5"/></rdf:RDF></x:xmpmeta>`

// writeMP4WithEarlyXMP creates a video with its XMP box before the media data, as
// Adobe software does, and returns its contents.
func writeMP4WithEarlyXMP(t *testing.T, path, packet string) []byte {
	t.Helper()
	writeMP4WithStco(t, path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	xmpBox := buildUUIDBox([]byte(packet))
	ftypSize := binary.BigEndian.Uint32(data)
	data = bytes.Join([][]byte{data[:ftypSize], xmpBox, data[ftypSize:]}, nil)

	i := bytes.Index(data, []byte("stco"))
	offset := data[i+12 : i+16]
	binary.BigEndian.PutUint32(offset, binary.BigEndian.Uint32(offset)+uint32(len(xmpBox)))
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	return data
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSetXMPMetadata_ExistingBoxBeforeMediaData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adobe.mp4")
	writeMP4WithEarlyXMP(t, path, adobePacket)

	if err := SetXMPMetadata(path, xmp.Metadata{Title: "Beach"}); err != nil {
		t.Fatal(err)
	}

	data := readFile(t, path)
	if chunk := data[findStcoOffset(t, data):]; !bytes.HasPrefix(chunk, extractMdatPayload(t, data)) {
		t.Error("the sample table no longer points to the media data, so the video cannot be played")
	}
	packet := readXMPFromMP4(t, path)
	for _, want := range []string{`xmp:Rating="5"`, "Beach"} {
		if !strings.Contains(packet, want) {
			t.Errorf("XMP is missing %q, got: %s", want, packet)
		}
	}
}

func TestSetXMPMetadata_LeavesFilesItCannotFollowUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "video.mp4")
	writeMP4WithStco(t, path)
	video := readFile(t, path)
	toEOF := bytes.Clone(video)
	mdat := bytes.Index(toEOF, []byte("mdat")) - 4
	binary.BigEndian.PutUint32(toEOF[mdat:], 0)

	tests := map[string][]byte{
		"cut off":                video[:len(video)-5],
		"extra bytes at the end": append(bytes.Clone(video), "tail"...),
		"last box has no size":   toEOF,
		"unreadable XMP":         writeMP4WithEarlyXMP(t, path, "<x:xmpmeta"),
	}
	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, data, 0644); err != nil {
				t.Fatal(err)
			}
			if err := SetXMPMetadata(path, xmp.Metadata{Title: "T"}); err == nil {
				t.Error("expected an error")
			}
			if !bytes.Equal(readFile(t, path), data) {
				t.Error("the file was changed")
			}
			if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
				t.Errorf("temporary files were left behind: %v", entries)
			}
		})
	}
}

func TestSetCreationTime_ChangesOnlyTimestamps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "video.mov")
	before := writeMP4WithEarlyXMP(t, path, adobePacket)
	// QuickTime files can hold values that ISO MP4 reserves, and stray bytes at the
	// end of a container.
	copy(before[bytes.Index(before, []byte("mvhd"))+4+26:], "reserved")
	if err := os.WriteFile(path, before, 0644); err != nil {
		t.Fatal(err)
	}

	if err := SetCreationTime(path, time.Date(2020, 6, 15, 14, 30, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}

	after := readFile(t, path)
	if len(after) != len(before) {
		t.Fatalf("size changed from %d to %d", len(before), len(after))
	}
	for _, name := range []string{"mvhd", "tkhd", "mdhd"} {
		times := bytes.Index(before, []byte(name)) + 8
		if bytes.Equal(after[times:times+8], before[times:times+8]) {
			t.Errorf("%s times were not set", name)
		}
		copy(after[times:times+8], before[times:times+8])
	}
	if !bytes.Equal(after, before) {
		t.Error("bytes other than the timestamps changed")
	}
}

func TestSet_BytesAfterLastBoxInMoov(t *testing.T) {
	path := filepath.Join(t.TempDir(), "video.mov")
	writeMinimalMP4(t, path, 0)
	video := readFile(t, path)
	moov := bytes.Index(video, []byte("moov")) - 4
	moovEnd := moov + int(binary.BigEndian.Uint32(video[moov:]))

	tests := []struct {
		name  string
		extra []byte
		valid bool
	}{
		{"short terminator", make([]byte, 4), true},
		{"long padding", make([]byte, 12), true},
		{"cut-off header", []byte{0, 0, 0, 9, 't'}, false},
		{"box larger than its container", []byte("\x00\x00\x10\x00trak"), false},
		{"box without a size", []byte("\x00\x00\x00\x00trak"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := bytes.Join([][]byte{video[:moovEnd], tt.extra, video[moovEnd:]}, nil)
			binary.BigEndian.PutUint32(before[moov:], uint32(moovEnd-moov+len(tt.extra)))
			for name, set := range map[string]func() error{
				"SetCreationTime": func() error { return SetCreationTime(path, time.Date(2020, 6, 15, 14, 30, 0, 0, time.UTC)) },
				"SetXMPMetadata":  func() error { return SetXMPMetadata(path, xmp.Metadata{Title: "T"}) },
			} {
				if err := os.WriteFile(path, before, 0644); err != nil {
					t.Fatal(err)
				}
				err := set()
				if (err == nil) != tt.valid {
					t.Errorf("%s: error = %v, want success = %v", name, err, tt.valid)
				}
				if changed := !bytes.Equal(readFile(t, path), before); changed != tt.valid {
					t.Errorf("%s: file changed = %v, want %v", name, changed, tt.valid)
				}
			}
		})
	}
}

func TestSet_LeavesFilesWithoutMovieHeaderUnchanged(t *testing.T) {
	ftyp := "\x00\x00\x00\x10ftypisom\x00\x00\x02\x00"
	mdat := "\x00\x00\x00\x0cmdat1234"
	tkhd := "\x00\x00\x00\x20tkhd" + strings.Repeat("\x00", 24)
	path := filepath.Join(t.TempDir(), "video.mp4")
	for name, content := range map[string]string{
		"no movie":         ftyp + mdat,
		"empty movie":      ftyp + mdat + "\x00\x00\x00\x08moov",
		"only a track":     ftyp + mdat + "\x00\x00\x00\x30moov\x00\x00\x00\x28trak" + tkhd,
		"movie of padding": ftyp + mdat + "\x00\x00\x00\x10moov" + strings.Repeat("\x00", 8),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			if err := SetCreationTime(path, time.Date(2020, 6, 15, 14, 30, 0, 0, time.UTC)); err == nil {
				t.Error("SetCreationTime: expected an error")
			}
			if err := SetXMPMetadata(path, xmp.Metadata{Title: "T"}); err == nil {
				t.Error("SetXMPMetadata: expected an error")
			}
			if string(readFile(t, path)) != content {
				t.Error("the file was changed")
			}
		})
	}
}
