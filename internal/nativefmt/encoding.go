package nativefmt

import (
	"bytes"
	"encoding/binary"
	"io"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/transform"
)

type encodingSpec struct {
	canonical string
	bom       []byte
	oppBOM    []byte
	enc       encoding.Encoding // nil for utf-8 and utf-16 handled directly
}

var textEncodings = map[string]encodingSpec{
	"utf-8":     {canonical: "utf-8", bom: []byte{0xEF, 0xBB, 0xBF}},
	"utf-8-sig": {canonical: "utf-8", bom: []byte{0xEF, 0xBB, 0xBF}},
	"utf-16-le": {canonical: "utf-16-le", bom: []byte{0xFF, 0xFE}, oppBOM: []byte{0xFE, 0xFF}},
	"utf-16-be": {canonical: "utf-16-be", bom: []byte{0xFE, 0xFF}, oppBOM: []byte{0xFF, 0xFE}},
	"gb18030":   {canonical: "gb18030", enc: simplifiedchinese.GB18030},
	"big5":      {canonical: "big5", enc: traditionalchinese.Big5},
	"cp1252":    {canonical: "cp1252", enc: charmap.Windows1252},
}

var csvEncodings = map[string]encodingSpec{
	"utf-8":     {canonical: "utf-8", bom: []byte{0xEF, 0xBB, 0xBF}},
	"utf-8-sig": {canonical: "utf-8", bom: []byte{0xEF, 0xBB, 0xBF}},
	"gb18030":   {canonical: "gb18030", enc: simplifiedchinese.GB18030},
	"big5":      {canonical: "big5", enc: traditionalchinese.Big5},
	"cp1252":    {canonical: "cp1252", enc: charmap.Windows1252},
}

// encodeString strictly encodes s using the named encoding. Any unencodable
// code point returns FormatError("unencodable_text", offset).
func encodeString(encName, s string, offset int64) ([]byte, error) {
	spec, ok := textEncodings[encName]
	if !ok {
		return nil, &FormatError{Code: "unsupported_encoding", Offset: offset}
	}
	switch spec.canonical {
	case "utf-8":
		if !utf8.ValidString(s) {
			return nil, &FormatError{Code: "unencodable_text", Offset: offset}
		}
		return []byte(s), nil
	case "utf-16-le", "utf-16-be":
		le := spec.canonical == "utf-16-le"
		out := make([]byte, 0, len(s)*2)
		var pair [2]byte
		for _, r := range s {
			if r >= 0xD800 && r <= 0xDFFF {
				return nil, &FormatError{Code: "unencodable_text", Offset: offset}
			}
			if r <= 0xFFFF {
				if le {
					binary.LittleEndian.PutUint16(pair[:], uint16(r))
				} else {
					binary.BigEndian.PutUint16(pair[:], uint16(r))
				}
				out = append(out, pair[0], pair[1])
			} else {
				r1, r2 := utf16.EncodeRune(r)
				if le {
					binary.LittleEndian.PutUint16(pair[:], uint16(r1))
					out = append(out, pair[0], pair[1])
					binary.LittleEndian.PutUint16(pair[:], uint16(r2))
					out = append(out, pair[0], pair[1])
				} else {
					binary.BigEndian.PutUint16(pair[:], uint16(r1))
					out = append(out, pair[0], pair[1])
					binary.BigEndian.PutUint16(pair[:], uint16(r2))
					out = append(out, pair[0], pair[1])
				}
			}
		}
		return out, nil
	default:
		out, err := spec.enc.NewEncoder().Bytes([]byte(s))
		if err != nil {
			return nil, &FormatError{Code: "unencodable_text", Offset: offset}
		}
		return out, nil
	}
}

