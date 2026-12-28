package nativefmt

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// MaxUnitChars is the protocol upper bound on a single text unit (1 MiB code points).
	MaxUnitChars = 1 << 20
	// MaxPlanBytes bounds a serialized JSONL operation plan resource.
	MaxPlanBytes = 64 << 20
	// MaxOperations bounds the number of operations in one plan.
	MaxOperations = 400_000
	// MaxReplacementRunes bounds a single replacement string.
	MaxReplacementRunes = 1024
)

var (
	// ErrFormatUnsupported indicates the source did not match the driver's format.
	ErrFormatUnsupported = errors.New("FORMAT_UNSUPPORTED")
	// ErrInputCorrupt indicates the input violated format syntax, encoding, or size bounds.
	ErrInputCorrupt = errors.New("INPUT_CORRUPT")
	// ErrResourceLimit indicates an input unit or plan exceeded protocol bounds.
	ErrResourceLimit = errors.New("RESOURCE_LIMIT")
	// ErrProtocolInvalid indicates a malformed plan or invalid operation request.
	ErrProtocolInvalid = errors.New("PROTOCOL_INVALID")
)

var upperCodeRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// FormatError carries a stable machine code and absolute byte offset, never
// document content (INV-07).
type FormatError struct {
	Code   string
	Offset int64
}

func (e *FormatError) Error() string {
	return fmt.Sprintf("%s at byte %d", e.Code, e.Offset)
}

// Op is one operation from a JSONL redaction plan (format.schema.json#/$defs/PlanLine).
type Op struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"` // "text" | "part"
	Part        string `json:"part"`
	Ordinal     int    `json:"ordinal,omitempty"`
	Start       int    `json:"start,omitempty"`
	End         int    `json:"end,omitempty"`
	Replacement string `json:"replacement,omitempty"`
}

// ParsePlan reads and strictly validates a JSONL operation plan matching
// python/sdk/src/tacet_plugin_sdk/plan.py.
func ParsePlan(r io.Reader) ([]Op, error) {
	lr := io.LimitReader(r, MaxPlanBytes+1)
	data, err := io.ReadAll(lr)
	if err != nil {
		return nil, ErrProtocolInvalid
	}
	if len(data) > MaxPlanBytes {
		return nil, ErrResourceLimit
	}
	if len(data) == 0 {
		return nil, nil
	}
	if !utf8.Valid(data) {
		return nil, ErrProtocolInvalid
	}

	var ops []Op
	seen := make(map[string]struct{})
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 64*1024), MaxPlanBytes)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		if len(ops) >= MaxOperations {
			return nil, ErrResourceLimit
		}
		op, err := parsePlanLine(line)
		if err != nil {
			return nil, ErrProtocolInvalid
		}
		if _, dup := seen[op.ID]; dup {
			return nil, ErrProtocolInvalid
		}
		seen[op.ID] = struct{}{}
		ops = append(ops, op)
	}
	if scanner.Err() != nil {
		return nil, ErrProtocolInvalid
	}
	return ops, nil
}

