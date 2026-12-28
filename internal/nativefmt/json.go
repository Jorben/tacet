package nativefmt

import (
	"bytes"
	"context"
	"io"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	jsonMaxDepth          = 128
	jsonMaxKeyChars       = 4096
	jsonMaxKeysPerObject  = 1_000_000
	jsonMaxKeyBytesPerObj = 64 << 20
	jsonMaxNumberBytes    = 1024
	jsonMaxStringChars    = 256 << 20
	jsonReadSize          = 1 << 16
	jsonMaxRecordBytes    = 64 << 20
	jsonPiece             = 16384
	jsonPieces            = 64
	jsonMinNumberDigits   = 7
)

type jsonEventKind uint8

const (
	jsonStartObject jsonEventKind = iota + 1
	jsonEndObject
	jsonStartArray
	jsonEndArray
	jsonKey
	jsonStringBegin
	jsonStringChunk
	jsonStringEnd
	jsonNumber
	jsonLiteral
)

type jsonEvent struct {
	kind       jsonEventKind
	start      int64
	end        int64
	text       string
	offsets    []int64
	occurrence int
	record     int
}

type jsonFrame struct {
	isObject bool
	keys     map[string]int
	keyBytes int64
}

type jsonState uint8

const (
	jsValue jsonState = iota
	jsArrayFirst
	jsObjectFirst
	jsObjectKey
	jsColon
	jsAfter
	jsTopEnd
)

type jsonScanner struct {
	src         io.Reader
	jsonl       bool
	buf         []byte
	pos         int
	base        int64
	eof         bool
	record      int
	recordStart int64
}

func newJSONScanner(src io.Reader, jsonl bool) *jsonScanner {
	return &jsonScanner{
		src:    src,
		jsonl:  jsonl,
		record: -1,
	}
}

func (s *jsonScanner) abs() int64 { return s.base + int64(s.pos) }

func (s *jsonScanner) fill() (bool, error) {
	if s.eof {
		return false, nil
	}
	if s.pos > 0 {
		rem := len(s.buf) - s.pos
		copy(s.buf[:rem], s.buf[s.pos:])
		s.buf = s.buf[:rem]
		s.base += int64(s.pos)
		s.pos = 0
	}
	tmp := make([]byte, jsonReadSize)
	n, err := s.src.Read(tmp)
	if n > 0 {
		s.buf = append(s.buf, tmp[:n]...)
	}
	if err != nil {
		if err == io.EOF {
			if n == 0 {
				s.eof = true
				return false, nil
			}
			return true, nil
		}
		return false, err
	}
	if n == 0 {
		s.eof = true
		return false, nil
	}
	return true, nil
}

