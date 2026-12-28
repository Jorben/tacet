package nativefmt

import (
	"bytes"
	"context"
	"io"
	"strings"
)

const (
	csvMaxCellBytes      = 8 << 20
	csvMaxCellsPerRecord = 65536
	csvMaxRecordBytes    = 64 << 20
	csvReadSize          = 1 << 16
	csvHeadBytes         = 1 << 16
)

// CSVDialect identifies delimiter and encoding for a CSV/TSV file.
type CSVDialect struct {
	Delimiter byte
	Encoding  string
}

func (d CSVDialect) validate() error {
	if _, ok := csvEncodings[d.Encoding]; !ok {
		return &FormatError{Code: "unsupported_encoding", Offset: 0}
	}
	if d.Delimiter < 0x09 || d.Delimiter > 0x7E || d.Delimiter == '"' || d.Delimiter == '\r' || d.Delimiter == '\n' {
		return &FormatError{Code: "bad_delimiter", Offset: 0}
	}
	return nil
}

type csvCell struct {
	record int
	column int
	start  int64
	end    int64
	text   string
	quoted bool
}

func scanCSV(ctx context.Context, src io.Reader, dialect CSVDialect, onCell func(csvCell) error) error {
	if err := dialect.validate(); err != nil {
		return err
	}
	spec := csvEncodings[dialect.Encoding]
	delim := dialect.Delimiter

	var buf []byte
	pos := 0
	var base int64
	eof := false

	fill := func(minimum int) (bool, error) {
		if eof {
			return false, nil
		}
		want := csvReadSize
		if minimum > want {
			want = minimum
		}
		// Compact unread bytes to front of buffer.
		if pos > 0 {
			rem := len(buf) - pos
			copy(buf[:rem], buf[pos:])
			buf = buf[:rem]
			base += int64(pos)
			pos = 0
		}
		chunk := make([]byte, want)
		n, err := src.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
		}
		if err != nil {
			if err == io.EOF {
				if n == 0 {
					eof = true
					return false, nil
				}
				return true, nil
			}
			return false, err
		}
		if n == 0 {
			eof = true
			return false, nil
		}
		return true, nil
	}

	need := func(n int) (bool, error) {
		for len(buf)-pos < n {
			ok, err := fill(0)
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}
		}
		return true, nil
	}

	if ok, err := need(3); err != nil {
		return err
	} else if ok && spec.canonical == "utf-8" && bytes.Equal(buf[pos:pos+3], []byte{0xEF, 0xBB, 0xBF}) {
		pos += 3
	}

	record := 0
	column := 0
	recordStart := base + int64(pos)
	atRecordStart := true

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if atRecordStart {
			if pos >= len(buf) {
				ok, err := fill(0)
				if err != nil {
					return err
				}
				if !ok {
					return nil
				}
			}
			recordStart = base + int64(pos)
			column = 0
			atRecordStart = false
		}
		if base+int64(pos)-recordStart > csvMaxRecordBytes {
			return &FormatError{Code: "record_too_large", Offset: base + int64(pos)}
		}
		if pos >= len(buf) {
			if _, err := fill(0); err != nil {
				return err
			}
		}

		start := base + int64(pos)
		var text string
		var isQuoted bool
		var rawLen int
		var nxt int

		if pos < len(buf) && buf[pos] == '"' {
			isQuoted = true
			// Scan quoted cell: opening quote at pos, "" is escaped quote.
			i := pos + 1
			closed := false
			for !closed {
				for i < len(buf) {
					if i-pos > csvMaxCellBytes+2 {
						return &FormatError{Code: "cell_too_large", Offset: start}
					}
					if buf[i] == '"' {
						if i+1 == len(buf) {
							// May be an escaped quote split across reads.
							rel := i - pos
							ok, err := fill(0)
							if err != nil {
								return err
							}
							i = pos + rel
							if ok {
								continue
							}
						}
						if i+1 < len(buf) && buf[i+1] == '"' {
							i += 2
							continue
						}
						// Closing quote at i.
						i++
						closed = true
						break
					}
					i++
				}
				if !closed {
					if len(buf)-pos > csvMaxCellBytes+2 {
						return &FormatError{Code: "cell_too_large", Offset: start}
					}
					rel := i - pos
					ok, err := fill(len(buf) - pos)
					if err != nil {
						return err
					}
					if !ok {
						return &FormatError{Code: "unterminated_quote", Offset: start}
					}
					i = pos + rel
				}
			}
			raw := buf[pos:i]
			rawLen = len(raw)
			if rawLen > csvMaxCellBytes+2 {
				return &FormatError{Code: "cell_too_large", Offset: start}
			}
			pos = i
			decoded, err := decodeStrictBytes(dialect.Encoding, raw[1:len(raw)-1], start+1)
			if err != nil {
				return err
			}
			text = strings.ReplaceAll(decoded, `""`, `"`)

			ok, err := need(1)
			if err != nil {
				return err
			}
			if !ok {
				nxt = -1
			} else {
				nxt = int(buf[pos])
			}
			if nxt != -1 && nxt != '\n' && nxt != '\r' && nxt != int(delim) {
				return &FormatError{Code: "text_after_quote", Offset: base + int64(pos)}
			}
		} else {
			isQuoted = false
			i := pos
			for {
				for i < len(buf) {
					b := buf[i]
					if b == '"' || b == '\r' || b == '\n' || b == delim {
						break
					}
					i++
					if i-pos > csvMaxCellBytes {
						return &FormatError{Code: "cell_too_large", Offset: start}
					}
				}
				if i < len(buf) {
					break
				}
				curLen := i - pos
				ok, err := fill(0)
				if err != nil {
					return err
				}
				pos = int(start - base)
				i = pos + curLen
				if !ok {
					break
				}
			}
			raw := buf[pos:i]
			rawLen = len(raw)
			if rawLen > csvMaxCellBytes {
				return &FormatError{Code: "cell_too_large", Offset: start}
			}
			pos = i
			if pos < len(buf) && buf[pos] == '"' {
				return &FormatError{Code: "bare_quote", Offset: base + int64(pos)}
			}
			decoded, err := decodeStrictBytes(dialect.Encoding, raw, start)
			if err != nil {
				return err
			}
			text = decoded
			if pos < len(buf) {
				nxt = int(buf[pos])
			} else {
				nxt = -1
			}
		}

		blankLine := !isQuoted && rawLen == 0 && column == 0 && (nxt == -1 || nxt == '\n' || nxt == '\r')
		if !blankLine {
			if err := onCell(csvCell{
				record: record,
				column: column,
				start:  start,
				end:    base + int64(pos),
				text:   text,
				quoted: isQuoted,
			}); err != nil {
				return err
			}
			column++
			if column > csvMaxCellsPerRecord {
				return &FormatError{Code: "too_many_cells", Offset: base + int64(pos)}
			}
		}

		if nxt == int(delim) {
			pos++
			continue
		}
		if nxt == '\r' {
			if _, err := need(2); err != nil {
				return err
			}
			if pos+1 < len(buf) && buf[pos+1] == '\n' {
				pos += 2
			} else {
				pos++
			}
		} else if nxt == '\n' {
			pos++
		}
		record++
		atRecordStart = true
	}
}

