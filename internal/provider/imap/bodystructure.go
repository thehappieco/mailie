package imap

import (
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/mime"
	"github.com/thehappieco/mailie/internal/provider"
)

// maxNodes is the most of a structure that is walked, the parts and what holds
// them: as much as Dovecot describes of a message. A body or an attachment that
// comes after thousands of other parts is still found.
const maxNodes = 10_000

// FlattenBodyStructure turns a BODYSTRUCTURE into a flat list of leaves.
//
// This is what lets the API answer "what is attached to this message" without
// downloading a byte: the server describes the MIME tree in the same FETCH
// that returns the envelope, and every leaf carries the path a later
// BODY[n.m] fetch needs, plus the encoding and charset required to decode that
// part on its own.
//
// Flattening here rather than storing the tree is deliberate. go-imap's
// BodyStructure is an interface over two concrete types, so it does not
// round-trip through JSON without a hand-written marshaller, and the only
// question anyone asks of it is "which path holds the text, and which paths
// are attachments".
//
// At most provider.MaxParts of them, the bodies and the attachments before the
// others, in the order of their sections, and none deeper than
// provider.MaxPartDepth. It walks the tree itself, rather than with go-imap's
// Walk, to stop at these bounds and to take memory for what it keeps alone.
func FlattenBodyStructure(bs imap.BodyStructure) []provider.PartInfo {
	if bs == nil {
		return nil
	}
	w := walk{path: make([]int, 0, provider.MaxPartDepth)}
	w.visit(bs)
	return w.parts()
}

// walk is one structure as it is walked: where it is, and what it keeps.
type walk struct {
	path  []int
	nodes int
	// leaves is how many parts were met, which is the order of their sections.
	leaves                      int
	havePlain, haveHTML         bool
	bodies, attachments, others []leaf
}

// leaf is a part, and which one it was.
type leaf struct {
	at   int
	info provider.PartInfo
}

func (w *walk) visit(bs imap.BodyStructure) {
	w.nodes++
	switch part := bs.(type) {
	case *imap.BodyStructureMultiPart:
		// Structure, not content.
		if len(w.path) == provider.MaxPartDepth {
			return
		}
		for i, child := range part.Children {
			if w.nodes >= maxNodes {
				return
			}
			w.path = append(w.path, i+1)
			w.visit(child)
			w.path = w.path[:len(w.path)-1]
		}
	case *imap.BodyStructureSinglePart:
		// A message/rfc822 part has its own tree inside it, which is not walked:
		// a forwarded message is fetched and parsed as a message when someone
		// asks for it, rather than flattened into its parent's part list where
		// its paths would collide.
		w.leaves++
		w.keep(partInfo(w.path, part))
	}
}

// keep keeps a part where there is room for one of its kind.
func (w *walk) keep(info provider.PartInfo) {
	info.IsBody = w.isBody(info)
	kind := &w.others
	switch {
	case info.IsBody:
		kind = &w.bodies
	case info.IsAttachment:
		kind = &w.attachments
	}
	if len(*kind) < provider.MaxParts {
		*kind = append(*kind, leaf{at: w.leaves, info: info})
	}
}

// parts is what was kept, in the order of its sections.
func (w *walk) parts() []provider.PartInfo {
	all := slices.Concat(w.bodies, w.attachments, w.others)
	all = all[:min(len(all), provider.MaxParts)]
	slices.SortFunc(all, func(a, b leaf) int { return a.at - b.at })
	out := make([]provider.PartInfo, 0, len(all))
	for _, l := range all {
		out = append(out, l.info)
	}
	return out
}

func partInfo(path []int, part *imap.BodyStructureSinglePart) provider.PartInfo {
	if len(path) == 0 {
		// The whole message is one part: IMAP calls it section 1.
		path = []int{1}
	}
	info := provider.PartInfo{
		Path:     append([]int(nil), path...),
		MIMEType: token(part.MediaType()),
		Encoding: token(part.Encoding),
		//nolint:gosec // G115: a MIME part larger than 2 GiB is not something
		// this server fetches, and the value is only ever advisory
		Size:     int64(part.Size),
		Filename: part.Filename(),
	}
	if id := strings.Trim(part.ID, "<>"); len(id) <= provider.MaxIDBytes {
		info.ContentID = id
	}
	if charset := mime.Param(part.Params, "charset"); charset != "" {
		// Of what its type says of a part, the charset is what reading it takes,
		// and the name is read here.
		info.Params = map[string]string{"charset": provider.Cut(charset, provider.MaxTokenChars)}
	}
	var dispositionParams map[string]string
	if d := part.Disposition(); d != nil {
		info.Disposition = token(d.Value)
		dispositionParams = d.Params
	}
	if info.Filename == "" {
		// go-imap reads only the plain filename and name parameters. A name
		// with anything but ASCII in it is often sent only in the RFC 2231
		// form (filename*=utf-8''...), which it leaves raw.
		info.Filename = mime.FilenameFromParams(dispositionParams, part.Params)
	}
	info.IsAttachment = looksLikeAttachment(info)
	if len(info.Filename) > mime.MaxFilenameBytes {
		// Longer than any that is shown: kept as it is shown, extension and all.
		info.Filename = mime.SafeFilename(info.Filename)
	}
	return info
}

// token is a word MIME describes a part with, which has no case.
func token(s string) string {
	return strings.ToLower(provider.Cut(s, provider.MaxTokenChars))
}

// looksLikeAttachment decides what a person would call an attachment.
//
// Not the Content-Disposition alone: plenty of mail attaches a PDF with no
// disposition at all, and plenty marks an inline logo "attachment". The rule
// that matches what people expect is: an explicit attachment disposition, or
// anything non-text that carries a filename, or any non-text leaf that is not
// an inline image referenced by the body.
func looksLikeAttachment(info provider.PartInfo) bool {
	switch info.Disposition {
	case "attachment":
		return true
	case "inline":
		// An inline part with a Content-ID is referenced from the HTML; an
		// inline part without one is usually just a file.
		return info.ContentID == "" && info.Filename != ""
	}
	if strings.HasPrefix(info.MIMEType, "text/") {
		return false
	}
	if info.MIMEType == "message/rfc822" {
		return true
	}
	return info.Filename != "" || info.ContentID == ""
}

// isBody reports whether a part could be the message body, asked of each in the
// order of their sections.
//
// The first text/plain and the first text/html that are not attachments. A
// later text/plain is usually a signature block or a forwarded quote, and
// treating it as the body is how a reply ends up showing the wrong text.
func (w *walk) isBody(info provider.PartInfo) bool {
	var have *bool
	switch {
	case info.IsAttachment:
		return false
	case info.MIMEType == "text/plain":
		have = &w.havePlain
	case info.MIMEType == "text/html":
		have = &w.haveHTML
	default:
		return false
	}
	first := !*have
	*have = true
	return first
}

// Charset reports a part's charset, defaulting to us-ascii the way MIME does.
func Charset(info provider.PartInfo) string {
	if cs, ok := info.Params["charset"]; ok && cs != "" {
		return strings.ToLower(cs)
	}
	if cs, ok := info.Params["CHARSET"]; ok && cs != "" {
		return strings.ToLower(cs)
	}
	return "us-ascii"
}
