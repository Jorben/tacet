package nativefmt

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jorben/tacet/internal/host"
	"github.com/jorben/tacet/internal/kernel"
	"github.com/jorben/tacet/internal/store"
)

const testPhone = "13812345678"

func opText(id string, ordinal, start, end int, repl string) Op {
	return Op{ID: id, Kind: "text", Part: "content", Ordinal: ordinal, Start: start, End: end, Replacement: repl}
}

func opJSON(id, part string, ordinal, start, end int, repl string) Op {
	return Op{ID: id, Kind: "text", Part: part, Ordinal: ordinal, Start: start, End: end, Replacement: repl}
}

func collectExtract(t *testing.T, d FormatDriver, raw []byte) []ExtractItem {
	t.Helper()
	var items []ExtractItem
	if err := d.Extract(context.Background(), bytes.NewReader(raw), func(it ExtractItem) error {
		items = append(items, it)
		return nil
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	return items
}

func runWrite(t *testing.T, d FormatDriver, raw []byte, ops []Op) ([]byte, []WriteItem) {
	t.Helper()
	var out bytes.Buffer
	var items []WriteItem
	if err := d.Write(context.Background(), bytes.NewReader(raw), ops, &out, func(it WriteItem) error {
		items = append(items, it)
		return nil
	}); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	return out.Bytes(), items
}

func opResults(items []WriteItem) map[string][2]string {
	m := map[string][2]string{}
	for _, it := range items {
		if it.Kind == "op_result" {
			m[it.Op] = [2]string{it.Status, it.Reason}
		}
	}
	return m
}

func runValidate(t *testing.T, d FormatDriver, raw, cand []byte, ops []Op) (map[string]OpVerdict, []ValidateItem) {
	t.Helper()
	var items []ValidateItem
	if err := d.Validate(context.Background(), bytes.NewReader(raw), bytes.NewReader(cand), ops, func(it ValidateItem) error {
		items = append(items, it)
		return nil
	}); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	checks := map[string]OpVerdict{}
	for _, it := range items {
		if it.Kind == "op_check" && it.Executed != nil && it.Residual != nil {
			checks[it.Op] = OpVerdict{Executed: *it.Executed, Residual: *it.Residual}
		}
	}
	return checks, items
}

func TestRegistryLookup(t *testing.T) {
	for _, fmtName := range []string{"txt", "md", "log", "csv", "json", "jsonl", "TXT", "JSON"} {
		d, ok := ForFormat(fmtName)
		if !ok || d == nil {
			t.Fatalf("expected driver for %q", fmtName)
		}
	}
	if _, ok := ForFormat("pdf"); ok {
		t.Fatal("pdf should not have a nativefmt driver")
	}
}

func TestTextEncodingDetectionAndProbe(t *testing.T) {
	gb, err := encodeString("gb18030", "你好，世界", 0)
	if err != nil {
		t.Fatal(err)
	}
	u16le, err := encodeString("utf-16-le", "你好", 0)
	if err != nil {
		t.Fatal(err)
	}
	u16be, err := encodeString("utf-16-be", "你好", 0)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		raw  []byte
		want string
	}{
		{"ascii", []byte("hello"), "utf-8"},
		{"utf-8", []byte("你好"), "utf-8"},
		{"bom", append([]byte{0xEF, 0xBB, 0xBF}, []byte("你好")...), "utf-8"},
		{"gb18030", gb, "gb18030"},
		{"utf-16-le", append([]byte{0xFF, 0xFE}, u16le...), "utf-16-le"},
		{"utf-16-be", append([]byte{0xFE, 0xFF}, u16be...), "utf-16-be"},
		{"nul binary", []byte("ab\x00cd"), ""},
		{"utf-32-le", []byte{0xFF, 0xFE, 0x00, 0x00, 'a', 0, 0, 0}, ""},
		{"utf-32-be", []byte{0x00, 0x00, 0xFE, 0xFF, 0, 0, 0, 'a'}, ""},
		{"invalid bytes", []byte{0xFF, 0xFF, 0xFF, 0xFE, 0x80, 0x81, 0x82}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectTextEncoding(bytes.NewReader(tc.raw)); got != tc.want {
				t.Fatalf("DetectTextEncoding = %q, want %q", got, tc.want)
			}
		})
	}

	d := TextDriver()
	pr, err := d.Probe(context.Background(), bytes.NewReader([]byte("hello")))
	if err != nil || pr.Format != "txt" || pr.Encryption != "none" || pr.Bytes != 5 {
		t.Fatalf("unexpected txt probe: %+v err=%v", pr, err)
	}
	pr, err = d.Probe(context.Background(), bytes.NewReader([]byte("a\x00b")))
	if err != nil || pr.Format != "unknown" || pr.Bytes != 3 {
		t.Fatalf("unexpected binary probe: %+v err=%v", pr, err)
	}
}