func parsePlanLine(line string) (Op, error) {
	dec := json.NewDecoder(strings.NewReader(line))
	dec.DisallowUnknownFields()
	var raw struct {
		Kind        string  `json:"kind"`
		ID          string  `json:"id"`
		Part        string  `json:"part"`
		Ordinal     *int    `json:"ordinal"`
		Start       *int    `json:"start"`
		End         *int    `json:"end"`
		Replacement *string `json:"replacement"`
	}
	if err := dec.Decode(&raw); err != nil {
		return Op{}, ErrProtocolInvalid
	}
	// Reject trailing tokens on the same line.
	if dec.More() || dec.Decode(&struct{}{}) != io.EOF {
		return Op{}, ErrProtocolInvalid
	}
	if raw.ID == "" || len(raw.ID) > 128 || raw.Part == "" || len(raw.Part) > 1024 {
		return Op{}, ErrProtocolInvalid
	}
	switch raw.Kind {
	case "text":
		if raw.Ordinal == nil || raw.Start == nil || raw.End == nil || raw.Replacement == nil {
			return Op{}, ErrProtocolInvalid
		}
		if *raw.Ordinal < 1 || *raw.Start < 0 || *raw.End <= *raw.Start || *raw.End > MaxUnitChars {
			return Op{}, ErrProtocolInvalid
		}
		if utf8.RuneCountInString(*raw.Replacement) > MaxReplacementRunes {
			return Op{}, ErrProtocolInvalid
		}
		return Op{
			ID:          raw.ID,
			Kind:        "text",
			Part:        raw.Part,
			Ordinal:     *raw.Ordinal,
			Start:       *raw.Start,
			End:         *raw.End,
			Replacement: *raw.Replacement,
		}, nil
	case "part":
		if raw.Ordinal != nil || raw.Start != nil || raw.End != nil || raw.Replacement != nil {
			return Op{}, ErrProtocolInvalid
		}
		return Op{
			ID:   raw.ID,
			Kind: "part",
			Part: raw.Part,
		}, nil
	default:
		return Op{}, ErrProtocolInvalid
	}
}

// Edit represents one byte-span replacement [Start, End) -> Replacement.
type Edit struct {
	Start       int64
	End         int64
	Replacement []byte
}

// Rewrite copies src to dst replacing exactly the sorted, non-overlapping byte
// spans in edits. Returns total source bytes read.
func Rewrite(src io.Reader, dst io.Writer, edits []Edit) (int64, error) {
	const block = 1 << 20
	buf := make([]byte, block)
	var pos int64
	advance := func(target int64, write bool) error {
		for pos < target {
			want := target - pos
			if want > int64(len(buf)) {
				want = int64(len(buf))
			}
			n, err := io.ReadFull(src, buf[:want])
			if n > 0 {
				if write {
					if _, werr := dst.Write(buf[:n]); werr != nil {
						return werr
					}
				}
				pos += int64(n)
			}
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					return &FormatError{Code: "edit_beyond_source", Offset: target}
				}
				return err
			}
		}
		return nil
	}

	for _, e := range edits {
		if e.Start < pos || e.End < e.Start {
			return pos, &FormatError{Code: "overlapping_edits", Offset: e.Start}
		}
		if err := advance(e.Start, true); err != nil {
			return pos, err
		}
		if err := advance(e.End, false); err != nil {
			return pos, err
		}
		if len(e.Replacement) > 0 {
			if _, err := dst.Write(e.Replacement); err != nil {
				return pos, err
			}
		}
	}
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return pos, werr
			}
			pos += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return pos, nil
			}
			return pos, err
		}
	}
}

// OpVerdict is the validation judgment for one planned operation.
type OpVerdict struct {
	Executed bool
	Residual bool
}