func isFormulaTrigger(r byte) bool {
	switch r {
	case '=', '+', '-', '@', '\t', '\r':
		return true
	}
	return false
}

// EncodeCSVCell encodes a cell value, quoting when required or forced.
func EncodeCSVCell(text string, dialect CSVDialect, forceQuotes bool) ([]byte, error) {
	needs := forceQuotes || strings.IndexByte(text, dialect.Delimiter) >= 0 || strings.ContainsAny(text, "\"\r\n")
	body := text
	if needs {
		body = strings.ReplaceAll(text, `"`, `""`)
	}
	data, err := encodeString(dialect.Encoding, body, 0)
	if err != nil {
		return nil, err
	}
	if !needs {
		return data, nil
	}
	out := make([]byte, len(data)+2)
	out[0] = '"'
	copy(out[1:], data)
	out[len(out)-1] = '"'
	return out, nil
}

// csvCellEdit builds the Edit replacing a single cell, applying the
// spreadsheet formula-injection guard matching python/plugins/format-csv.
func csvCellEdit(cell csvCell, newText string, dialect CSVDialect) (Edit, error) {
	if len(newText) > 0 && isFormulaTrigger(newText[0]) {
		if len(cell.text) == 0 || newText[0] != cell.text[0] {
			newText = "'" + newText
		}
	}
	encoded, err := EncodeCSVCell(newText, dialect, cell.quoted)
	if err != nil {
		return Edit{}, err
	}
	return Edit{Start: cell.start, End: cell.end, Replacement: encoded}, nil
}

