// Package mp4meta provides utilities for editing MP4/MOV container metadata.
package mp4meta

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/briandeitte/photo-copy/internal/xmp"
)

// xmpUUID is the UUID identifying an XMP metadata box in an MP4/MOV container.
var xmpUUID = []byte{0xBE, 0x7A, 0xCF, 0xCB, 0x97, 0xA9, 0x42, 0xE8, 0x9C, 0x71, 0x99, 0x94, 0x91, 0xE3, 0xAF, 0xAC}

// buildUUIDBox builds a UUID box containing the given payload with the XMP UUID.
func buildUUIDBox(payload []byte) []byte {
	size := uint32(8 + 16 + len(payload)) // 4 size + 4 "uuid" + 16 UUID + payload
	box := make([]byte, 0, size)
	box = binary.BigEndian.AppendUint32(box, size)
	box = append(box, 'u', 'u', 'i', 'd')
	box = append(box, xmpUUID...)
	box = append(box, payload...)
	return box
}

// box is the position of one MP4 box in a file.
type box struct {
	boxType string
	start   int64 // offset of the header
	payload int64 // offset of the contents
	end     int64
	toEOF   bool // the header has no size because the box runs to the end of the file
}

// readBoxes lists the boxes between start and end. It returns the boxes found
// before any malformed one along with the error.
func readBoxes(r io.ReaderAt, start, end int64) ([]box, error) {
	var boxes []box
	for pos := start; pos < end; {
		var header [16]byte
		if end-pos < 8 {
			return boxes, fmt.Errorf("%d unexpected bytes at offset %d", end-pos, pos)
		}
		if _, err := r.ReadAt(header[:8], pos); err != nil {
			return boxes, fmt.Errorf("reading box header: %w", err)
		}
		b := box{boxType: string(header[4:8]), start: pos, payload: pos + 8}
		size := uint64(binary.BigEndian.Uint32(header[:4]))
		switch size {
		case 0:
			b.toEOF = true
			size = uint64(end - pos)
		case 1: // 64-bit size follows
			if end-pos < 16 {
				return boxes, fmt.Errorf("cut-off %q box at offset %d", b.boxType, pos)
			}
			if _, err := r.ReadAt(header[8:], pos+8); err != nil {
				return boxes, fmt.Errorf("reading box header: %w", err)
			}
			b.payload = pos + 16
			size = binary.BigEndian.Uint64(header[8:])
		}
		if size < uint64(b.payload-pos) || size > uint64(end-pos) {
			return boxes, fmt.Errorf("%q box at offset %d has invalid size %d", b.boxType, pos, size)
		}
		b.end = pos + int64(size)
		boxes = append(boxes, b)
		pos = b.end
	}
	return boxes, nil
}

// patch replaces bytes at an offset without moving anything after them.
type patch struct {
	offset int64
	data   []byte
}

