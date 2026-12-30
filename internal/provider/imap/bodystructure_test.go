package imap_test

import (
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	goimap "github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/mime"
	"github.com/thehappieco/mailie/internal/provider"
	imapprovider "github.com/thehappieco/mailie/internal/provider/imap"
	"github.com/thehappieco/mailie/internal/store"
)

// text builds a text leaf.
func text(subtype, encoding string, size uint32, params map[string]string) *goimap.BodyStructureSinglePart {
	return &goimap.BodyStructureSinglePart{
		Type: "text", Subtype: subtype, Encoding: encoding, Size: size, Params: params,
		Text: &goimap.BodyStructureText{},
	}
}

func file(mediaType, subtype, filename, disposition, contentID string, size uint32) *goimap.BodyStructureSinglePart {
	part := &goimap.BodyStructureSinglePart{
		Type: mediaType, Subtype: subtype, Encoding: "base64", Size: size, ID: contentID,
	}
	if disposition != "" || filename != "" {
		part.Extended = &goimap.BodyStructureSinglePartExt{
			Disposition: &goimap.BodyStructureDisposition{
				Value:  disposition,
				Params: map[string]string{"filename": filename},
			},
		}
	}
	return part
}

func TestASinglePartMessageIsSectionOne(t *testing.T) {
	// The walk gives the root an empty path; IMAP addresses it as BODY[1], and
	// fetching BODY[] instead returns the headers too.
	parts := imapprovider.FlattenBodyStructure(text("plain", "7bit", 42, nil))

	if len(parts) != 1 {
		t.Fatalf("got %d parts, want 1", len(parts))
	}
	if got := parts[0].PathString(); got != "1" {
		t.Fatalf("path = %q, want 1", got)
	}
	if !parts[0].IsBody {
		t.Error("the only text part is the body")
	}
	if parts[0].IsAttachment {
		t.Error("a bare text/plain message is not an attachment")
	}
}

func TestANestedMessageYieldsIMAPPathsThatCanBeFetched(t *testing.T) {
	// multipart/mixed( multipart/alternative( text/plain, text/html ), application/pdf )
	structure := &goimap.BodyStructureMultiPart{
		Subtype: "mixed",
		Children: []goimap.BodyStructure{
			&goimap.BodyStructureMultiPart{
				Subtype: "alternative",
				Children: []goimap.BodyStructure{
					text("plain", "quoted-printable", 100, map[string]string{"charset": "utf-8"}),
					text("html", "base64", 200, map[string]string{"charset": "utf-8"}),
				},
			},
			file("application", "pdf", "fatura.pdf", "attachment", "", 50000),
		},
	}

	parts := imapprovider.FlattenBodyStructure(structure)
	var paths []string
	for _, p := range parts {
		paths = append(paths, p.PathString())
	}
	want := []string{"1.1", "1.2", "2"}
	if len(paths) != len(want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Fatalf("paths = %v, want %v", paths, want)
		}
	}
}

func TestTheFirstTextPartOfEachKindIsTheBody(t *testing.T) {
	// A later text/plain is usually a signature or a quoted reply. Treating it
	// as the body shows the wrong text.
	structure := &goimap.BodyStructureMultiPart{
		Subtype: "mixed",
		Children: []goimap.BodyStructure{
			text("plain", "7bit", 100, nil),
			text("html", "7bit", 200, nil),
			text("plain", "7bit", 20, nil),
		},
	}

	parts := imapprovider.FlattenBodyStructure(structure)
	if !parts[0].IsBody || !parts[1].IsBody {
		t.Fatal("the first text/plain and the first text/html are the body")
	}
	if parts[2].IsBody {
		t.Fatal("a second text/plain is not the body")
	}
}

func TestAnAttachmentIsRecognisedByDispositionOrByBeingAFile(t *testing.T) {
	structure := &goimap.BodyStructureMultiPart{
		Subtype: "mixed",
		Children: []goimap.BodyStructure{
			text("plain", "7bit", 100, nil),
			// The explicit case.
			file("application", "pdf", "fatura.pdf", "attachment", "", 1000),
			// No disposition at all, which plenty of mail does.
			file("image", "jpeg", "", "", "", 2000),
		},
	}

	parts := imapprovider.FlattenBodyStructure(structure)
	if parts[0].IsAttachment {
		t.Error("the text body is not an attachment")
	}
	if !parts[1].IsAttachment {
		t.Error("a part disposed as an attachment is one")
	}
	if !parts[2].IsAttachment {
		t.Error("a non-text part with no disposition is still a file to a person")
	}
}