// decodeStrictBytes strictly decodes a complete byte slice (e.g. one CSV cell)
// under the named encoding, checking canonical round-trip where applicable.
func decodeStrictBytes(encName string, raw []byte, offset int64) (string, error) {
	spec, ok := textEncodings[encName]
	if !ok {
		return "", &FormatError{Code: "unsupported_encoding", Offset: offset}
	}
	if len(raw) == 0 {
		return "", nil
	}
	switch spec.canonical {
	case "utf-8":
		if !utf8.Valid(raw) {
			// Find exact first invalid byte offset for diagnostics.
			i := 0
			for i < len(raw) {
				r, sz := utf8.DecodeRune(raw[i:])
				if r == utf8.RuneError && sz == 1 {
					return "", &FormatError{Code: "invalid_encoding", Offset: offset + int64(i)}
				}
				i += sz
			}
			return "", &FormatError{Code: "invalid_encoding", Offset: offset}
		}
		return string(raw), nil
	default:
		decoded, err := spec.enc.NewDecoder().Bytes(raw)
		if err != nil {
			return "", &FormatError{Code: "invalid_encoding", Offset: offset}
		}
		// Verify canonical round-trip: invalid bytes decode to U+FFFD which
		// will fail to re-encode back to the original invalid byte sequence.
		reencoded, err := spec.enc.NewEncoder().Bytes(decoded)
		if err != nil || !bytes.Equal(reencoded, raw) {
			return "", &FormatError{Code: "invalid_encoding", Offset: offset}
		}
		return string(decoded), nil
	}
}

// decodedChunk holds one decoded chunk of text and the absolute byte offset
// of every code point plus one trailing offset for the end of the chunk.
type decodedChunk struct {
	text    string
	offsets []int64 // len == utf8.RuneCountInString(text) + 1
}

// scanEncoded streams src in bounded blocks, strictly decoding under encName
// and yielding chunks of up to chunkChars code points with exact byte offsets.
func scanEncoded(src io.Reader, encName string, chunkChars, readSize int, yield func(decodedChunk) error) error {
	spec, ok := textEncodings[encName]
	if !ok {
		return &FormatError{Code: "unsupported_encoding", Offset: 0}
	}
	if chunkChars <= 0 {
		chunkChars = 16384
	}
	if readSize <= 0 {
		readSize = 1 << 16
	}

	var base int64
	var held []byte
	var head []byte
	started := false

	var textRunes []rune
	var offs []int64

	flushChunks := func(endOffset int64, final bool) error {
		for len(textRunes) >= chunkChars {
			cut := chunkChars
			pieceOffs := make([]int64, cut+1)
			copy(pieceOffs, offs[:cut])
			if len(offs) > cut {
				pieceOffs[cut] = offs[cut]
			} else {
				pieceOffs[cut] = endOffset
			}
			if err := yield(decodedChunk{text: string(textRunes[:cut]), offsets: pieceOffs}); err != nil {
				return err
			}
			textRunes = append(textRunes[:0], textRunes[cut:]...)
			offs = append(offs[:0], offs[cut:]...)
		}
		if final && len(textRunes) > 0 {
			pieceOffs := make([]int64, len(offs)+1)
			copy(pieceOffs, offs)
			pieceOffs[len(offs)] = endOffset
			if err := yield(decodedChunk{text: string(textRunes), offsets: pieceOffs}); err != nil {
				return err
			}
			textRunes = textRunes[:0]
			offs = offs[:0]
		}
		return nil
	}

	var xdec transform.Transformer
	var xenc transform.Transformer
	if spec.enc != nil {
		xdec = spec.enc.NewDecoder()
		xenc = spec.enc.NewEncoder()
	}

	buf := make([]byte, readSize)
	for {
		n, rerr := src.Read(buf)
		eof := false
		if rerr != nil {
			if rerr == io.EOF {
				eof = true
			} else {
				return rerr
			}
		}
		block := buf[:n]
		if !started {
			head = append(head, block...)
			if len(head) < 3 && !eof {
				continue
			}
			started = true
			if len(spec.oppBOM) > 0 && bytes.HasPrefix(head, spec.oppBOM) {
				return &FormatError{Code: "bom_mismatch", Offset: 0}
			}
			if len(spec.bom) > 0 && bytes.HasPrefix(head, spec.bom) {
				base = int64(len(spec.bom))
				head = head[len(spec.bom):]
			}
			block = head
		}

		data := block
		if len(held) > 0 {
			data = make([]byte, len(held)+len(block))
			copy(data, held)
			copy(data[len(held):], block)
			held = nil
		}

		if len(data) > 0 || eof {
			consumed, newHeld, err := decodeStreamBlock(spec, xdec, xenc, data, base, eof, &textRunes, &offs)
			if err != nil {
				return err
			}
			base += int64(consumed)
			held = newHeld
			if err := flushChunks(base, eof); err != nil {
				return err
			}
		}
		if eof {
			return nil
		}
	}
}

