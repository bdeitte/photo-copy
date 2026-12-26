// Package jpegmeta provides utilities for writing XMP metadata into JPEG files.
package jpegmeta

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/briandeitte/photo-copy/internal/xmp"
)

// xmpNamespace is the Adobe XMP namespace identifier prepended to XMP APP1 payloads.
const xmpNamespace = "http://ns.adobe.com/xap/1.0/\x00"

// segmentLayout says where the XMP segment of a JPEG is or belongs. All offsets
// are at segment boundaries.
type segmentLayout struct {
	start, end int    // existing XMP segment, or the same offset twice if there is none
	packet     string // XMP packet in the existing segment
	afterMPF   bool   // whether the existing segment follows a multi-picture index
}

// findXMPSegment scans the JPEG header segments up to the image data. An error means
// that the header is damaged. There could then be XMP metadata that was not found.
func findXMPSegment(data []byte) (segmentLayout, error) {
	insertAt := 2 // after SOI
	var found *segmentLayout
	layout := func() segmentLayout {
		if found != nil {
			return *found
		}
		return segmentLayout{start: insertAt, end: insertAt}
	}
	leading := true
	seenMPF := false

	pos := 2
	for {
		if pos+2 > len(data) {
			return segmentLayout{}, errors.New("JPEG header is cut off")
		}
		if data[pos] != 0xFF {
			return segmentLayout{}, fmt.Errorf("JPEG header has no marker at offset %d", pos)
		}
		marker := data[pos+1]
		if marker == 0xFF { // fill byte
			pos++
			continue
		}
		if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) { // no length field
			pos += 2
			leading = false
			continue
		}
		if marker == 0xD9 { // end of image
			return layout(), nil
		}
		if marker == 0x00 || marker == 0xD8 {
			return segmentLayout{}, fmt.Errorf("JPEG header has invalid marker %02x at offset %d", marker, pos)
		}
		if pos+4 > len(data) {
			return segmentLayout{}, errors.New("JPEG header is cut off")
		}
		end := pos + 2 + int(binary.BigEndian.Uint16(data[pos+2:]))
		if end < pos+4 || end > len(data) {
			return segmentLayout{}, fmt.Errorf("JPEG segment at offset %d has an invalid length", pos)
		}
		payload := data[pos+4 : end]
		if marker == 0xDA { // image data follows this segment
			// It has a component count from 1 to 4, two bytes for each, and three more.
			if len(payload) < 6 || payload[0] > 4 || len(payload) != 4+2*int(payload[0]) {
				return segmentLayout{}, fmt.Errorf("JPEG scan header at offset %d is damaged", pos)
			}
			return layout(), nil
		}

		switch {
		case found == nil && marker == 0xE1 && bytes.HasPrefix(payload, []byte(xmpNamespace)):
			found = &segmentLayout{start: pos, end: end, packet: string(payload[len(xmpNamespace):]), afterMPF: seenMPF}
		case leading && (marker == 0xE0 || (marker == 0xE1 && bytes.HasPrefix(payload, []byte("Exif\x00")))):
			// Keep EXIF first, since some readers look only at the first APP1.
			insertAt = end
		default:
			leading = false
		}
		if marker == 0xE2 && bytes.HasPrefix(payload, []byte("MPF\x00")) {
			seenMPF = true
		}
		pos = end
	}
}

// SetMetadata writes XMP metadata into a JPEG file. Existing XMP metadata is kept
// and merged with meta; see xmp.MergePacket. Every other byte of the file is
// copied unchanged. The original file is only replaced on success; permissions are
// preserved.
func SetMetadata(filePath string, meta xmp.Metadata) error {
	// Preserve original file permissions.
	info, err := os.Stat(filePath)
	if err != nil {
		return fmt.Errorf("stat %s: %w", filePath, err)
	}
	perm := info.Mode().Perm()

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", filePath, err)
	}

	// Verify SOI marker.
	if len(data) < 2 || data[0] != 0xFF || data[1] != 0xD8 {
		return fmt.Errorf("%s is not a JPEG file (missing SOI marker)", filePath)
	}

	layout, err := findXMPSegment(data)
	if err != nil {
		return fmt.Errorf("%s was left unchanged: %w", filePath, err)
	}
	packet := xmp.BuildDublinCorePacket(meta)
	if layout.end > layout.start {
		// The index holds offsets to other images in the file, counted from itself.
		if layout.afterMPF {
			return fmt.Errorf("%s has XMP metadata that cannot be resized without breaking its embedded images", filePath)
		}
		packet, err = xmp.MergePacket(layout.packet, meta)
		if err != nil {
			return fmt.Errorf("%s was left unchanged: %w", filePath, err)
		}
	}

	// Build XMP payload = namespace header + XMP packet.
	xmpPayload := xmpNamespace + packet
	if len(xmpPayload)+2 > 65535 {
		return fmt.Errorf("XMP payload too large (%d bytes); max is 65533", len(xmpPayload))
	}

	out := make([]byte, 0, len(data)+4+len(xmpPayload))
	out = append(out, data[:layout.start]...)
	out = appendXMPSegment(out, xmpPayload)
	out = append(out, data[layout.end:]...)

	// Write to temp file then rename over original.
	tmp, err := os.CreateTemp(filepath.Dir(filePath), "*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	tmpPath := tmp.Name()

	_, writeErr := tmp.Write(out)
	closeErr := tmp.Close()

	if writeErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("writing temp file: %w", writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("closing temp file: %w", closeErr)
	}

	if err := os.Chmod(tmpPath, perm); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp file: %w", err)
	}

	if err := os.Rename(tmpPath, filePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("renaming temp file: %w", err)
	}

	return nil
}

// appendXMPSegment appends an APP1 segment containing the given XMP payload to buf.
func appendXMPSegment(buf []byte, payload string) []byte {
	segLen := uint16(len(payload) + 2)
	buf = append(buf, 0xFF, 0xE1)
	buf = binary.BigEndian.AppendUint16(buf, segLen)
	buf = append(buf, []byte(payload)...)
	return buf
}