func TestAnInlineImageReferencedFromTheBodyIsNotAnAttachment(t *testing.T) {
	// A logo the HTML pulls in with cid: should not appear in the attachment
	// list beside the invoice the person actually attached.
	structure := &goimap.BodyStructureMultiPart{
		Subtype: "related",
		Children: []goimap.BodyStructure{
			text("html", "7bit", 300, nil),
			file("image", "png", "logo.png", "inline", "<logo@example.com>", 4000),
		},
	}

	parts := imapprovider.FlattenBodyStructure(structure)
	if parts[1].IsAttachment {
		t.Error("an inline part with a Content-ID is referenced from the body")
	}
	if parts[1].ContentID != "logo@example.com" {
		t.Errorf("ContentID = %q, want the angle brackets stripped", parts[1].ContentID)
	}
}

func TestAForwardedMessageIsOneAttachmentNotItsContents(t *testing.T) {
	// Descending into message/rfc822 would flatten its parts into the
	// parent's list, where their paths mean something else entirely.
	inner := &goimap.BodyStructureSinglePart{
		Type: "message", Subtype: "rfc822", Encoding: "7bit", Size: 5000,
		MessageRFC822: &goimap.BodyStructureMessageRFC822{
			BodyStructure: &goimap.BodyStructureMultiPart{
				Subtype:  "alternative",
				Children: []goimap.BodyStructure{text("plain", "7bit", 10, nil)},
			},
		},
	}
	structure := &goimap.BodyStructureMultiPart{
		Subtype:  "mixed",
		Children: []goimap.BodyStructure{text("plain", "7bit", 100, nil), inner},
	}

	parts := imapprovider.FlattenBodyStructure(structure)
	if len(parts) != 2 {
		t.Fatalf("got %d parts, want the forwarded message counted once: %v", len(parts), parts)
	}
	if !parts[1].IsAttachment || parts[1].MIMEType != "message/rfc822" {
		t.Errorf("the forwarded message = %+v", parts[1])
	}
}

func TestTheEncodingAndCharsetNeededToDecodeAPartAreKept(t *testing.T) {
	// A part fetched on its own arrives still transfer-encoded and in its own
	// charset; without these two values it cannot be turned back into text.
	parts := imapprovider.FlattenBodyStructure(
		text("plain", "QUOTED-PRINTABLE", 100, map[string]string{"charset": "ISO-8859-1"}))

	if parts[0].Encoding != "quoted-printable" {
		t.Errorf("encoding = %q, want it lowercased", parts[0].Encoding)
	}
	if got := imapprovider.Charset(parts[0]); got != "iso-8859-1" {
		t.Errorf("charset = %q", got)
	}
}

func TestAPartWithNoCharsetDefaultsTheWayMIMEDoes(t *testing.T) {
	parts := imapprovider.FlattenBodyStructure(text("plain", "7bit", 10, nil))
	if got := imapprovider.Charset(parts[0]); got != "us-ascii" {
		t.Fatalf("charset = %q, want us-ascii", got)
	}
}

func TestANilBodyStructureYieldsNoParts(t *testing.T) {
	if parts := imapprovider.FlattenBodyStructure(nil); parts != nil {
		t.Fatalf("got %v", parts)
	}
}

func TestPartInfoSurvivesARoundTripThroughItsPathString(t *testing.T) {
	info := provider.PartInfo{Path: []int{2, 1}}
	if got := info.PathString(); got != "2.1" {
		t.Fatalf("PathString = %q", got)
	}
}