// rewriteFile replaces filePath with a copy of its first size bytes, changed by
// patches and followed by tail. The original is only replaced on success, and its
// permissions are preserved. The video is streamed, since it can be many gigabytes.
// It closes in.
func rewriteFile(filePath string, in *os.File, size int64, patches []patch, tail []byte) (err error) {
	info, err := in.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", filePath, err)
	}

	out, err := os.CreateTemp(filepath.Dir(filePath), "*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	tmpPath := out.Name()
	defer func() {
		if err != nil {
			_ = out.Close() // may already be closed; the first error is the one to report
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.CopyN(out, io.NewSectionReader(in, 0, size), size); err != nil {
		return fmt.Errorf("copying to temp file: %w", err)
	}
	if _, err := out.Write(tail); err != nil {
		return fmt.Errorf("writing temp file: %w", err)
	}
	for _, p := range patches {
		if _, err := out.WriteAt(p.data, p.offset); err != nil {
			return fmt.Errorf("writing temp file: %w", err)
		}
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("closing temp file: %w", err)
	}
	if err := os.Chmod(tmpPath, info.Mode().Perm()); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	// Windows cannot replace a file that is open.
	if err := in.Close(); err != nil {
		return fmt.Errorf("closing %s: %w", filePath, err)
	}
	if err := os.Rename(tmpPath, filePath); err != nil {
		return fmt.Errorf("renaming temp file: %w", err)
	}
	return nil
}

// openMP4 opens a file and returns its size. The caller must close the file.
func openMP4(filePath string) (*os.File, int64, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, 0, fmt.Errorf("opening %s: %w", filePath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("stat %s: %w", filePath, err)
	}
	return f, info.Size(), nil
}

// SetXMPMetadata writes XMP metadata into an MP4/MOV file as a UUID box. Existing
// XMP metadata is kept and merged with meta; see xmp.MergePacket.
//
// The box goes at the end of the file, and an existing box elsewhere is blanked
// out rather than removed. The sample tables hold absolute file offsets, so moving
// the media data would make the video unplayable. A file whose structure is not
// understood is left unchanged and an error is returned.
func SetXMPMetadata(filePath string, meta xmp.Metadata) error {
	in, size, err := openMP4(filePath)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	boxes, err := readBoxes(in, 0, size)
	if err != nil {
		return fmt.Errorf("%s does not appear to be a valid MP4 file: %w", filePath, err)
	}
	if len(boxes) == 0 {
		return fmt.Errorf("%s does not appear to be a valid MP4 file: it is empty", filePath)
	}
	switch boxes[0].boxType {
	case "ftyp", "moov", "mdat", "free", "skip", "wide":
	default:
		return fmt.Errorf("%s does not appear to be a valid MP4 file (first box type: %q)", filePath, boxes[0].boxType)
	}
	last := boxes[len(boxes)-1]
	if last.toEOF {
		return fmt.Errorf("%s ends with a %q box of unknown size, so nothing can be added after it", filePath, last.boxType)
	}

	// Like SetCreationTime, do not change a file with a damaged or missing movie header.
	if _, err := timePatches(in, 0, size, "", 0); err != nil {
		return fmt.Errorf("%s was left unchanged: %w", filePath, err)
	}

	packet := xmp.BuildDublinCorePacket(meta)
	merged := false
	var patches []patch
	for _, b := range boxes {
		existing, err := readXMPBox(in, b)
		if err != nil {
			return fmt.Errorf("reading %s: %w", filePath, err)
		}
		if existing == nil {
			continue
		}
		if merged {
			return fmt.Errorf("%s was left unchanged: it has more than one XMP box", filePath)
		}
		merged = true
		packet, err = xmp.MergePacket(string(existing), meta)
		if err != nil {
			return fmt.Errorf("%s was left unchanged: %w", filePath, err)
		}
		if b == last {
			size = b.start
		} else {
			patches = append(patches, patch{offset: b.start + 4, data: []byte("free")})
		}
	}
	return rewriteFile(filePath, in, size, patches, buildUUIDBox([]byte(packet)))
}

// maxXMPSize is far above any real XMP packet. It keeps a corrupt box size from
// using up memory.
const maxXMPSize = 64 << 20

// readXMPBox returns the packet in b, or nil if b is not an XMP box.
func readXMPBox(r io.ReaderAt, b box) ([]byte, error) {
	if b.boxType != "uuid" || b.end-b.payload < int64(len(xmpUUID)) {
		return nil, nil
	}
	id := make([]byte, len(xmpUUID))
	if _, err := r.ReadAt(id, b.payload); err != nil {
		return nil, err
	}
	if !bytes.Equal(id, xmpUUID) {
		return nil, nil
	}
	start := b.payload + int64(len(xmpUUID))
	if b.end-start > maxXMPSize {
		return nil, fmt.Errorf("XMP box of %d bytes is too large", b.end-start)
	}
	packet := make([]byte, b.end-start)
	if _, err := r.ReadAt(packet, start); err != nil {
		return nil, err
	}
	return packet, nil
}

// mp4Epoch is the offset in seconds between Unix epoch (1970-01-01) and
// the MP4/QuickTime epoch (1904-01-01).
const mp4Epoch = 2082844800

// SetCreationTime sets the creation and modification timestamps in the
// mvhd, tkhd, and mdhd boxes of an MP4 or MOV file. No other byte of the file
// changes. The original is only replaced on success.
func SetCreationTime(filePath string, t time.Time) error {
	mp4Seconds := t.Unix() + mp4Epoch
	if mp4Seconds < 0 {
		return fmt.Errorf("date %v is before MP4 epoch (1904-01-01)", t)
	}

	in, size, err := openMP4(filePath)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	patches, err := timePatches(in, 0, size, "", uint64(mp4Seconds))
	if err != nil {
		return fmt.Errorf("processing MP4: %w", err)
	}
	return rewriteFile(filePath, in, size, patches, nil)
}

// timePatches returns the changes that set every timestamp between start and end,
// which is inside a box of type parent. It returns an error if the movie header is
// damaged or missing.
func timePatches(r io.ReaderAt, start, end int64, parent string, mp4Time uint64) ([]patch, error) {
	boxes, err := readBoxes(r, start, end)
	if parent != "" {
		// QuickTime can end a container with zero bytes, which are not a box.
		if n := len(boxes); n > 0 && boxes[n-1].toEOF {
			err = fmt.Errorf("%q box in %q has no size", boxes[n-1].boxType, parent)
			boxes = boxes[:n-1]
		}
		if n := len(boxes); n > 0 {
			start = boxes[n-1].end
		}
		if err != nil && isZero(r, start, end) {
			err = nil
		}
	}
	if err != nil {
		return nil, err
	}
	required := map[string]string{"": "moov", "moov": "mvhd"}[parent]
	if required != "" && !slices.ContainsFunc(boxes, func(b box) bool { return b.boxType == required }) {
		return nil, fmt.Errorf("no movie header found: %q box is missing", required)
	}

	var patches []patch
	for _, b := range boxes {
		switch parent + "/" + b.boxType {
		case "/moov", "moov/trak", "trak/mdia":
			children, err := timePatches(r, b.payload, b.end, b.boxType, mp4Time)
			if err != nil {
				return nil, err
			}
			patches = append(patches, children...)
		case "moov/mvhd", "trak/tkhd", "mdia/mdhd":
			p, err := headerTimePatch(r, b, mp4Time)
			if err != nil {
				return nil, err
			}
			patches = append(patches, p)
		}
	}
	return patches, nil
}

// isZero reports whether all bytes between start and end are zero.
func isZero(r io.ReaderAt, start, end int64) bool {
	br := bufio.NewReader(io.NewSectionReader(r, start, end-start))
	for range end - start {
		if b, err := br.ReadByte(); err != nil || b != 0 {
			return false
		}
	}
	return true
}

// headerTimePatch sets the creation and modification times of a header box. The
// mvhd, tkhd and mdhd boxes all start with the same fields: a version byte, three
// flag bytes and the two times.
func headerTimePatch(r io.ReaderAt, b box, mp4Time uint64) (patch, error) {
	var version [1]byte
	if _, err := r.ReadAt(version[:], b.payload); err != nil {
		return patch{}, fmt.Errorf("reading %s: %w", b.boxType, err)
	}
	var times []byte
	switch version[0] {
	case 0:
		if mp4Time > math.MaxUint32 {
			return patch{}, fmt.Errorf("timestamp overflows version 0 %s (32-bit)", b.boxType)
		}
		times = binary.BigEndian.AppendUint32(times, uint32(mp4Time))
		times = binary.BigEndian.AppendUint32(times, uint32(mp4Time))
	case 1:
		times = binary.BigEndian.AppendUint64(times, mp4Time)
		times = binary.BigEndian.AppendUint64(times, mp4Time)
	default:
		return patch{}, fmt.Errorf("unknown %s version %d", b.boxType, version[0])
	}
	offset := b.payload + 4
	if offset+int64(len(times)) > b.end {
		return patch{}, fmt.Errorf("%s box is too short", b.boxType)
	}
	return patch{offset: offset, data: times}, nil
}