// Judge computes the per-operation validation verdict on one text unit,
// matching python/sdk/src/tacet_plugin_sdk/textjudge.py exactly on Unicode
// code points.
func Judge(before, after string, ops []Op) map[string]OpVerdict {
	ordered := make([]Op, len(ops))
	copy(ordered, ops)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Start < ordered[j].Start })

	unaccounted := make(map[string]OpVerdict, len(ops))
	for _, op := range ops {
		unaccounted[op.ID] = OpVerdict{Executed: false, Residual: false}
	}

	br := []rune(before)
	ar := []rune(after)
	verdict := make(map[string]OpVerdict, len(ops))
	ic, cc := 0, 0

	startsWith := func(slice []rune, at int, prefix []rune) bool {
		if at < 0 || at+len(prefix) > len(slice) {
			return false
		}
		for i, r := range prefix {
			if slice[at+i] != r {
				return false
			}
		}
		return true
	}
	fits := func(at int, nxt []rune, final bool) bool {
		if !startsWith(ar, at, nxt) {
			return false
		}
		return !final || len(ar) == at+len(nxt)
	}

	for index, op := range ordered {
		if op.Start < ic || op.End < op.Start || op.End > len(br) {
			return unaccounted
		}
		kept := br[ic:op.Start]
		original := br[op.Start:op.End]
		if !startsWith(ar, cc, kept) {
			return unaccounted
		}
		cc += len(kept)
		ic = op.End
		final := index+1 == len(ordered)
		nxtEnd := len(br)
		if !final {
			nxtEnd = ordered[index+1].Start
		}
		nxt := br[op.End:nxtEnd]
		repl := []rune(op.Replacement)

		// Check if a leading fragment of original remains before replacement.
		lead := 0
		if len(repl) > 0 && !startsWith(ar, cc, repl) {
			for k := len(original) - 1; k > 0; k-- {
				if startsWith(ar, cc, original[:k]) && startsWith(ar, cc+k, repl) {
					lead = k
					break
				}
			}
		}
		residual := false
		if lead > 0 {
			cc += lead + len(repl)
			residual = true
		} else if len(repl) > 0 && startsWith(ar, cc, repl) {
			cc += len(repl)
			residual = false
		} else if len(original) > 0 && startsWith(ar, cc, original) {
			verdict[op.ID] = OpVerdict{Executed: false, Residual: true}
			cc += len(original)
			continue
		} else if len(repl) == 0 {
			residual = false
		} else {
			return unaccounted
		}

		// Check if a trailing fragment of original remains after replacement.
		if !fits(cc, nxt, final) {
			matched := false
			for k := len(original) - 1; k > 0; k-- {
				if startsWith(ar, cc, original[len(original)-k:]) && fits(cc+k, nxt, final) {
					cc += k
					residual = true
					matched = true
					break
				}
			}
			if !matched {
				return unaccounted
			}
		}
		verdict[op.ID] = OpVerdict{Executed: !residual, Residual: residual}
	}

	if !startsWith(ar, cc, br[ic:]) || len(ar)-cc != len(br)-ic {
		return unaccounted
	}
	return verdict
}

// ApplyOps applies non-overlapping text operations to text right-to-left on
// Unicode code points.
func ApplyOps(text string, ops []Op) string {
	r := []rune(text)
	ordered := make([]Op, len(ops))
	copy(ordered, ops)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Start > ordered[j].Start })
	for _, op := range ordered {
		repl := []rune(op.Replacement)
		out := make([]rune, 0, len(r)-(op.End-op.Start)+len(repl))
		out = append(out, r[:op.Start]...)
		out = append(out, repl...)
		out = append(out, r[op.End:]...)
		r = out
	}
	return string(r)
}

// --- Protocol item types (matching protocol/schema/v1/format.schema.json) ---

// ProbeResult matches format.schema.json#/$defs/ProbeResult.
type ProbeResult struct {
	Kind       string `json:"kind"`
	Format     string `json:"format"`
	Encryption string `json:"encryption"`
	Pages      int    `json:"pages"`
	Images     int    `json:"images"`
	Embedded   int    `json:"embedded"`
	Bytes      int64  `json:"bytes"`
}

// SourceMap matches format.schema.json#/$defs/TextUnit.properties.source_map.
type SourceMap struct {
	Kind    string `json:"kind"`
	Part    string `json:"part"`
	Ordinal int    `json:"ordinal"`
}