func TestAFilenameSentOnlyInItsRFC2231FormIsKept(t *testing.T) {
	// go-imap reads the plain filename and name parameters only. A name with
	// anything but ASCII in it often arrives only as filename*=, and without
	// this the attachment would be listed as "part-2.pdf".
	pdf := &goimap.BodyStructureSinglePart{
		Type: "application", Subtype: "pdf", Encoding: "base64", Size: 5000,
		Extended: &goimap.BodyStructureSinglePartExt{
			Disposition: &goimap.BodyStructureDisposition{
				Value:  "attachment",
				Params: map[string]string{"filename*": "utf-8''Relat%C3%B3rio%202026.pdf"},
			},
		},
	}
	named := &goimap.BodyStructureSinglePart{
		Type: "application", Subtype: "pdf", Encoding: "base64", Size: 5000,
		Params: map[string]string{"name*0*": "utf-8''Or%C3%A7a", "name*1": "mento.pdf"},
	}
	parts := imapprovider.FlattenBodyStructure(&goimap.BodyStructureMultiPart{
		Subtype:  "mixed",
		Children: []goimap.BodyStructure{text("plain", "7bit", 10, nil), pdf, named},
	})
	if len(parts) != 3 {
		t.Fatalf("got %d parts", len(parts))
	}
	if got := parts[1].Filename; got != "Relatório 2026.pdf" {
		t.Errorf("filename* = %q, want it decoded", got)
	}
	if got := parts[2].Filename; got != "Orçamento.pdf" {
		t.Errorf("name*0*/name*1 = %q, want the continuations joined and decoded", got)
	}
	if !parts[1].IsAttachment || !parts[2].IsAttachment {
		t.Error("a named PDF is an attachment")
	}
}

// multipart is a multipart of its children.
func multipart(subtype string, children ...goimap.BodyStructure) *goimap.BodyStructureMultiPart {
	return &goimap.BodyStructureMultiPart{Subtype: subtype, Children: children}
}

func TestAMessageOfEndlessPartsKeepsItsBodyAndItsAttachments(t *testing.T) {
	children := []goimap.BodyStructure{}
	for i := range 4000 {
		children = append(children, file("image", "png", "", "inline", fmt.Sprintf("<i%d@x>", i), 10))
	}
	children = append(children, multipart("alternative", text("plain", "7bit", 1, nil), text("html", "7bit", 1, nil)))
	for i := range 4000 {
		children = append(children, file("image", "png", "", "inline", fmt.Sprintf("<j%d@x>", i), 10))
	}
	for i := range 20 {
		children = append(children, file("application", "pdf", fmt.Sprintf("%d.pdf", i), "attachment", "", 10))
	}
	parts := imapprovider.FlattenBodyStructure(multipart("mixed", children...))

	if len(parts) != provider.MaxParts {
		t.Fatalf("%d parts were kept, want %d", len(parts), provider.MaxParts)
	}
	var bodies, files []string
	for i, p := range parts {
		if i > 0 && slices.Compare(parts[i-1].Path, p.Path) >= 0 {
			t.Fatalf("part %s comes after %s", p.PathString(), parts[i-1].PathString())
		}
		switch {
		case p.IsBody:
			bodies = append(bodies, p.PathString())
		case p.IsAttachment:
			files = append(files, p.PathString()+" "+p.Filename)
		}
	}
	if want := []string{"4001.1", "4001.2"}; !slices.Equal(bodies, want) {
		t.Errorf("the bodies = %q, want %q", bodies, want)
	}
	if len(files) != 20 || files[0] != "8002 0.pdf" || files[19] != "8021 19.pdf" {
		t.Errorf("the attachments = %q", files)
	}
	if parts[0].PathString() != "1" {
		t.Errorf("the first other part kept is %s", parts[0].PathString())
	}
}