func decodeStreamBlock(
	spec encodingSpec,
	xdec, xenc transform.Transformer,
	data []byte,
	base int64,
	eof bool,
	outRunes *[]rune,
	outOffs *[]int64,
) (consumed int, held []byte, err error) {
	switch spec.canonical {
	case "utf-8":
		i := 0
		for i < len(data) {
			if !eof && !utf8.FullRune(data[i:]) {
				break
			}
			r, sz := utf8.DecodeRune(data[i:])
			if r == utf8.RuneError && sz == 1 {
				return 0, nil, &FormatError{Code: "invalid_encoding", Offset: base + int64(i)}
			}
			*outRunes = append(*outRunes, r)
			*outOffs = append(*outOffs, base+int64(i))
			i += sz
		}
		if i < len(data) {
			held = append([]byte(nil), data[i:]...)
		}
		return i, held, nil

	case "utf-16-le", "utf-16-be":
		le := spec.canonical == "utf-16-le"
		i := 0
		for i < len(data) {
			if len(data)-i < 2 {
				if eof {
					return 0, nil, &FormatError{Code: "invalid_encoding", Offset: base + int64(i)}
				}
				break
			}
			var u uint16
			if le {
				u = binary.LittleEndian.Uint16(data[i : i+2])
			} else {
				u = binary.BigEndian.Uint16(data[i : i+2])
			}
			if u >= 0xD800 && u <= 0xDBFF {
				if len(data)-i < 4 {
					if eof {
						return 0, nil, &FormatError{Code: "invalid_encoding", Offset: base + int64(i)}
					}
					break
				}
				var lo uint16
				if le {
					lo = binary.LittleEndian.Uint16(data[i+2 : i+4])
				} else {
					lo = binary.BigEndian.Uint16(data[i+2 : i+4])
				}
				if lo < 0xDC00 || lo > 0xDFFF {
					return 0, nil, &FormatError{Code: "invalid_encoding", Offset: base + int64(i)}
				}
				*outRunes = append(*outRunes, utf16.DecodeRune(rune(u), rune(lo)))
				*outOffs = append(*outOffs, base+int64(i))
				i += 4
			} else if u >= 0xDC00 && u <= 0xDFFF {
				return 0, nil, &FormatError{Code: "invalid_encoding", Offset: base + int64(i)}
			} else {
				*outRunes = append(*outRunes, rune(u))
				*outOffs = append(*outOffs, base+int64(i))
				i += 2
			}
		}
		if i < len(data) {
			held = append([]byte(nil), data[i:]...)
		}
		return i, held, nil

	default:
		if len(data) == 0 {
			return 0, nil, nil
		}
		// Decode as many complete multibyte characters as possible using x/text.
		dst := make([]byte, len(data)*4+16)
		xdec.Reset()
		nDst, nSrc, terr := xdec.Transform(dst, data, eof)
		if terr != nil && terr != transform.ErrShortSrc {
			return 0, nil, &FormatError{Code: "invalid_encoding", Offset: base + int64(nSrc)}
		}
		rawConsumed := data[:nSrc]
		decoded := dst[:nDst]
		if nSrc < len(data) {
			if eof {
				return 0, nil, &FormatError{Code: "invalid_encoding", Offset: base + int64(nSrc)}
			}
			held = append([]byte(nil), data[nSrc:]...)
		}

		// Walk decoded UTF-8 runes, computing exact byte offsets and checking
		// strict canonical round-trip against rawConsumed.
		var rebuf [8]byte
		var utf8buf [4]byte
		pos := 0
		for di := 0; di < len(decoded); {
			r, rsz := utf8.DecodeRune(decoded[di:])
			di += rsz
			if r < 0x80 && pos < len(rawConsumed) && rawConsumed[pos] == byte(r) {
				*outRunes = append(*outRunes, r)
				*outOffs = append(*outOffs, base+int64(pos))
				pos++
				continue
			}
			ulen := utf8.EncodeRune(utf8buf[:], r)
			xenc.Reset()
			en, _, eerr := xenc.Transform(rebuf[:], utf8buf[:ulen], true)
			if eerr != nil || pos+en > len(rawConsumed) || !bytes.Equal(rawConsumed[pos:pos+en], rebuf[:en]) {
				return 0, nil, &FormatError{Code: "non_canonical_encoding", Offset: base + int64(pos)}
			}
			*outRunes = append(*outRunes, r)
			*outOffs = append(*outOffs, base+int64(pos))
			pos += en
		}
		if pos != len(rawConsumed) {
			return 0, nil, &FormatError{Code: "invalid_encoding", Offset: base + int64(pos)}
		}
		return nSrc, held, nil
	}
}