// ExtractItem is one item emitted by Extract (TextUnit | PartState | ExtractComplete).
type ExtractItem struct {
	Kind       string     `json:"kind"`
	UnitID     string     `json:"unit_id,omitempty"`
	Part       string     `json:"part,omitempty"`
	Ordinal    int        `json:"ordinal,omitempty"`
	Text       string     `json:"text,omitempty"`
	Visibility string     `json:"visibility,omitempty"`
	SourceMap  *SourceMap `json:"source_map,omitempty"`
	Class      string     `json:"class,omitempty"`
	State      string     `json:"state,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	Complete   bool       `json:"complete,omitempty"`
	Units      *int       `json:"units,omitempty"`
	Parts      *int       `json:"parts,omitempty"`
}

// WriteItem is one item emitted by Write (OpResult | PartFate | WriteComplete).
type WriteItem struct {
	Kind         string `json:"kind"`
	Op           string `json:"op,omitempty"`
	Status       string `json:"status,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Part         string `json:"part,omitempty"`
	Fate         string `json:"fate,omitempty"`
	ExpectedType string `json:"expected_type,omitempty"`
	Complete     bool   `json:"complete,omitempty"`
	Operations   *int   `json:"operations,omitempty"`
	Parts        *int   `json:"parts,omitempty"`
	Bytes        *int64 `json:"bytes,omitempty"`
}