func TestAStructureIsWalkedNoFurtherThanItsBounds(t *testing.T) {
	// More levels than any section path has, each with a part of its own: only
	// the ones that can be asked for are kept, in memory for them alone.
	deep := goimap.BodyStructure(text("plain", "7bit", 1, nil))
	for range 2000 {
		deep = multipart("mixed", file("image", "png", "", "inline", "", 1), deep)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	parts := imapprovider.FlattenBodyStructure(deep)
	runtime.ReadMemStats(&after)
	if len(parts) != provider.MaxPartDepth {
		t.Errorf("%d parts of a tree with one at each level, want %d", len(parts), provider.MaxPartDepth)
	}
	if last := parts[len(parts)-1].PathString(); strings.Count(last, ".") != provider.MaxPartDepth-1 {
		t.Errorf("the deepest part kept is %.200s", last)
	} else if _, ok := store.ParsePartPath(last); !ok {
		t.Errorf("part %s cannot be asked for", last)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
		t.Errorf("a walk that keeps %d parts took %d bytes", len(parts), n)
	}

	// And as many parts as nothing honest has cost what is walked of them.
	wide := make([]goimap.BodyStructure, 200_000)
	image := file("image", "png", "", "inline", "", 1)
	for i := range wide {
		wide[i] = image
	}
	wide[len(wide)-1] = text("plain", "7bit", 1, nil)
	parts = imapprovider.FlattenBodyStructure(multipart("mixed", wide...))
	if len(parts) != provider.MaxParts || slices.ContainsFunc(parts, func(p provider.PartInfo) bool { return p.IsBody }) {
		t.Errorf("a tree of %d parts was walked to its end", len(wide))
	}
}

func TestAMessageWithAsManyAttachmentsAsAPersonSendsKeepsThemAll(t *testing.T) {
	children := []goimap.BodyStructure{
		multipart("related",
			multipart("alternative", text("plain", "quoted-printable", 10, map[string]string{"charset": "ISO-8859-1"}),
				text("html", "BASE64", 20, map[string]string{"Charset": "utf-8"})),
			file("image", "png", "logo.png", "inline", "<logo@example.com>", 30)),
	}
	for i := range 900 {
		children = append(children, file("application", "pdf", fmt.Sprintf("relatório %03d.pdf", i), "attachment", "", 40))
	}
	parts := imapprovider.FlattenBodyStructure(multipart("mixed", children...))
	if len(parts) != 903 {
		t.Fatalf("%d parts, want 903", len(parts))
	}
	for i, want := range []provider.PartInfo{
		{Path: []int{1, 1, 1}, MIMEType: "text/plain", Encoding: "quoted-printable", Size: 10, IsBody: true,
			Params: map[string]string{"charset": "ISO-8859-1"}},
		{Path: []int{1, 1, 2}, MIMEType: "text/html", Encoding: "base64", Size: 20, IsBody: true,
			Params: map[string]string{"charset": "utf-8"}},
		{Path: []int{1, 2}, MIMEType: "image/png", Encoding: "base64", Disposition: "inline", Filename: "logo.png",
			ContentID: "logo@example.com", Size: 30},
		{Path: []int{2}, MIMEType: "application/pdf", Encoding: "base64", Disposition: "attachment",
			Filename: "relatório 000.pdf", Size: 40, IsAttachment: true},
	} {
		if !reflect.DeepEqual(parts[i], want) {
			t.Errorf("part %d = %+v, want %+v", i, parts[i], want)
		}
	}
	if last := parts[902]; last.Filename != "relatório 899.pdf" || !last.IsAttachment || last.PathString() != "901" {
		t.Errorf("the last attachment = %+v", last)
	}
}

func TestAPartKeepsNoMoreOfAnyOfItsTextsThanItsBound(t *testing.T) {
	long := strings.Repeat("é", 100_000)
	part := file("application", long, long+".pdf", "attachment", "<"+strings.Repeat("a", 999)+">", 10)
	part.Encoding = long
	part.Params = map[string]string{"charset": long, "x": long}
	p := imapprovider.FlattenBodyStructure(part)[0]
	word := strings.Repeat("é", provider.MaxTokenChars)
	if p.Encoding != word || !strings.HasPrefix(word, p.MIMEType[len("application/"):]) || p.ContentID != "" ||
		!reflect.DeepEqual(p.Params, map[string]string{"charset": word}) {
		t.Errorf("a type of %d bytes, an encoding of %d, a Content-ID of %d and %d parameters",
			len(p.MIMEType), len(p.Encoding), len(p.ContentID), len(p.Params))
	}
	// The name is what was always shown of it, its extension with it.
	whole := provider.PartInfo{MIMEType: "application/pdf", Filename: long + ".pdf"}
	if len(p.Filename) > mime.MaxFilenameBytes || mime.Filename(p) != mime.Filename(whole) {
		t.Errorf("a name of %d bytes, shown as %q", len(p.Filename), mime.Filename(p))
	}
}
