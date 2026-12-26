package xmp

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

const (
	rdfNamespace = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	dcNamespace  = "http://purl.org/dc/elements/1.1/"
	xmpNamespace = "http://ns.adobe.com/xap/1.0/"
)

// createDateAttrRe finds xmp:CreateDate written as an attribute.
var createDateAttrRe = regexp.MustCompile(`\sxmp:CreateDate\s*=`)

// byteRange is a range of offsets in a packet, with end exclusive.
type byteRange struct{ start, end int64 }

// packetInfo describes the parts of an XMP packet that MergePacket works with.
type packetInfo struct {
	insertAt      int64                    // start of the closing RDF tag
	about         string                   // rdf:about value shared by the descriptions
	properties    map[xml.Name][]byteRange // top-level property elements by name
	hasCreateDate bool
}

// MergePacket adds meta to an existing XMP packet and returns the new packet.
// Everything else in the packet is kept byte for byte, because it can hold data
// that exists nowhere else, such as ratings, face regions, edit settings, and what
// makes a file a panorama or a motion photo.
//
// The title, description and tags in meta replace those in the packet, except that
// a fallback title and the creation date are only added if there is none. An error
// means that the packet could not be understood and must be left alone.
func MergePacket(existing string, meta Metadata) (string, error) {
	existing = strings.TrimRight(existing, "\x00")
	info, err := parsePacket(existing)
	if err != nil {
		return "", fmt.Errorf("existing XMP metadata: %w", err)
	}

	title := xml.Name{Space: dcNamespace, Local: "title"}
	if meta.TitleIsFallback && len(info.properties[title]) > 0 {
		meta.Title = ""
	}
	if info.hasCreateDate || len(info.properties[xml.Name{Space: xmpNamespace, Local: "CreateDate"}]) > 0 {
		meta.CreateDate = time.Time{}
	}
	if meta.IsEmpty() {
		return existing, nil
	}

	replaced := make(map[int64]int64) // start -> end of the elements to leave out
	remove := func(name string) {
		for _, r := range info.properties[xml.Name{Space: dcNamespace, Local: name}] {
			replaced[r.start] = r.end
		}
	}
	if meta.Title != "" {
		remove("title")
	}
	if meta.Description != "" {
		remove("description")
	}
	if len(meta.Tags) > 0 {
		remove("subject")
	}

	var sb strings.Builder
	for pos := int64(0); pos < info.insertAt; {
		if end, ok := replaced[pos]; ok {
			pos = end
			continue
		}
		sb.WriteByte(existing[pos])
		pos++
	}
	writeDescription(&sb, info.about, meta)
	sb.WriteString(existing[info.insertAt:])
	return sb.String(), nil
}

// parsePacket finds the top-level properties of an XMP packet. Properties nested
// inside others are not reported, since they describe something else, such as the
// images that a composite was made from.
func parsePacket(packet string) (*packetInfo, error) {
	info := &packetInfo{insertAt: -1, properties: make(map[xml.Name][]byteRange)}
	dec := xml.NewDecoder(strings.NewReader(packet))

	var path []xml.Name
	var propertyStart int64
	foundAbout := false
	for {
		start := dec.InputOffset()
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		end := dec.InputOffset()

		switch t := tok.(type) {
		case xml.StartElement:
			if inDescription(path) {
				propertyStart = start
			}
			path = append(path, t.Name)
			if !inDescription(path) {
				continue
			}
			for _, attr := range t.Attr {
				if attr.Name.Local == "about" && !foundAbout {
					info.about = attr.Value
					foundAbout = true
				}
			}
			if createDateAttrRe.MatchString(packet[start:end]) {
				info.hasCreateDate = true
			}

		case xml.EndElement:
			path = path[:len(path)-1]
			if inDescription(path) {
				info.properties[t.Name] = append(info.properties[t.Name], byteRange{propertyStart, end})
			}
			if t.Name.Space == rdfNamespace && t.Name.Local == "RDF" && start < end {
				info.insertAt = start
			}
		}
	}
	if info.insertAt < 0 {
		return nil, errors.New("no RDF element found")
	}
	return info, nil
}

// inDescription reports whether path ends at a top-level rdf:Description.
func inDescription(path []xml.Name) bool {
	n := len(path)
	return n >= 2 && n <= 3 &&
		path[n-1] == xml.Name{Space: rdfNamespace, Local: "Description"} &&
		path[n-2] == xml.Name{Space: rdfNamespace, Local: "RDF"}
}