var (
	csvDetectEncodings  = []string{"utf-8", "gb18030"}
	csvDetectDelimiters = []byte{',', ';', '\t', '|'}
)

// DetectCSVDialect detects delimiter and encoding matching format-csv/adapter.py.
func DetectCSVDialect(src io.ReadSeeker) (CSVDialect, bool) {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return CSVDialect{}, false
	}
	head := make([]byte, csvHeadBytes)
	n, _ := io.ReadFull(src, head)
	head = head[:n]
	_, _ = src.Seek(0, io.SeekStart)

	line := head
	if idx := bytes.IndexByte(head, '\n'); idx >= 0 {
		line = head[:idx]
	}

	bestDelim := csvDetectDelimiters[0]
	bestCount := -1
	for _, d := range csvDetectDelimiters {
		count := 0
		inside := false
		for _, b := range line {
			if b == '"' {
				inside = !inside
			} else if !inside && b == d {
				count++
			}
		}
		if count > bestCount {
			bestCount = count
			bestDelim = d
		}
	}

	for _, enc := range csvDetectEncodings {
		dialect := CSVDialect{Delimiter: bestDelim, Encoding: enc}
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return CSVDialect{}, false
		}
		cells := 0
		hasNul := false
		err := scanCSV(context.Background(), src, dialect, func(c csvCell) error {
			cells++
			if strings.IndexByte(c.text, 0) >= 0 {
				hasNul = true
				return &FormatError{Code: "binary", Offset: c.start}
			}
			return nil
		})
		_, _ = src.Seek(0, io.SeekStart)
		if err == nil && !hasNul && cells > 0 {
			return dialect, true
		}
	}
	return CSVDialect{}, false
}

// CSVAdapter implements Adapter for CSV/TSV matching python/plugins/format-csv.
type CSVAdapter struct {
	Dialect CSVDialect
}

func (a *CSVAdapter) Format() string         { return "csv" }
func (a *CSVAdapter) ContentType() string    { return "text/csv" }
func (a *CSVAdapter) Editable(p string) bool { return p == "content" }
func (a *CSVAdapter) Removable(string) bool  { return false }
func (a *CSVAdapter) Enumerate(io.ReadSeeker) ([]PartInfo, error) {
	return []PartInfo{{ID: "content", ContentType: "text/csv", Class: "text", State: "inspected"}}, nil
}

func (a *CSVAdapter) Units(ctx context.Context, src io.ReadSeeker, yield func(Unit) error) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return &FormatError{Code: "io_error", Offset: 0}
	}
	ordinal := 0
	return scanCSV(ctx, src, a.Dialect, func(c csvCell) error {
		ordinal++
		return yield(Unit{
			Part:    "content",
			Ordinal: ordinal,
			Text:    c.text,
			Ref:     c,
		})
	})
}

func (a *CSVAdapter) Edits(unit Unit, ops []Op) ([]Edit, error) {
	cell, ok := unit.Ref.(csvCell)
	if !ok {
		return nil, &FormatError{Code: "edit_failed", Offset: 0}
	}
	newText := ApplyOps(cell.text, ops)
	e, err := csvCellEdit(cell, newText, a.Dialect)
	if err != nil {
		return nil, err
	}
	return []Edit{e}, nil
}

// OpenCSVAdapter opens a CSVAdapter for src if it parses cleanly as CSV.
func OpenCSVAdapter(src io.ReadSeeker) (Adapter, error) {
	dialect, ok := DetectCSVDialect(src)
	if !ok {
		return nil, nil
	}
	return &CSVAdapter{Dialect: dialect}, nil
}

// CSVDriver returns the pluggable FormatDriver for csv files.
func CSVDriver() FormatDriver {
	return &Kit{
		PluginID:      "tacet.csv",
		PluginVersion: "0.1.0",
		FormatList:    []string{"csv"},
		Open:          OpenCSVAdapter,
	}
}