func (s *jsonScanner) ensure(n int) (bool, error) {
	for len(s.buf)-s.pos < n {
		ok, err := s.fill()
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func (s *jsonScanner) skipWS(allowLF bool) (int, error) {
	for {
		for s.pos < len(s.buf) {
			b := s.buf[s.pos]
			if b == ' ' || b == '\t' || b == '\r' || (allowLF && b == '\n') {
				s.pos++
				continue
			}
			return int(b), nil
		}
		ok, err := s.fill()
		if err != nil {
			return -1, err
		}
		if !ok {
			return -1, nil
		}
	}
}

func (s *jsonScanner) checkRecordSize() error {
	if s.jsonl && s.abs()-s.recordStart > jsonMaxRecordBytes {
		return &FormatError{Code: "record_too_large", Offset: s.abs()}
	}
	return nil
}

func hexVal(b byte) (uint16, bool) {
	switch {
	case b >= '0' && b <= '9':
		return uint16(b - '0'), true
	case b >= 'a' && b <= 'f':
		return uint16(b-'a') + 10, true
	case b >= 'A' && b <= 'F':
		return uint16(b-'A') + 10, true
	default:
		return 0, false
	}
}

func parseHex4(b []byte) (uint16, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var v uint16
	for i := 0; i < 4; i++ {
		d, ok := hexVal(b[i])
		if !ok {
			return 0, false
		}
		v = (v << 4) | d
	}
	return v, true
}

func (s *jsonScanner) readEscape() (rune, int64, error) {
	start := s.abs()
	ok, err := s.ensure(2)
	if err != nil {
		return 0, 0, err
	}
	if !ok {
		return 0, 0, &FormatError{Code: "unterminated_string", Offset: start}
	}
	sel := s.buf[s.pos+1]
	switch sel {
	case '"':
		s.pos += 2
		return '"', start, nil
	case '\\':
		s.pos += 2
		return '\\', start, nil
	case '/':
		s.pos += 2
		return '/', start, nil
	case 'b':
		s.pos += 2
		return '\b', start, nil
	case 'f':
		s.pos += 2
		return '\f', start, nil
	case 'n':
		s.pos += 2
		return '\n', start, nil
	case 'r':
		s.pos += 2
		return '\r', start, nil
	case 't':
		s.pos += 2
		return '\t', start, nil
	case 'u':
		ok, err := s.ensure(6)
		if err != nil {
			return 0, 0, err
		}
		if !ok {
			return 0, 0, &FormatError{Code: "bad_unicode_escape", Offset: start}
		}
		unit, valid := parseHex4(s.buf[s.pos+2 : s.pos+6])
		if !valid {
			return 0, 0, &FormatError{Code: "bad_unicode_escape", Offset: start}
		}
		if unit >= 0xD800 && unit <= 0xDBFF {
			ok, err := s.ensure(12)
			if err != nil {
				return 0, 0, err
			}
			if !ok || s.buf[s.pos+6] != '\\' || s.buf[s.pos+7] != 'u' {
				return 0, 0, &FormatError{Code: "lone_surrogate", Offset: start}
			}
			low, validLow := parseHex4(s.buf[s.pos+8 : s.pos+12])
			if !validLow || low < 0xDC00 || low > 0xDFFF {
				return 0, 0, &FormatError{Code: "lone_surrogate", Offset: start}
			}
			s.pos += 12
			return utf16.DecodeRune(rune(unit), rune(low)), start, nil
		}
		if unit >= 0xDC00 && unit <= 0xDFFF {
			return 0, 0, &FormatError{Code: "lone_surrogate", Offset: start}
		}
		s.pos += 6
		return rune(unit), start, nil
	default:
		return 0, 0, &FormatError{Code: "bad_escape", Offset: start}
	}
}

func incompleteUTF8Tail(run []byte) int {
	for k := 1; k <= 3 && k <= len(run); k++ {
		b := run[len(run)-k]
		if b < 0x80 {
			return 0
		}
		if b >= 0xC0 {
			need := 4
			if b < 0xE0 {
				need = 2
			} else if b < 0xF0 {
				need = 3
			}
			if need > k {
				return k
			}
			return 0
		}
	}
	return 0
}

// scanString scans the interior of a JSON string (opening quote already consumed),
// invoking yield(text, offsets, done) for chunks up to chunkChars code points.
func (s *jsonScanner) scanString(chunkChars int, yield func(text string, offsets []int64, done bool) error) error {
	var runes []rune
	var offsets []int64
	total := 0

	for {
		if s.pos >= len(s.buf) {
			ok, err := s.fill()
			if err != nil {
				return err
			}
			if !ok {
				return &FormatError{Code: "unterminated_string", Offset: s.abs()}
			}
		}
		end := s.pos
		for end < len(s.buf) {
			b := s.buf[end]
			if b == '"' || b == '\\' || b < 0x20 {
				break
			}
			end++
		}
		if end > s.pos {
			run := s.buf[s.pos:end]
			tail := 0
			if end == len(s.buf) && !s.eof {
				tail = incompleteUTF8Tail(run)
			}
			if tail > 0 {
				run = run[:len(run)-tail]
			}
			if len(run) > 0 {
				origin := s.abs()
				for i := 0; i < len(run); {
					if run[i] < 0x80 {
						runes = append(runes, rune(run[i]))
						offsets = append(offsets, origin+int64(i))
						i++
						total++
						continue
					}
					r, sz := utf8.DecodeRune(run[i:])
					if r == utf8.RuneError && sz == 1 {
						return &FormatError{Code: "invalid_utf8", Offset: origin + int64(i)}
					}
					runes = append(runes, r)
					offsets = append(offsets, origin+int64(i))
					i += sz
					total++
				}
				s.pos += len(run)
			}
			if tail > 0 {
				ok, err := s.fill()
				if err != nil {
					return err
				}
				if !ok {
					return &FormatError{Code: "invalid_utf8", Offset: s.abs()}
				}
				continue
			}
		} else if s.buf[s.pos] == '"' {
			s.pos++
			offsets = append(offsets, s.abs()-1)
			return yield(string(runes), offsets, true)
		} else if s.buf[s.pos] == '\\' {
			r, escStart, err := s.readEscape()
			if err != nil {
				return err
			}
			runes = append(runes, r)
			offsets = append(offsets, escStart)
			total++
		} else {
			return &FormatError{Code: "control_character_in_string", Offset: s.abs()}
		}

		if total > jsonMaxStringChars {
			return &FormatError{Code: "string_too_long", Offset: s.abs()}
		}
		if err := s.checkRecordSize(); err != nil {
			return err
		}
		if len(runes) >= chunkChars {
			offsets = append(offsets, s.abs())
			if err := yield(string(runes), offsets, false); err != nil {
				return err
			}
			runes = runes[:0]
			offsets = offsets[:0]
		}
	}
}

func (s *jsonScanner) readKey() (string, int64, int64, error) {
	start := s.abs()
	s.pos++ // opening quote
	var keyText string
	err := s.scanString(jsonMaxKeyChars+1, func(piece string, _ []int64, done bool) error {
		keyText += piece
		if utf8.RuneCountInString(keyText) > jsonMaxKeyChars || !done {
			return &FormatError{Code: "key_too_long", Offset: start}
		}
		return nil
	})
	if err != nil {
		return "", 0, 0, err
	}
	return keyText, start, s.abs(), nil
}

// matchJSONNumber scans a complete RFC 8259 number at buf[pos:].
// Returns (endPos, valid).
func matchJSONNumber(buf []byte, pos int) (int, bool) {
	i := pos
	n := len(buf)
	if i < n && buf[i] == '-' {
		i++
	}
	if i >= n {
		return pos, false
	}
	if buf[i] == '0' {
		i++
	} else if buf[i] >= '1' && buf[i] <= '9' {
		i++
		for i < n && buf[i] >= '0' && buf[i] <= '9' {
			i++
		}
	} else {
		return pos, false
	}
	if i < n && buf[i] == '.' {
		j := i + 1
		if j < n && buf[j] >= '0' && buf[j] <= '9' {
			i = j + 1
			for i < n && buf[i] >= '0' && buf[i] <= '9' {
				i++
			}
		}
	}
	if i < n && (buf[i] == 'e' || buf[i] == 'E') {
		j := i + 1
		if j < n && (buf[j] == '+' || buf[j] == '-') {
			j++
		}
		if j < n && buf[j] >= '0' && buf[j] <= '9' {
			i = j + 1
			for i < n && buf[i] >= '0' && buf[i] <= '9' {
				i++
			}
		}
	}
	return i, true
}

func (s *jsonScanner) readNumber() (string, int64, int64, error) {
	start := s.abs()
	for {
		end, ok := matchJSONNumber(s.buf, s.pos)
		if !ok {
			if len(s.buf)-s.pos < 2 {
				filled, err := s.fill()
				if err != nil {
					return "", 0, 0, err
				}
				if filled {
					continue
				}
			}
			return "", 0, 0, &FormatError{Code: "bad_number", Offset: start}
		}
		// Keep up to 3 bytes of lookahead so '.d' or 'e+d' split across reads is not truncated.
		if len(s.buf)-end < 3 {
			filled, err := s.fill()
			if err != nil {
				return "", 0, 0, err
			}
			if filled {
				continue
			}
		}
		lexeme := string(s.buf[s.pos:end])
		if len(lexeme) > jsonMaxNumberBytes {
			return "", 0, 0, &FormatError{Code: "number_too_long", Offset: start}
		}
		s.pos = end
		return lexeme, start, s.abs(), nil
	}
}

func (s *jsonScanner) readLiteral(first byte) (string, int64, int64, error) {
	var word []byte
	switch first {
	case 't':
		word = []byte("true")
	case 'f':
		word = []byte("false")
	case 'n':
		word = []byte("null")
	}
	start := s.abs()
	ok, err := s.ensure(len(word))
	if err != nil {
		return "", 0, 0, err
	}
	if !ok || !bytes.Equal(s.buf[s.pos:s.pos+len(word)], word) {
		return "", 0, 0, &FormatError{Code: "bad_literal", Offset: start}
	}
	s.pos += len(word)
	return string(word), start, s.abs(), nil
}

func (s *jsonScanner) scan(ctx context.Context, yield func(jsonEvent) error) error {
	if ok, err := s.ensure(3); err != nil {
		return err
	} else if ok && bytes.Equal(s.buf[s.pos:s.pos+3], []byte{0xEF, 0xBB, 0xBF}) {
		s.pos += 3
	}

	var stack []*jsonFrame
	state := jsValue

	finishValue := func() {
		if len(stack) > 0 {
			state = jsAfter
		} else {
			state = jsTopEnd
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var c int
		var err error
		if s.jsonl && state == jsValue && len(stack) == 0 {
			c, err = s.skipWS(true)
			if err != nil {
				return err
			}
			if c == -1 {
				return nil
			}
			s.record++
			s.recordStart = s.abs()
		} else if s.jsonl && state == jsTopEnd {
			c, err = s.skipWS(false)
			if err != nil {
				return err
			}
			if c == -1 {
				return nil
			}
			if c != '\n' {
				return &FormatError{Code: "trailing_data", Offset: s.abs()}
			}
			s.pos++
			state = jsValue
			continue
		} else {
			c, err = s.skipWS(!s.jsonl)
			if err != nil {
				return err
			}
			if s.jsonl && c == '\n' {
				return &FormatError{Code: "record_incomplete", Offset: s.abs()}
			}
		}

		if err := s.checkRecordSize(); err != nil {
			return err
		}
		if c == -1 {
			if state == jsTopEnd {
				return nil
			}
			return &FormatError{Code: "unexpected_end", Offset: s.abs()}
		}
		if state == jsTopEnd {
			return &FormatError{Code: "trailing_data", Offset: s.abs()}
		}

		rec := s.record
		if rec < 0 {
			rec = 0
		}

		if state == jsColon {
			if c != ':' {
				return &FormatError{Code: "expected_colon", Offset: s.abs()}
			}
			s.pos++
			state = jsValue
			continue
		}

		if state == jsAfter {
			frame := stack[len(stack)-1]
			if c == ',' {
				s.pos++
				if frame.isObject {
					state = jsObjectKey
				} else {
					state = jsValue
				}
				continue
			}
			closer := int(']')
			if frame.isObject {
				closer = '}'
			}
			if c != closer {
				return &FormatError{Code: "expected_comma_or_close", Offset: s.abs()}
			}
		} else if state == jsObjectFirst || state == jsObjectKey {
			if c == '}' && state == jsObjectFirst {
				// handled by closing branch below
			} else if c == '"' {
				text, start, end, err := s.readKey()
				if err != nil {
					return err
				}
				frame := stack[len(stack)-1]
				seen := frame.keys[text]
				frame.keys[text] = seen + 1
				frame.keyBytes += end - start
				if len(frame.keys) > jsonMaxKeysPerObject || frame.keyBytes > jsonMaxKeyBytesPerObj {
					return &FormatError{Code: "too_many_keys", Offset: start}
				}
				if err := yield(jsonEvent{
					kind:       jsonKey,
					start:      start,
					end:        end,
					text:       text,
					occurrence: seen,
					record:     rec,
				}); err != nil {
					return err
				}
				state = jsColon
				continue
			} else {
				return &FormatError{Code: "expected_key", Offset: s.abs()}
			}
		}

		if (c == '}' || c == ']') && len(stack) > 0 {
			frame := stack[len(stack)-1]
			if (c == '}') != frame.isObject || (state != jsAfter && state != jsObjectFirst && state != jsArrayFirst) {
				return &FormatError{Code: "mismatched_close", Offset: s.abs()}
			}
			start := s.abs()
			s.pos++
			stack = stack[:len(stack)-1]
			kind := jsonEndArray
			if frame.isObject {
				kind = jsonEndObject
			}
			if err := yield(jsonEvent{kind: kind, start: start, end: s.abs(), record: rec}); err != nil {
				return err
			}
			finishValue()
			continue
		}

		if state != jsValue && state != jsArrayFirst {
			return &FormatError{Code: "unexpected_byte", Offset: s.abs()}
		}

		switch {
		case c == '{' || c == '[':
			if len(stack) >= jsonMaxDepth {
				return &FormatError{Code: "too_deep", Offset: s.abs()}
			}
			start := s.abs()
			s.pos++
			isObj := c == '{'
			kind := jsonStartArray
			if isObj {
				kind = jsonStartObject
			}
			if err := yield(jsonEvent{kind: kind, start: start, end: start + 1, record: rec}); err != nil {
				return err
			}
			frame := &jsonFrame{isObject: isObj}
			if isObj {
				frame.keys = make(map[string]int)
				state = jsObjectFirst
			} else {
				state = jsArrayFirst
			}
			stack = append(stack, frame)

		case c == '"':
			start := s.abs()
			s.pos++
			if err := yield(jsonEvent{kind: jsonStringBegin, start: start, end: start + 1, record: rec}); err != nil {
				return err
			}
			if err := s.scanString(jsonPiece, func(text string, offsets []int64, _ bool) error {
				return yield(jsonEvent{
					kind:    jsonStringChunk,
					start:   offsets[0],
					end:     offsets[len(offsets)-1],
					text:    text,
					offsets: offsets,
					record:  rec,
				})
			}); err != nil {
				return err
			}
			if err := yield(jsonEvent{kind: jsonStringEnd, start: start, end: s.abs(), record: rec}); err != nil {
				return err
			}
			finishValue()

		case c == '-' || (c >= '0' && c <= '9'):
			lexeme, start, end, err := s.readNumber()
			if err != nil {
				return err
			}
			if err := yield(jsonEvent{kind: jsonNumber, start: start, end: end, text: lexeme, record: rec}); err != nil {
				return err
			}
			finishValue()

		case c == 't' || c == 'f' || c == 'n':
			word, start, end, err := s.readLiteral(byte(c))
			if err != nil {
				return err
			}
			if err := yield(jsonEvent{kind: jsonLiteral, start: start, end: end, text: word, record: rec}); err != nil {
				return err
			}
			finishValue()

		default:
			return &FormatError{Code: "unexpected_byte", Offset: s.abs()}
		}
	}
}

// jsonStringContent encodes text as the escaped interior of a JSON string (no
// surrounding quotes), matching Python json.dumps(text, ensure_ascii=False)[1:-1].
func jsonStringContent(text string) ([]byte, error) {
	if !utf8.ValidString(text) {
		return nil, &FormatError{Code: "unencodable_text", Offset: 0}
	}
	const hex = "0123456789abcdef"
	var out bytes.Buffer
	out.Grow(len(text))
	for _, r := range text {
		switch r {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if r >= 0 && r < 0x20 {
				out.WriteString(`\u00`)
				out.WriteByte(hex[r>>4])
				out.WriteByte(hex[r&0x0F])
			} else {
				out.WriteRune(r)
			}
		}
	}
	return out.Bytes(), nil
}

func countDigits(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			n++
		}
	}
	return n
}

func jsonComplete(src io.ReadSeeker, jsonl bool) bool {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return false
	}
	sawAny := false
	err := newJSONScanner(src, jsonl).scan(context.Background(), func(jsonEvent) error {
		sawAny = true
		return nil
	})
	_, _ = src.Seek(0, io.SeekStart)
	return err == nil && sawAny
}

