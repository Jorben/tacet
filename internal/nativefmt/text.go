package nativefmt

import (
	"bytes"
	"context"
	"io"
	"strings"
)

const (
	textPiece  = 16384
	textPieces = 64
)

var textCandidateEncodings = []string{"utf-8", "gb18030"}

// DetectTextEncoding detects the encoding of a plain-text file (TXT/MD/LOG),
// returning "" if the input appears to be binary, UTF-32, or unrecognised.
func DetectTextEncoding(src io.ReadSeeker) string {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return ""
	}
	var head [4]byte
	n, _ := io.ReadFull(src, head[:])
	_, _ = src.Seek(0, io.SeekStart)

	if n >= 4 && (bytes.Equal(head[:4], []byte{0xFF, 0xFE, 0x00, 0x00}) || bytes.Equal(head[:4], []byte{0x00, 0x00, 0xFE, 0xFF})) {
		return "" // UTF-32
	}
	var order []string
	if n >= 2 && head[0] == 0xFF && head[1] == 0xFE {
		order = []string{"utf-16-le"}
	} else if n >= 2 && head[0] == 0xFE && head[1] == 0xFF {
		order = []string{"utf-16-be"}
	} else {
		order = textCandidateEncodings
	}

	for _, enc := range order {
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return ""
		}
		isUTF16 := strings.HasPrefix(enc, "utf-16")
		err := scanEncoded(src, enc, textPiece, 1<<16, func(ch decodedChunk) error {
			if !isUTF16 && strings.IndexByte(ch.text, 0) >= 0 {
				return &FormatError{Code: "binary", Offset: ch.offsets[0]}
			}
			return nil
		})
		if err == nil {
			_, _ = src.Seek(0, io.SeekStart)
			return enc
		}
	}
	_, _ = src.Seek(0, io.SeekStart)
	return ""
}

// TextAdapter implements Adapter for TXT/MD/LOG matching python/plugins/format-text.
type TextAdapter struct {
	Encoding   string
	ChunkChars int // optional override for testing chunk boundaries
}

func (a *TextAdapter) Format() string      { return "txt" }
func (a *TextAdapter) ContentType() string { return "text/plain" }
func (a *TextAdapter) Editable(part string) bool {
	return part == "content"
}
func (a *TextAdapter) Removable(string) bool { return false }

func (a *TextAdapter) Enumerate(io.ReadSeeker) ([]PartInfo, error) {
	return []PartInfo{{ID: "content", ContentType: "text/plain", Class: "text", State: "inspected"}}, nil
}

func (a *TextAdapter) Units(ctx context.Context, src io.ReadSeeker, yield func(Unit) error) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return &FormatError{Code: "io_error", Offset: 0}
	}
	chunkChars := a.ChunkChars
	if chunkChars <= 0 {
		chunkChars = textPiece
	}

	var lineRunes []rune
	var lineOffs []int64
	lineNum := 0
	pendingLF := false
	var lastEnd int64

	emitLine := func(endOff int64) error {
		lineNum++
		lineOffs = append(lineOffs, endOff)
		total := len(lineRunes)
		if total <= textPiece {
			u := Unit{
				Part:    "content",
				Ordinal: lineNum * textPieces,
				Text:    string(lineRunes),
				Offsets: append([]int64(nil), lineOffs...),
			}
			lineRunes = lineRunes[:0]
			lineOffs = lineOffs[:0]
			return yield(u)
		}
		if total > textPiece*textPieces {
			return &FormatError{Code: "line_too_long", Offset: lineOffs[0]}
		}
		nPieces := (total + textPiece - 1) / textPiece
		for k := 0; k < nPieces; k++ {
			lo := k * textPiece
			hi := lo + textPiece
			if hi > total {
				hi = total
			}
			u := Unit{
				Part:    "content",
				Ordinal: lineNum*textPieces + k,
				Text:    string(lineRunes[lo:hi]),
				Offsets: append([]int64(nil), lineOffs[lo:hi+1]...),
			}
			if err := yield(u); err != nil {
				return err
			}
		}
		lineRunes = lineRunes[:0]
		lineOffs = lineOffs[:0]
		return nil
	}

	err := scanEncoded(src, a.Encoding, chunkChars, 1<<16, func(ch decodedChunk) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		runes := []rune(ch.text)
		pos := 0
		if pendingLF && len(runes) > 0 && runes[0] == '\n' {
			pos = 1
		}
		pendingLF = false
		lastEnd = ch.offsets[len(ch.offsets)-1]

		for i := pos; i < len(runes); {
			r := runes[i]
			if r == '\r' || r == '\n' {
				lineRunes = append(lineRunes, runes[pos:i]...)
				lineOffs = append(lineOffs, ch.offsets[pos:i]...)
				if err := emitLine(ch.offsets[i]); err != nil {
					return err
				}
				if r == '\r' {
					if i+1 < len(runes) && runes[i+1] == '\n' {
						i += 2
					} else {
						if i+1 == len(runes) {
							pendingLF = true
						}
						i++
					}
				} else {
					i++
				}
				pos = i
				continue
			}
			i++
		}
		if pos < len(runes) {
			lineRunes = append(lineRunes, runes[pos:]...)
			lineOffs = append(lineOffs, ch.offsets[pos:len(runes)]...)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(lineRunes) > 0 {
		if err := emitLine(lastEnd); err != nil {
			return err
		}
	}
	return nil
}

func (a *TextAdapter) Edits(unit Unit, ops []Op) ([]Edit, error) {
	edits := make([]Edit, 0, len(ops))
	for _, op := range ops {
		data, err := encodeString(a.Encoding, op.Replacement, unit.Offsets[op.Start])
		if err != nil {
			return nil, err
		}
		edits = append(edits, Edit{
			Start:       unit.Offsets[op.Start],
			End:         unit.Offsets[op.End],
			Replacement: data,
		})
	}
	return edits, nil
}

// OpenTextAdapter opens a TextAdapter for src if it is valid plain text.
func OpenTextAdapter(src io.ReadSeeker) (Adapter, error) {
	enc := DetectTextEncoding(src)
	if enc == "" {
		return nil, nil
	}
	return &TextAdapter{Encoding: enc}, nil
}

// TextDriver returns the pluggable FormatDriver for txt, md, and log files.
func TextDriver() FormatDriver {
	return &Kit{
		PluginID:      "tacet.text",
		PluginVersion: "0.1.0",
		FormatList:    []string{"txt", "md", "log"},
		Open:          OpenTextAdapter,
	}
}
