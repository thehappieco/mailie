package imap

import (
	"bytes"
	"io"
	"mime"

	"github.com/emersion/go-message/charset"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
)

// newWords is what go-imap reads the encoded words of a header with: without
// one, a subject encoded in anything but UTF-8 arrives as mojibake and stays that
// way in the index. It is one connection's, and its reader's alone.
func newWords() *mime.WordDecoder {
	return &mime.WordDecoder{CharsetReader: (&wordReader{known: map[encoding.Encoding]*encoding.Decoder{}}).read}
}

// wordReader decodes the encoded words of one connection. Each names its
// charset, and what charset.Reader gives for one takes two buffers whatever its
// length: so the decoder of each charset is made once, and gets each word whole.
type wordReader struct {
	// known is kept by the encoding that was found, and not by its name: a
	// charset has one decoder, however it is written.
	known map[encoding.Encoding]*encoding.Decoder
	held  bytes.Buffer
}

func (w *wordReader) read(name string, word io.Reader) (io.Reader, error) {
	found := encodingOf(name)
	if found == nil {
		return charset.Reader(name, word)
	}
	decoder := w.known[found]
	if decoder == nil {
		decoder = found.NewDecoder()
		w.known[found] = decoder
	}
	w.held.Reset()
	if _, err := w.held.ReadFrom(word); err != nil {
		return nil, err
	}
	text, err := decoder.Bytes(w.held.Bytes())
	return bytes.NewReader(text), err
}

// encodingOf looks a charset up where charset.Reader does, and is nil for the few
// that one has a table of its own for.
func encodingOf(name string) encoding.Encoding {
	for _, look := range []func() (encoding.Encoding, error){
		func() (encoding.Encoding, error) { return ianaindex.MIME.Encoding(name) },
		func() (encoding.Encoding, error) { return ianaindex.MIME.Encoding("cs" + name) },
		func() (encoding.Encoding, error) { return htmlindex.Get(name) },
	} {
		if found, err := look(); err == nil && found != nil {
			return found
		}
	}
	return nil
}