// JSONAdapter implements Adapter for JSON and JSONL matching python/plugins/format-json.
// Three parts are exposed: values (editable string values), keys (read-only),
// and numbers (read-only lexemes with >= 7 digits).
type JSONAdapter struct {
	JSONL bool
}

func (a *JSONAdapter) Format() string {
	if a.JSONL {
		return "jsonl"
	}
	return "json"
}

func (a *JSONAdapter) ContentType() string {
	if a.JSONL {
		return "application/x-ndjson"
	}
	return "application/json"
}

func (a *JSONAdapter) Editable(part string) bool { return part == "values" }
func (a *JSONAdapter) Removable(string) bool     { return false }

func (a *JSONAdapter) Enumerate(io.ReadSeeker) ([]PartInfo, error) {
	ct := a.ContentType()
	return []PartInfo{
		{ID: "values", ContentType: ct, Class: "text", State: "inspected"},
		{ID: "keys", ContentType: ct, Class: "text", State: "inspected"},
		{ID: "numbers", ContentType: ct, Class: "text", State: "inspected"},
	}, nil
}

func (a *JSONAdapter) Units(ctx context.Context, src io.ReadSeeker, yield func(Unit) error) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return &FormatError{Code: "io_error", Offset: 0}
	}
	stringsIdx, keysIdx, numbersIdx := 0, 0, 0
	var strRunes []rune
	var strOffs []int64
	var strEnd int64
	hasChunks := false

	return newJSONScanner(src, a.JSONL).scan(ctx, func(ev jsonEvent) error {
		switch ev.kind {
		case jsonStringBegin:
			stringsIdx++
			strRunes = strRunes[:0]
			strOffs = strOffs[:0]
			hasChunks = false
		case jsonStringChunk:
			chunkRunes := []rune(ev.text)
			if len(strRunes)+len(chunkRunes) > jsonPiece*jsonPieces {
				return &FormatError{Code: "string_too_long", Offset: ev.start}
			}
			strRunes = append(strRunes, chunkRunes...)
			if len(ev.offsets) > 1 {
				strOffs = append(strOffs, ev.offsets[:len(ev.offsets)-1]...)
			}
			strEnd = ev.offsets[len(ev.offsets)-1]
			hasChunks = true
		case jsonStringEnd:
			endOff := ev.start
			if hasChunks {
				endOff = strEnd
			}
			strOffs = append(strOffs, endOff)
			total := len(strRunes)
			if total == 0 {
				return yield(Unit{
					Part:    "values",
					Ordinal: stringsIdx * jsonPieces,
					Text:    "",
					Offsets: []int64{endOff, endOff},
				})
			}
			nPieces := (total + jsonPiece - 1) / jsonPiece
			for k := 0; k < nPieces; k++ {
				lo := k * jsonPiece
				hi := lo + jsonPiece
				if hi > total {
					hi = total
				}
				if err := yield(Unit{
					Part:    "values",
					Ordinal: stringsIdx*jsonPieces + k,
					Text:    string(strRunes[lo:hi]),
					Offsets: append([]int64(nil), strOffs[lo:hi+1]...),
				}); err != nil {
					return err
				}
			}
		case jsonKey:
			keysIdx++
			return yield(Unit{Part: "keys", Ordinal: keysIdx, Text: ev.text})
		case jsonNumber:
			if countDigits(ev.text) >= jsonMinNumberDigits {
				numbersIdx++
				return yield(Unit{Part: "numbers", Ordinal: numbersIdx, Text: ev.text})
			}
		}
		return nil
	})
}

func (a *JSONAdapter) Edits(unit Unit, ops []Op) ([]Edit, error) {
	edits := make([]Edit, 0, len(ops))
	for _, op := range ops {
		data, err := jsonStringContent(op.Replacement)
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

// OpenJSONAdapter opens a JSONAdapter for src (trying JSON first, then JSONL).
func OpenJSONAdapter(src io.ReadSeeker) (Adapter, error) {
	if jsonComplete(src, false) {
		return &JSONAdapter{JSONL: false}, nil
	}
	if jsonComplete(src, true) {
		return &JSONAdapter{JSONL: true}, nil
	}
	return nil, nil
}

// JSONDriver returns the pluggable FormatDriver for json and jsonl files.
func JSONDriver() FormatDriver {
	return &Kit{
		PluginID:      "tacet.json",
		PluginVersion: "0.1.0",
		FormatList:    []string{"json", "jsonl"},
		Open:          OpenJSONAdapter,
	}
}
