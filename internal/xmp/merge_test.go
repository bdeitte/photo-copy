package xmp

import (
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// existingPacket is in the style that Adobe software writes.
const existingPacket = `<?xpacket begin="` + "\xef\xbb\xbf" + `" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/" x:xmptk="Adobe XMP Core">
 <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
  <rdf:Description rdf:about="uuid:1234"
    xmlns:xmp="http://ns.adobe.com/xap/1.0/"
    xmlns:dc="http://purl.org/dc/elements/1.1/"
    xmlns:GPano="http://ns.google.com/photos/1.0/panorama/"
    xmp:Rating="5"
    xmp:CreateDate="2019-01-02T03:04:05"
    GPano:ProjectionType="equirectangular">
   <dc:title><rdf:Alt><rdf:li xml:lang="x-default">Old title</rdf:li></rdf:Alt></dc:title>
   <dc:creator><rdf:Seq><rdf:li>Someone</rdf:li></rdf:Seq></dc:creator>
   <xmp:Ingredients><rdf:Description><dc:title>Nested title</dc:title></rdf:Description></xmp:Ingredients>
  </rdf:Description>
 </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>`

func checkWellFormed(t *testing.T, packet string) {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(packet))
	for {
		if _, err := dec.Token(); errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			t.Fatalf("merged packet is not well-formed: %v\n%s", err, packet)
		}
	}
}

func TestMergePacket_KeepsEverythingElse(t *testing.T) {
	merged, err := MergePacket(existingPacket, Metadata{
		Title:      "New & better",
		Tags:       []string{"beach"},
		CreateDate: time.Date(2024, 6, 15, 14, 30, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	checkWellFormed(t, merged)

	for _, want := range []string{
		`xmp:Rating="5"`, `GPano:ProjectionType="equirectangular"`, "Someone", "Nested title",
		`xmp:CreateDate="2019-01-02T03:04:05"`,
		"New &amp; better", "<rdf:li>beach</rdf:li>",
	} {
		if !strings.Contains(merged, want) {
			t.Errorf("merged packet is missing %q", want)
		}
	}
	for _, unwanted := range []string{"Old title", "2024-06-15"} {
		if strings.Contains(merged, unwanted) {
			t.Errorf("merged packet should not contain %q", unwanted)
		}
	}
	// All descriptions in a packet must be about the same resource.
	if got := strings.Count(merged, `rdf:about="uuid:1234"`); got != 2 {
		t.Errorf("found %d descriptions about uuid:1234, want 2", got)
	}
}

func TestMergePacket_FallbackTitle(t *testing.T) {
	meta := Metadata{Title: "IMG_0001.jpg", TitleIsFallback: true}

	merged, err := MergePacket(existingPacket, meta)
	if err != nil {
		t.Fatal(err)
	}
	if merged != existingPacket {
		t.Error("a fallback title should leave a packet that has a title unchanged")
	}

	merged, err = MergePacket(BuildDublinCorePacket(Metadata{Description: "d"}), meta)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(merged, "IMG_0001.jpg") {
		t.Error("a fallback title should be added to a packet with no title")
	}
}

func TestMergePacket_RejectsWhatItCannotParse(t *testing.T) {
	for name, packet := range map[string]string{
		"not XML":          "\x01\x02",
		"cut off":          existingPacket[:len(existingPacket)/2],
		"no RDF":           `<x:xmpmeta xmlns:x="adobe:ns:meta/"></x:xmpmeta>`,
		"self-closing RDF": `<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"/>`,
	} {
		t.Run(name, func(t *testing.T) {
			if merged, err := MergePacket(packet, Metadata{Title: "T"}); err == nil {
				t.Errorf("expected an error, got packet:\n%s", merged)
			}
		})
	}
}

func TestMergePacket_FindsCreateDateWithAnyPrefix(t *testing.T) {
	for _, packet := range []string{
		strings.NewReplacer("xmlns:xmp=", "xmlns:adobe=", "xmp:", "adobe:").Replace(existingPacket),
		strings.NewReplacer(`xmp:CreateDate="2019-01-02T03:04:05"`, "", "<dc:creator>",
			"<a:CreateDate xmlns:a='http://ns.adobe.com/xap/1.0/'>2019-01-02T03:04:05</a:CreateDate><dc:creator>").Replace(existingPacket),
	} {
		merged, err := MergePacket(packet, Metadata{Title: "T", CreateDate: time.Date(2024, 6, 15, 14, 30, 0, 0, time.UTC)})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(merged, "CreateDate=")+strings.Count(merged, "</a:CreateDate>") != 1 || strings.Contains(merged, "2024-06-15") {
			t.Errorf("a second creation date was added:\n%s", merged)
		}
	}
}