// ValidateItem is one item emitted by Validate.
type ValidateItem struct {
	Kind        string    `json:"kind"`
	Part        string    `json:"part,omitempty"`
	ContentType string    `json:"content_type,omitempty"`
	Source      string    `json:"source,omitempty"`
	References  *[]string `json:"references,omitempty"`
	Op          string    `json:"op,omitempty"`
	Executed    *bool     `json:"executed,omitempty"`
	Residual    *bool     `json:"residual,omitempty"`
	Unit        string    `json:"unit,omitempty"`
	Scope       string    `json:"scope,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	Complete    bool      `json:"complete,omitempty"`
	InputParts  *int      `json:"input_parts,omitempty"`
	OutputParts *int      `json:"output_parts,omitempty"`
	Operations  *int      `json:"operations,omitempty"`
	Reopened    *bool     `json:"reopened,omitempty"`
}

// PartInfo describes one part of a document.
type PartInfo struct {
	ID          string
	ContentType string
	Class       string // "text" | "other" | "unknown"
	State       string // "inspected" | "not_inspected" | "unsupported" | "failed"
}

// Unit is one extractable/editable unit of text produced by an Adapter.
type Unit struct {
	Part    string
	Ordinal int
	Text    string
	Offsets []int64 // byte offset of every code point plus trailing end offset
	Ref     any     // adapter-specific metadata (e.g. csvCell)
}

// Adapter is the per-format core implemented by text, CSV, and JSON/JSONL,
// mirroring python/sdk/src/tacet_plugin_sdk/unitkit.py.
type Adapter interface {
	Format() string
	ContentType() string
	Enumerate(src io.ReadSeeker) ([]PartInfo, error)
	Editable(part string) bool
	Removable(part string) bool
	Units(ctx context.Context, src io.ReadSeeker, yield func(Unit) error) error
	Edits(unit Unit, ops []Op) ([]Edit, error)
}

// Opener inspects a source stream and returns an Adapter if it matches, or nil.
type Opener func(src io.ReadSeeker) (Adapter, error)

// FormatDriver is the pluggable interface implemented by native format engines
// (and usable by Wave 2 composition in internal/app without breaking AR-01).
type FormatDriver interface {
	ID() string
	Version() string
	Formats() []string
	Probe(ctx context.Context, src io.ReadSeeker) (ProbeResult, error)
	Extract(ctx context.Context, src io.ReadSeeker, emit func(ExtractItem) error) error
	Write(ctx context.Context, src io.ReadSeeker, ops []Op, dst io.Writer, emit func(WriteItem) error) error
	Validate(ctx context.Context, src io.ReadSeeker, cand io.ReadSeeker, ops []Op, emit func(ValidateItem) error) error
}

// Kit turns any unit-based Adapter/Opener into a complete FormatDriver with
// uniform strict accounting for Probe, Extract, Write, and Validate.
type Kit struct {
	PluginID      string
	PluginVersion string
	FormatList    []string
	Open          Opener
	// MaxUnitCharsOverride optionally overrides MaxUnitChars for testing.
	MaxUnitCharsOverride int
}

func (k *Kit) ID() string        { return k.PluginID }
func (k *Kit) Version() string   { return k.PluginVersion }
func (k *Kit) Formats() []string { return append([]string(nil), k.FormatList...) }

func (k *Kit) maxUnitChars() int {
	if k.MaxUnitCharsOverride > 0 {
		return k.MaxUnitCharsOverride
	}
	return MaxUnitChars
}

func seekSize(src io.ReadSeeker) (int64, error) {
	n, err := src.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	return n, nil
}

func (k *Kit) needAdapter(src io.ReadSeeker) (Adapter, error) {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return nil, ErrInputCorrupt
	}
	a, err := k.Open(src)
	if _, serr := src.Seek(0, io.SeekStart); serr != nil && err == nil {
		return nil, ErrInputCorrupt
	}
	if err != nil {
		return nil, mapFormatErr(err)
	}
	if a == nil {
		return nil, ErrFormatUnsupported
	}
	return a, nil
}

func mapFormatErr(err error) error {
	var fe *FormatError
	if errors.As(err, &fe) {
		return ErrInputCorrupt
	}
	return err
}

// Probe implements format.probe with bounded size inspection.
func (k *Kit) Probe(ctx context.Context, src io.ReadSeeker) (ProbeResult, error) {
	if err := ctx.Err(); err != nil {
		return ProbeResult{}, err
	}
	size, err := seekSize(src)
	if err != nil {
		return ProbeResult{}, ErrInputCorrupt
	}
	a, err := k.Open(src)
	_, _ = src.Seek(0, io.SeekStart)
	if err != nil || a == nil {
		return ProbeResult{
			Kind:       "probe_result",
			Format:     "unknown",
			Encryption: "none",
			Bytes:      size,
		}, nil
	}
	return ProbeResult{
		Kind:       "probe_result",
		Format:     a.Format(),
		Encryption: "none",
		Bytes:      size,
	}, nil
}

// Extract implements format.extract matching unitkit.py.
func (k *Kit) Extract(ctx context.Context, src io.ReadSeeker, emit func(ExtractItem) error) error {
	a, err := k.needAdapter(src)
	if err != nil {
		return err
	}
	return extractWithAdapter(ctx, a, src, k.maxUnitChars(), emit)
}

func extractWithAdapter(ctx context.Context, a Adapter, src io.ReadSeeker, maxChars int, emit func(ExtractItem) error) error {
	n := 0
	err := a.Units(ctx, src, func(u Unit) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if u.Text == "" {
			return nil
		}
		if utf8.RuneCountInString(u.Text) > maxChars {
			return ErrResourceLimit
		}
		n++
		return emit(ExtractItem{
			Kind:       "text_unit",
			UnitID:     "u" + strconv.Itoa(n),
			Part:       u.Part,
			Ordinal:    u.Ordinal,
			Text:       u.Text,
			Visibility: "visible",
			SourceMap:  &SourceMap{Kind: "paragraph_ordinal", Part: u.Part, Ordinal: u.Ordinal},
		})
	})
	if err != nil {
		return mapFormatErr(err)
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return ErrInputCorrupt
	}
	parts, err := a.Enumerate(src)
	_, _ = src.Seek(0, io.SeekStart)
	if err != nil {
		return mapFormatErr(err)
	}
	for _, p := range parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		it := ExtractItem{
			Kind:  "part_state",
			Part:  p.ID,
			Class: p.Class,
			State: p.State,
		}
		if p.State != "inspected" {
			it.Reason = "PART_NOT_INSPECTED"
		}
		if err := emit(it); err != nil {
			return err
		}
	}
	unitCount := n
	partCount := len(parts)
	return emit(ExtractItem{
		Kind:     "extract_complete",
		Complete: true,
		Units:    &unitCount,
		Parts:    &partCount,
	})
}

type unitKey struct {
	part    string
	ordinal int
}

type opOutcome struct {
	status string
	reason string
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// Write implements format.write matching unitkit.py.
func (k *Kit) Write(ctx context.Context, src io.ReadSeeker, ops []Op, dst io.Writer, emit func(WriteItem) error) error {
	a, err := k.needAdapter(src)
	if err != nil {
		return err
	}
	return WriteWithAdapter(ctx, a, src, ops, dst, emit)
}

// WriteWithAdapter executes Write using an explicit Adapter (useful when testing
// specific encodings like cp1252 directly).
func WriteWithAdapter(ctx context.Context, a Adapter, src io.ReadSeeker, ops []Op, dst io.Writer, emit func(WriteItem) error) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return ErrInputCorrupt
	}
	parts, err := a.Enumerate(src)
	_, _ = src.Seek(0, io.SeekStart)
	if err != nil {
		return mapFormatErr(err)
	}
	partNames := make(map[string]bool, len(parts))
	for _, p := range parts {
		partNames[p.ID] = true
	}

	results := make(map[string]opOutcome, len(ops))
	byUnit := make(map[unitKey][]Op)
	removals := make(map[string][]string)

	for _, op := range ops {
		if op.Kind == "part" {
			if a.Removable(op.Part) && partNames[op.Part] {
				removals[op.Part] = append(removals[op.Part], op.ID)
			} else if partNames[op.Part] {
				results[op.ID] = opOutcome{"not_executed", "PART_OPERATION_UNSUPPORTED"}
			} else {
				results[op.ID] = opOutcome{"not_executed", "PART_UNKNOWN"}
			}
		} else if !partNames[op.Part] {
			results[op.ID] = opOutcome{"not_executed", "PART_NOT_TEXT"}
		} else if !a.Editable(op.Part) {
			results[op.ID] = opOutcome{"not_executed", "PART_OPERATION_UNSUPPORTED"}
		} else {
			uk := unitKey{op.Part, op.Ordinal}
			byUnit[uk] = append(byUnit[uk], op)
		}
	}

	var edits []Edit
	touched := make(map[string]bool)

	err = a.Units(ctx, src, func(u Unit) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		here := byUnit[unitKey{u.Part, u.Ordinal}]
		if len(here) == 0 {
			return nil
		}
		sort.Slice(here, func(i, j int) bool {
			if here[i].Start != here[j].Start {
				return here[i].Start < here[j].Start
			}
			return here[i].End < here[j].End
		})
		runeLen := utf8.RuneCountInString(u.Text)
		var good []Op
		last := 0
		for _, op := range here {
			if op.Start < 0 || op.Start >= op.End || op.End > runeLen || op.Start < last {
				results[op.ID] = opOutcome{"not_executed", "RANGE_INVALID"}
				continue
			}
			good = append(good, op)
			last = op.End
		}
		if len(good) == 0 {
			return nil
		}
		unitEdits, eerr := a.Edits(u, good)
		if eerr != nil {
			code := "EDIT_FAILED"
			var fe *FormatError
			if errors.As(eerr, &fe) {
				up := strings.ToUpper(fe.Code)
				if upperCodeRe.MatchString(up) {
					code = up
				}
			}
			for _, op := range good {
				results[op.ID] = opOutcome{"not_executed", code}
			}
			return nil
		}
		edits = append(edits, unitEdits...)
		touched[u.Part] = true
		for _, op := range good {
			results[op.ID] = opOutcome{"executed", ""}
		}
		return nil
	})
	if err != nil {
		return mapFormatErr(err)
	}

	for _, ids := range removals {
		for _, id := range ids {
			results[id] = opOutcome{"executed", ""}
		}
	}

	cw := &countingWriter{w: dst}
	var failure string
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return ErrInputCorrupt
	}
	if len(removals) > 0 {
		failure = "PART_REMOVAL_UNSUPPORTED"
	} else if _, rerr := Rewrite(src, cw, edits); rerr != nil {
		var fe *FormatError
		if errors.As(rerr, &fe) {
			up := strings.ToUpper(fe.Code)
			if upperCodeRe.MatchString(up) {
				failure = up
			} else {
				failure = "REWRITE_FAILED"
			}
		} else {
			return rerr
		}
	}

	if failure != "" {
		if len(failure) > 64 {
			failure = failure[:64]
		}
		for _, op := range ops {
			results[op.ID] = opOutcome{"not_executed", failure}
		}
		touched = nil
		removals = nil
	}

	for _, op := range ops {
		res, ok := results[op.ID]
		if !ok {
			res = opOutcome{"not_executed", "UNIT_NOT_FOUND"}
		}
		it := WriteItem{
			Kind:   "op_result",
			Op:     op.ID,
			Status: res.status,
			Reason: res.reason,
		}
		if err := emit(it); err != nil {
			return err
		}
	}

	for _, p := range parts {
		fate := "kept"
		if len(removals[p.ID]) > 0 {
			fate = "removed"
		} else if touched[p.ID] {
			fate = "redacted"
		}
		if err := emit(WriteItem{Kind: "part_fate", Part: p.ID, Fate: fate}); err != nil {
			return err
		}
	}

	opCount := len(ops)
	partCount := len(parts)
	outBytes := cw.n
	if outBytes < 1 {
		outBytes = 1
	}
	return emit(WriteItem{
		Kind:       "write_complete",
		Complete:   true,
		Operations: &opCount,
		Parts:      &partCount,
		Bytes:      &outBytes,
	})
}

// Validate implements format.validate matching unitkit.py.
func (k *Kit) Validate(ctx context.Context, src io.ReadSeeker, cand io.ReadSeeker, ops []Op, emit func(ValidateItem) error) error {
	a, err := k.needAdapter(src)
	if err != nil {
		return err
	}
	return ValidateWithAdapter(ctx, a, src, k.Open, cand, ops, emit)
}

// ValidateWithAdapter executes Validate using an explicit Adapter for input and
// opener for independently reopening the candidate.
func ValidateWithAdapter(ctx context.Context, a Adapter, src io.ReadSeeker, open Opener, cand io.ReadSeeker, ops []Op, emit func(ValidateItem) error) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return ErrInputCorrupt
	}
	inParts, err := a.Enumerate(src)
	_, _ = src.Seek(0, io.SeekStart)
	if err != nil {
		return mapFormatErr(err)
	}
	inNames := make(map[string]bool, len(inParts))
	for _, p := range inParts {
		inNames[p.ID] = true
		if err := emit(ValidateItem{Kind: "input_part", Part: p.ID, ContentType: p.ContentType}); err != nil {
			return err
		}
	}

	wanted := make(map[unitKey]bool)
	for _, op := range ops {
		if op.Kind == "text" {
			wanted[unitKey{op.Part, op.Ordinal}] = true
		}
	}

	before := make(map[unitKey]string)
	err = a.Units(ctx, src, func(u Unit) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		uk := unitKey{u.Part, u.Ordinal}
		if wanted[uk] {
			before[uk] = u.Text
		}
		return nil
	})
	if err != nil {
		return mapFormatErr(err)
	}

	after := make(map[unitKey]string)
	reopened := true
	var outParts []PartInfo
	if _, serr := cand.Seek(0, io.SeekStart); serr != nil {
		reopened = false
	} else {
		reopen, oerr := open(cand)
		if oerr != nil || reopen == nil || reopen.Format() != a.Format() {
			reopened = false
		} else {
			_, _ = cand.Seek(0, io.SeekStart)
			outParts, oerr = reopen.Enumerate(cand)
			if oerr != nil {
				reopened = false
			} else {
				_, _ = cand.Seek(0, io.SeekStart)
				uerr := reopen.Units(ctx, cand, func(u Unit) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					uk := unitKey{u.Part, u.Ordinal}
					if wanted[uk] {
						after[uk] = u.Text
					}
					return nil
				})
				if uerr != nil {
					if errors.Is(uerr, context.Canceled) || errors.Is(uerr, context.DeadlineExceeded) {
						return uerr
					}
					reopened = false
				}
			}
		}
	}

	if !reopened {
		inCount := len(inParts)
		zero := 0
		f := false
		return emit(ValidateItem{
			Kind:        "validate_complete",
			Complete:    true,
			InputParts:  &inCount,
			OutputParts: &zero,
			Operations:  &zero,
			Reopened:    &f,
		})
	}

	present := make(map[string]bool, len(outParts))
	for _, p := range outParts {
		present[p.ID] = true
		emptyRefs := []string{}
		it := ValidateItem{
			Kind:        "output_part",
			Part:        p.ID,
			ContentType: p.ContentType,
			References:  &emptyRefs,
		}
		if inNames[p.ID] {
			it.Source = p.ID
		}
		if err := emit(it); err != nil {
			return err
		}
	}

	groups := make(map[unitKey][]Op)
	verdicts := make(map[string]OpVerdict, len(ops))
	for _, op := range ops {
		if op.Kind == "part" {
			gone := inNames[op.Part] && a.Removable(op.Part) && !present[op.Part]
			res := present[op.Part] && a.Removable(op.Part)
			verdicts[op.ID] = OpVerdict{Executed: gone, Residual: res}
			continue
		}
		uk := unitKey{op.Part, op.Ordinal}
		_, hasBefore := before[uk]
		_, hasAfter := after[uk]
		if hasBefore && hasAfter {
			groups[uk] = append(groups[uk], op)
		} else {
			verdicts[op.ID] = OpVerdict{Executed: false, Residual: false}
		}
	}
	for uk, group := range groups {
		for id, v := range Judge(before[uk], after[uk], group) {
			verdicts[id] = v
		}
	}

	for _, op := range ops {
		v := verdicts[op.ID]
		execVal := v.Executed
		resVal := v.Residual
		unitRef := op.Part
		if op.Kind == "text" {
			unitRef = op.Part + "#" + strconv.Itoa(op.Ordinal)
		}
		if err := emit(ValidateItem{
			Kind:     "op_check",
			Op:       op.ID,
			Executed: &execVal,
			Residual: &resVal,
			Unit:     unitRef,
		}); err != nil {
			return err
		}
	}

	inCount := len(inParts)
	outCount := len(outParts)
	opCount := len(ops)
	tr := true
	return emit(ValidateItem{
		Kind:        "validate_complete",
		Complete:    true,
		InputParts:  &inCount,
		OutputParts: &outCount,
		Operations:  &opCount,
		Reopened:    &tr,
	})
}

// Registry maps normalized format names (e.g. "txt", "md", "log", "csv",
// "json", "jsonl") to pluggable FormatDriver implementations.
type Registry struct {
	mu      sync.RWMutex
	drivers map[string]FormatDriver
}

// NewRegistry creates an empty driver registry.
func NewRegistry() *Registry {
	return &Registry{drivers: make(map[string]FormatDriver)}
}

// Register binds a FormatDriver for each of its declared Formats.
func (r *Registry) Register(d FormatDriver) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range d.Formats() {
		r.drivers[strings.ToLower(f)] = d
	}
}

// ForFormat returns the FormatDriver registered for format, if any.
func (r *Registry) ForFormat(format string) (FormatDriver, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.drivers[strings.ToLower(format)]
	return d, ok
}

var defaultReg = func() *Registry {
	r := NewRegistry()
	r.Register(TextDriver())
	r.Register(CSVDriver())
	r.Register(JSONDriver())
	return r
}()

// DefaultRegistry returns the built-in registry covering txt, md, log, csv,
// json, and jsonl.
func DefaultRegistry() *Registry { return defaultReg }

// ForFormat looks up a built-in native driver by format name.
func ForFormat(format string) (FormatDriver, bool) { return defaultReg.ForFormat(format) }