func TestTextLinesPiecesAndChunkBoundaries(t *testing.T) {
	// Line numbering across CRLF, LF, CR, empty lines, trailing terminator.
	raw := []byte("a " + testPhone + "\r\n\nb\rc\nlast")
	a := &TextAdapter{Encoding: "utf-8"}
	var got [][2]any
	if err := a.Units(context.Background(), bytes.NewReader(raw), func(u Unit) error {
		got = append(got, [2]any{u.Ordinal, u.Text})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := [][2]any{{64, "a " + testPhone}, {128, ""}, {192, "b"}, {256, "c"}, {320, "last"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("units = %v, want %v", got, want)
	}

	// CRLF split right across a chunk boundary is still one terminator.
	splitRaw := []byte(strings.Repeat("x", 20) + "\r\ny")
	aSplit := &TextAdapter{Encoding: "utf-8", ChunkChars: 21}
	var splitUnits []string
	if err := aSplit.Units(context.Background(), bytes.NewReader(splitRaw), func(u Unit) error {
		splitUnits = append(splitUnits, u.Text)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(splitUnits, []string{strings.Repeat("x", 20), "y"}) {
		t.Fatalf("split CRLF units = %v", splitUnits)
	}

	// Long line cut into fixed 16384-char pieces; > 16384*64 fails with INPUT_CORRUPT.
	longRaw := []byte(strings.Repeat("é", textPiece+5) + "\nb")
	var lens [][2]int
	if err := a.Units(context.Background(), bytes.NewReader(longRaw), func(u Unit) error {
		lens = append(lens, [2]int{u.Ordinal, len([]rune(u.Text))})
		if string(longRaw[u.Offsets[0]:u.Offsets[len(u.Offsets)-1]]) != u.Text {
			t.Fatalf("offset mismatch for ordinal %d", u.Ordinal)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(lens, [][2]int{{64, textPiece}, {65, 5}, {128, 1}}) {
		t.Fatalf("long line pieces = %v", lens)
	}

	tooLong := bytes.Repeat([]byte("a"), textPiece*textPieces+1)
	if err := TextDriver().Extract(context.Background(), bytes.NewReader(tooLong), func(ExtractItem) error { return nil }); !errors.Is(err, ErrInputCorrupt) {
		t.Fatalf("expected ErrInputCorrupt for oversized line, got %v", err)
	}
}

func TestTextWriteValidateAndEncodings(t *testing.T) {
	d := TextDriver()
	srcText := "一 " + testPhone + " 二\r\n三"
	gbBytes, err := encodeString("gb18030", srcText, 0)
	if err != nil {
		t.Fatal(err)
	}
	u16Bytes, err := encodeString("utf-16-le", srcText, 0)
	if err != nil {
		t.Fatal(err)
	}
	u16WithBOM := append([]byte{0xFF, 0xFE}, u16Bytes...)

	for _, tc := range []struct {
		name string
		raw  []byte
		enc  string
	}{
		{"utf-8 crlf", []byte(srcText), "utf-8"},
		{"utf-8 bom", append([]byte{0xEF, 0xBB, 0xBF}, []byte(srcText)...), "utf-8"},
		{"gb18030", gbBytes, "gb18030"},
		{"utf-16-le", u16WithBOM, "utf-16-le"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := []Op{opText("op_1", 64, 2, 13, "[号]")}
			cand, items := runWrite(t, d, tc.raw, ops)
			if got := opResults(items); !reflect.DeepEqual(got, map[string][2]string{"op_1": {"executed", ""}}) {
				t.Fatalf("op results = %v", got)
			}
			oldEnc, _ := encodeString(tc.enc, testPhone, 0)
			newEnc, _ := encodeString(tc.enc, "[号]", 0)
			want := bytes.Replace(tc.raw, oldEnc, newEnc, 1)
			if !bytes.Equal(cand, want) {
				t.Fatalf("candidate bytes mismatch")
			}
			checks, vitems := runValidate(t, d, tc.raw, cand, ops)
			if checks["op_1"] != (OpVerdict{Executed: true, Residual: false}) {
				t.Fatalf("validate verdict = %+v", checks["op_1"])
			}
			last := vitems[len(vitems)-1]
			if last.Kind != "validate_complete" || last.Reopened == nil || !*last.Reopened {
				t.Fatalf("unexpected validate_complete: %+v", last)
			}
		})
	}

	// GB18030 emoji replacement (4-byte supplementary plane).
	gbEmojiIn, _ := encodeString("gb18030", "联系人张三的电话是 "+testPhone, 0)
	candGB, itemsGB := runWrite(t, d, gbEmojiIn, []Op{opText("op_1", 64, 10, 21, "😀")})
	if opResults(itemsGB)["op_1"] != [2]string{"executed", ""} {
		t.Fatalf("gb18030 emoji write failed: %v", opResults(itemsGB))
	}
	decodedGB, err := decodeStrictBytes("gb18030", candGB, 0)
	if err != nil || decodedGB != "联系人张三的电话是 😀" {
		t.Fatalf("gb18030 emoji decode = %q err=%v", decodedGB, err)
	}

	// CP1252 unencodable replacement fails only that op, leaving file untouched.
	cpRaw, _ := encodeString("cp1252", "caf\u00e9 "+testPhone, 0)
	var cpOut bytes.Buffer
	var cpItems []WriteItem
	if err := WriteWithAdapter(context.Background(), &TextAdapter{Encoding: "cp1252"}, bytes.NewReader(cpRaw),
		[]Op{opText("op_1", 64, 5, 16, "号")}, &cpOut, func(it WriteItem) error {
			cpItems = append(cpItems, it)
			return nil
		}); err != nil {
		t.Fatal(err)
	}
	if opResults(cpItems)["op_1"] != [2]string{"not_executed", "UNENCODABLE_TEXT"} {
		t.Fatalf("expected UNENCODABLE_TEXT, got %v", opResults(cpItems))
	}
	if !bytes.Equal(cpOut.Bytes(), cpRaw) {
		t.Fatal("cp1252 output mutated on failed op")
	}

	// Residual and partial-residual checks in Judge.
	raw2 := []byte("一 " + testPhone + " 二\nzz " + testPhone)
	ops2 := []Op{opText("op_1", 64, 2, 13, "[号]"), opText("op_2", 128, 3, 14, "[号]")}
	half, _ := runWrite(t, d, raw2, ops2[:1])
	checks2, _ := runValidate(t, d, raw2, half, ops2)
	if checks2["op_1"] != (OpVerdict{true, false}) || checks2["op_2"] != (OpVerdict{false, true}) {
		t.Fatalf("partial write checks = %+v", checks2)
	}
	// Leading/trailing fragment residual via Judge directly.
	jLead := Judge("abc 13812345678 xyz", "abc 138[号] xyz", []Op{opText("o1", 64, 4, 15, "[号]")})
	if jLead["o1"] != (OpVerdict{Executed: false, Residual: true}) {
		t.Fatalf("leading fragment residual = %+v", jLead["o1"])
	}
	jTrail := Judge("abc 13812345678 xyz", "abc [号]678 xyz", []Op{opText("o1", 64, 4, 15, "[号]")})
	if jTrail["o1"] != (OpVerdict{Executed: false, Residual: true}) {
		t.Fatalf("trailing fragment residual = %+v", jTrail["o1"])
	}
}

func TestCSVDialectFormulaGuardWriteAndValidate(t *testing.T) {
	gbCSV, _ := encodeString("gb18030", "姓名,电话\r\n张三丰,"+testPhone+"\r\n", 0)
	for _, tc := range []struct {
		name  string
		raw   []byte
		delim byte
		enc   string
	}{
		{"comma", []byte("a,b,c\n1,2,3\n"), ',', "utf-8"},
		{"semicolon", []byte("a;b;c\n1;2;3\n"), ';', "utf-8"},
		{"tab", []byte("a\tb\tc\n"), '\t', "utf-8"},
		{"pipe", []byte("a|b|c\n"), '|', "utf-8"},
		{"tie to comma", []byte("a,b;c\n"), ',', "utf-8"},
		{"quoted comma ignored", []byte("\"a,b,c,d\";x\n"), ';', "utf-8"},
		{"gb18030", gbCSV, ',', "gb18030"},
		{"bom", []byte("\xef\xbb\xbfa,b\n"), ',', "utf-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, ok := DetectCSVDialect(bytes.NewReader(tc.raw))
			if !ok || d.Delimiter != tc.delim || d.Encoding != tc.enc {
				t.Fatalf("got (%+v, %v), want (%q, %q)", d, ok, tc.delim, tc.enc)
			}
		})
	}

	for _, bad := range [][]byte{[]byte(""), []byte("a,b\x00\n"), []byte("a,\"b\n1,2\n"), []byte("a,b\"c\n"), []byte("\"a\"x,b\n")} {
		if _, ok := DetectCSVDialect(bytes.NewReader(bad)); ok {
			t.Fatalf("bad csv accepted: %q", bad)
		}
	}

	d := CSVDriver()
	raw := []byte("name,phone,note\n张三," + testPhone + ",\"call " + testPhone + " now\"\nx,y,z\n")
	ops := []Op{opText("op_1", 5, 0, 11, "[号]"), opText("op_2", 6, 5, 16, "[号]")}
	cand, items := runWrite(t, d, raw, ops)
	if opResults(items)["op_1"] != [2]string{"executed", ""} || opResults(items)["op_2"] != [2]string{"executed", ""} {
		t.Fatalf("csv write results = %v", opResults(items))
	}
	want := "name,phone,note\n张三,[号],\"call [号] now\"\nx,y,z\n"
	if string(cand) != want {
		t.Fatalf("csv cand = %q, want %q", string(cand), want)
	}
	checks, _ := runValidate(t, d, raw, cand, ops)
	if checks["op_1"] != (OpVerdict{true, false}) || checks["op_2"] != (OpVerdict{true, false}) {
		t.Fatalf("csv validate = %+v", checks)
	}

	// Formula injection guard: deleting "x" from "x=1+2" would leave "=1+2", so "'" is prepended.
	fRaw := []byte("a,x=1+2\n")
	fOps := []Op{opText("op_1", 2, 0, 1, "")}
	fCand, _ := runWrite(t, d, fRaw, fOps)
	if string(fCand) != "a,'=1+2\n" {
		t.Fatalf("formula guard failed: got %q", string(fCand))
	}
	fChecks, _ := runValidate(t, d, fRaw, fCand, fOps)
	if fChecks["op_1"] != (OpVerdict{Executed: false, Residual: false}) {
		t.Fatalf("formula-guarded cell should be unaccounted in validate, got %+v", fChecks["op_1"])
	}

	// Empty cells are skipped in Extract emit but keep ordinal numbering.
	ext := collectExtract(t, d, []byte("a,,c\n"))
	var ords []int
	for _, it := range ext {
		if it.Kind == "text_unit" {
			ords = append(ords, it.Ordinal)
		}
	}
	if !reflect.DeepEqual(ords, []int{1, 3}) {
		t.Fatalf("csv extract ordinals = %v, want [1 3]", ords)
	}
}

func TestJSONAndJSONLReadOnlyProtectionEscapesAndValidate(t *testing.T) {
	d := JSONDriver()
	doc := []byte(`{"name":"张三","phone":"call ` + testPhone + ` now","id":110101199003071234,"n":42,"list":["` + testPhone + `","x"]}`)

	// Probe JSON vs JSONL
	prJSON, _ := d.Probe(context.Background(), bytes.NewReader(doc))
	prJSONL, _ := d.Probe(context.Background(), bytes.NewReader([]byte("{\"a\":\"x\"}\n{\"a\":\"y\"}\n")))
	if prJSON.Format != "json" || prJSONL.Format != "jsonl" {
		t.Fatalf("probe formats = %q / %q", prJSON.Format, prJSONL.Format)
	}
	for _, bad := range [][]byte{[]byte(""), []byte(`{"a":`), []byte(`plain`), []byte(`{"a":1,}`), []byte(`{"a":"\uD800"}`), []byte("{\"a\":\"\x01\"}")} {
		pr, _ := d.Probe(context.Background(), bytes.NewReader(bad))
		if pr.Format != "unknown" {
			t.Fatalf("invalid json %q probed as %q", bad, pr.Format)
		}
	}

	// Extract reports all 3 parts (values, keys, numbers); 42 (<7 digits) excluded from numbers.
	ext := collectExtract(t, d, doc)
	var numUnits []string
	partsSeen := map[string]string{}
	for _, it := range ext {
		if it.Kind == "text_unit" && it.Part == "numbers" {
			numUnits = append(numUnits, it.Text)
		}
		if it.Kind == "part_state" {
			partsSeen[it.Part] = it.State
		}
	}
	if !reflect.DeepEqual(numUnits, []string{"110101199003071234"}) {
		t.Fatalf("numbers extracted = %v", numUnits)
	}
	if !reflect.DeepEqual(partsSeen, map[string]string{"values": "inspected", "keys": "inspected", "numbers": "inspected"}) {
		t.Fatalf("parts = %v", partsSeen)
	}

	// Read-only protection for keys and numbers.
	roOut, roItems := runWrite(t, d, doc, []Op{
		opJSON("op_1", "keys", 2, 0, 5, "X"),
		opJSON("op_2", "numbers", 1, 0, 18, "0"),
	})
	if !bytes.Equal(roOut, doc) {
		t.Fatal("read-only ops modified json")
	}
	if opResults(roItems)["op_1"] != [2]string{"not_executed", "PART_OPERATION_UNSUPPORTED"} ||
		opResults(roItems)["op_2"] != [2]string{"not_executed", "PART_OPERATION_UNSUPPORTED"} {
		t.Fatalf("read-only op results = %v", opResults(roItems))
	}

	// Value write preserves untouched escapes (\u5f20\u4e09) and escapes replacement properly.
	escDoc := []byte(`{"a":"\u5f20\u4e09 ` + testPhone + `","b":"` + testPhone + `"}`)
	escCand, escItems := runWrite(t, d, escDoc, []Op{
		opJSON("op_1", "values", 64, 3, 14, "[号]"),
		opJSON("op_2", "values", 128, 0, 11, "\"\\\n\u2028<>"),
	})
	if opResults(escItems)["op_1"] != [2]string{"executed", ""} || opResults(escItems)["op_2"] != [2]string{"executed", ""} {
		t.Fatalf("esc write failed: %v", opResults(escItems))
	}
	if !bytes.HasPrefix(escCand, []byte(`{"a":"\u5f20\u4e09 [号]"`)) {
		t.Fatalf("untouched unicode escape was altered: %s", string(escCand))
	}
	var parsed map[string]string
	if err := json.Unmarshal(escCand, &parsed); err != nil {
		t.Fatalf("candidate is invalid JSON: %v (%s)", err, string(escCand))
	}
	if parsed["a"] != "张三 [号]" || parsed["b"] != "\"\\\n\u2028<>" {
		t.Fatalf("decoded json = %#v", parsed)
	}

	// Surrogate pair escape byte offset test: "\uD83D\uDE00 13812345678"
	surDoc := []byte(`{"s":"\uD83D\uDE00 ` + testPhone + `"}`)
	surCand, _ := runWrite(t, d, surDoc, []Op{opJSON("op_1", "values", 64, 2, 13, "[X]")})
	if string(surCand) != `{"s":"\uD83D\uDE00 [X]"}` {
		t.Fatalf("surrogate pair edit failed: %s", string(surCand))
	}

	// JSONL candidate is NOT accepted when validating a JSON input.
	_, vitems := runValidate(t, d, doc, []byte("{\"a\":\"x\"}\n{\"b\":\"y\"}\n"), []Op{opJSON("op_1", "values", 128, 5, 16, "[号]")})
	last := vitems[len(vitems)-1]
	if last.Reopened == nil || *last.Reopened {
		t.Fatalf("expected reopened=false for jsonl candidate of json input, got %+v", last)
	}
}

func TestParsePlanStrictness(t *testing.T) {
	valid := `{"kind":"text","id":"op1","part":"content","ordinal":64,"start":0,"end":5,"replacement":"[X]"}` + "\n" +
		`{"kind":"part","id":"op2","part":"meta"}` + "\n"
	ops, err := ParsePlan(strings.NewReader(valid))
	if err != nil || len(ops) != 2 || ops[0].Replacement != "[X]" || ops[1].Kind != "part" {
		t.Fatalf("ParsePlan valid failed: ops=%+v err=%v", ops, err)
	}
	for _, bad := range []string{
		`{"kind":"text","id":"op1","part":"content","ordinal":64,"start":5,"end":5,"replacement":""}` + "\n",
		`{"kind":"text","id":"op1","part":"content","ordinal":64,"start":0,"end":1,"replacement":"","extra":1}` + "\n",
		`{"kind":"text","id":"dup","part":"c","ordinal":1,"start":0,"end":1,"replacement":""}` + "\n" +
			`{"kind":"text","id":"dup","part":"c","ordinal":2,"start":0,"end":1,"replacement":""}` + "\n",
		string([]byte{0xFF, 0xFE}),
	} {
		if _, err := ParsePlan(strings.NewReader(bad)); err == nil {
			t.Fatalf("ParsePlan accepted invalid input: %q", bad)
		}
	}
}

func TestInProcessSessionMatchesProtocolSchemas(t *testing.T) {
	dir := t.TempDir()
	writeEnc := func(resID string, plain []byte) (*os.File, []byte) {
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		p := filepath.Join(dir, resID+".res")
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		rw, err := store.NewResourceWriter(f, key, resID, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = rw.Write(plain)
		_ = rw.Close()
		f.Close()
		rf, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		return rf, key
	}

	schemas, err := host.NewSchemas()
	if err != nil {
		t.Fatal(err)
	}
	for _, def := range []string{"ProbeResult", "ExtractItem", "WriteItem", "ValidateItem"} {
		if err := schemas.Compile("format.schema.json", def); err != nil {
			t.Fatal(err)
		}
	}

	inFile, inKey := writeEnc("in_1", []byte("Hello "+testPhone+"\nWorld\n"))
	defer inFile.Close()
	planFile, planKey := writeEnc("pl_1", []byte(`{"kind":"text","id":"op_1","part":"content","ordinal":64,"start":6,"end":17,"replacement":"[PHONE]"}`+"\n"))
	defer planFile.Close()

	candKey := make([]byte, 32)
	_, _ = rand.Read(candKey)
	candPath := filepath.Join(dir, "cand_1.res")
	candW, err := os.OpenFile(candPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	d := TextDriver()
	sess, closeSess, err := NewSession(ctx, d, []*os.File{inFile, planFile, candW}, 9)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSess()

	if err := sess.Health(ctx); err != nil {
		t.Fatalf("health failed: %v", err)
	}

	inRef := map[string]any{"ref": "r1", "mode": "read", "handle": 3, "version": 1,
		"encryption": map[string]any{"version": 1, "resource_id": "in_1", "key_hex": hex.EncodeToString(inKey)}}
	plRef := map[string]any{"ref": "r2", "mode": "read", "handle": 4, "version": 1,
		"encryption": map[string]any{"version": 1, "resource_id": "pl_1", "key_hex": hex.EncodeToString(planKey)}}
	caWRef := map[string]any{"ref": "r3", "mode": "write", "handle": 5,
		"encryption": map[string]any{"version": 1, "resource_id": "cand_1", "key_hex": hex.EncodeToString(candKey)}}

	// 1. Probe
	out, err := sess.Stream(ctx, "format.probe", kernel.AttemptRef{JobID: "j", AttemptID: "a1", OwnerGeneration: 9, JobVersion: 1},
		map[string]any{"input": inRef}, func(_ context.Context, body json.RawMessage) error {
			return schemas.Validate("format.schema.json", "ProbeResult", body)
		})
	if err != nil || out.Status != "completed" {
		t.Fatalf("probe session: out=%+v err=%v", out, err)
	}

	// 2. Extract
	out, err = sess.Stream(ctx, "format.extract", kernel.AttemptRef{JobID: "j", AttemptID: "a2", OwnerGeneration: 9, JobVersion: 1},
		map[string]any{"input": inRef}, func(_ context.Context, body json.RawMessage) error {
			return schemas.Validate("format.schema.json", "ExtractItem", body)
		})
	if err != nil || out.Status != "completed" {
		t.Fatalf("extract session: out=%+v err=%v", out, err)
	}

	// 3. Write
	out, err = sess.Stream(ctx, "format.write", kernel.AttemptRef{JobID: "j", AttemptID: "a3", OwnerGeneration: 9, JobVersion: 1},
		map[string]any{"input": inRef, "plan": plRef, "candidate": caWRef}, func(_ context.Context, body json.RawMessage) error {
			return schemas.Validate("format.schema.json", "WriteItem", body)
		})
	candW.Close()
	if err != nil || out.Status != "completed" {
		t.Fatalf("write session: out=%+v err=%v", out, err)
	}

	// 4. Validate using fresh session with read-only candidate handle.
	candR, err := os.Open(candPath)
	if err != nil {
		t.Fatal(err)
	}
	defer candR.Close()
	sess2, closeSess2, err := NewSession(ctx, d, []*os.File{inFile, planFile, candR}, 9)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSess2()
	caRRef := map[string]any{"ref": "r3", "mode": "read", "handle": 5, "version": 1,
		"encryption": map[string]any{"version": 1, "resource_id": "cand_1", "key_hex": hex.EncodeToString(candKey)}}
	reopened := false
	out, err = sess2.Stream(ctx, "format.validate", kernel.AttemptRef{JobID: "j", AttemptID: "a4", OwnerGeneration: 9, JobVersion: 1},
		map[string]any{"input": inRef, "plan": plRef, "candidate": caRRef}, func(_ context.Context, body json.RawMessage) error {
			if err := schemas.Validate("format.schema.json", "ValidateItem", body); err != nil {
				return err
			}
			var v struct {
				Kind     string `json:"kind"`
				Reopened bool   `json:"reopened"`
			}
			_ = json.Unmarshal(body, &v)
			if v.Kind == "validate_complete" {
				reopened = v.Reopened
			}
			return nil
		})
	if err != nil || out.Status != "completed" || !reopened {
		t.Fatalf("validate session: out=%+v reopened=%v err=%v", out, reopened, err)
	}
}

func TestInProcessSessionSequentialCallsNoCreditRace(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	p := filepath.Join(dir, "seq.res")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	rw, err := store.NewResourceWriter(f, key, "seq", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = rw.Write([]byte("line1\nline2\nline3\n"))
	_ = rw.Close()
	f.Close()
	rf, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()

	ctx := t.Context()
	sess, closeSess, err := NewSession(ctx, TextDriver(), []*os.File{rf}, 19)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSess()

	inRef := map[string]any{"ref": "r1", "mode": "read", "handle": 3, "version": 1,
		"encryption": map[string]any{"version": 1, "resource_id": "seq", "key_hex": hex.EncodeToString(key)}}

	// Back-to-back sequential multi-item extract streams on one session must
	// never clobber creditCh / taskCancel between consecutive calls.
	for i := 0; i < 40; i++ {
		units := 0
		out, err := sess.Stream(ctx, "format.extract",
			kernel.AttemptRef{JobID: "j", AttemptID: "att_" + string(rune('0'+i%10)) + "_" + strings.Repeat("x", i%5+1), OwnerGeneration: 19, JobVersion: 1},
			map[string]any{"input": inRef},
			func(_ context.Context, body json.RawMessage) error {
				var it struct {
					Kind string `json:"kind"`
				}
				if json.Unmarshal(body, &it) == nil && it.Kind == "text_unit" {
					units++
				}
				return nil
			})
		if err != nil || out.Status != "completed" || units != 3 {
			t.Fatalf("call %d failed: units=%d out=%+v err=%v", i, units, out, err)
		}
	}
}
