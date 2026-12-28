//go:build darwin

package nativefmt

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/jorben/tacet/internal/host"
	"github.com/jorben/tacet/internal/kernel"
	"github.com/jorben/tacet/internal/store"
	"github.com/jorben/tacet/internal/testenv"
)

func encryptFile(tb testing.TB, dir, id string, plain []byte) (string, []byte) {
	tb.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		tb.Fatal(err)
	}
	p := filepath.Join(dir, id+".res")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		tb.Fatal(err)
	}
	w, err := store.NewResourceWriter(f, key, id, 32<<20)
	if err != nil {
		f.Close()
		tb.Fatal(err)
	}
	if _, err := w.Write(plain); err != nil {
		f.Close()
		tb.Fatal(err)
	}
	if err := w.Close(); err != nil {
		f.Close()
		tb.Fatal(err)
	}
	f.Close()
	return p, key
}

func decryptFile(tb testing.TB, path, id string, key []byte) []byte {
	tb.Helper()
	f, err := os.Open(path)
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		tb.Fatal(err)
	}
	rr, err := store.OpenResource(f, info.Size(), key, id)
	if err != nil {
		tb.Fatal(err)
	}
	defer rr.Close()
	buf := make([]byte, rr.Size())
	if _, err := rr.ReadAt(buf, 0); err != nil && len(buf) > 0 {
		tb.Fatal(err)
	}
	return buf
}

type stageTranscript struct {
	probe    []map[string]any
	extract  []map[string]any
	write    []map[string]any
	validate []map[string]any
	cand     []byte
}

func collectStream(tb testing.TB, ctx context.Context, sess *host.Session, method, attID string, params map[string]any) []map[string]any {
	tb.Helper()
	var items []map[string]any
	out, err := sess.Stream(ctx, method, kernel.AttemptRef{JobID: "j", AttemptID: attID, OwnerGeneration: 15, JobVersion: 1}, params,
		func(_ context.Context, body json.RawMessage) error {
			var m map[string]any
			if err := json.Unmarshal(body, &m); err != nil {
				return err
			}
			items = append(items, m)
			return nil
		})
	if err != nil || out.Status != "completed" {
		tb.Fatalf("%s failed: out=%+v err=%v", method, out, err)
	}
	return items
}

func runAllStages(tb testing.TB, ctx context.Context, dir, prefix string, raw, planBytes []byte, openSess func(files []*os.File) (*host.Session, func())) stageTranscript {
	tb.Helper()
	inPath, inKey := encryptFile(tb, dir, prefix+"_in", raw)
	plPath, plKey := encryptFile(tb, dir, prefix+"_pl", planBytes)
	candKey := make([]byte, 32)
	_, _ = rand.Read(candKey)
	candPath := filepath.Join(dir, prefix+"_cand.res")

	inRef := map[string]any{"ref": "r1", "mode": "read", "handle": 3, "version": 1,
		"encryption": map[string]any{"version": 1, "resource_id": prefix + "_in", "key_hex": hex.EncodeToString(inKey)}}
	plRef := map[string]any{"ref": "r2", "mode": "read", "handle": 4, "version": 1,
		"encryption": map[string]any{"version": 1, "resource_id": prefix + "_pl", "key_hex": hex.EncodeToString(plKey)}}
	caWRef := map[string]any{"ref": "r3", "mode": "write", "handle": 5,
		"encryption": map[string]any{"version": 1, "resource_id": prefix + "_cand", "key_hex": hex.EncodeToString(candKey)}}
	caRRef := map[string]any{"ref": "r3", "mode": "read", "handle": 5, "version": 1,
		"encryption": map[string]any{"version": 1, "resource_id": prefix + "_cand", "key_hex": hex.EncodeToString(candKey)}}

	var tr stageTranscript

	// Probe
	fIn, _ := os.Open(inPath)
	sess, done := openSess([]*os.File{fIn})
	tr.probe = collectStream(tb, ctx, sess, "format.probe", prefix+"_probe", map[string]any{"input": inRef})
	done()
	fIn.Close()

	// Extract
	fIn, _ = os.Open(inPath)
	sess, done = openSess([]*os.File{fIn})
	tr.extract = collectStream(tb, ctx, sess, "format.extract", prefix+"_extract", map[string]any{"input": inRef})
	done()
	fIn.Close()

	// Write
	fIn, _ = os.Open(inPath)
	fPl, _ := os.Open(plPath)
	fCaW, err := os.OpenFile(candPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		tb.Fatal(err)
	}
	sess, done = openSess([]*os.File{fIn, fPl, fCaW})
	tr.write = collectStream(tb, ctx, sess, "format.write", prefix+"_write", map[string]any{"input": inRef, "plan": plRef, "candidate": caWRef})
	done()
	fIn.Close()
	fPl.Close()
	fCaW.Close()

	tr.cand = decryptFile(tb, candPath, prefix+"_cand", candKey)

	// Validate
	fIn, _ = os.Open(inPath)
	fPl, _ = os.Open(plPath)
	fCaR, _ := os.Open(candPath)
	sess, done = openSess([]*os.File{fIn, fPl, fCaR})
	tr.validate = collectStream(tb, ctx, sess, "format.validate", prefix+"_validate", map[string]any{"input": inRef, "plan": plRef, "candidate": caRRef})
	done()
	fIn.Close()
	fPl.Close()
	fCaR.Close()

	return tr
}

// TestParityWithPythonFormatPlugins runs both Go nativefmt and the real Python
// format-{text,csv,json} plugins on identical encrypted inputs & plans and
// asserts exact item-for-item and byte-for-byte parity across all 4 stages.
func TestParityWithPythonFormatPlugins(t *testing.T) {
	python := testenv.Python(t)
	ctx := t.Context()

	gbText, err := encodeString("gb18030", "姓名：张三\r\n电话："+testPhone+"\r\n", 0)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		driver    FormatDriver
		pyModule  string
		raw       []byte
		planLines string
	}{
		{
			name:     "txt_utf8_crlf",
			driver:   TextDriver(),
			pyModule: "tacet_format_text",
			raw:      []byte("一 " + testPhone + " 二\r\n\n三 " + testPhone + "\n"),
			planLines: `{"kind":"text","id":"op_1","part":"content","ordinal":64,"start":2,"end":13,"replacement":"[PHONE]"}` + "\n" +
				`{"kind":"text","id":"op_2","part":"content","ordinal":192,"start":2,"end":13,"replacement":""}` + "\n",
		},
		{
			name:      "txt_gb18030",
			driver:    TextDriver(),
			pyModule:  "tacet_format_text",
			raw:       gbText,
			planLines: `{"kind":"text","id":"op_1","part":"content","ordinal":128,"start":3,"end":14,"replacement":"[号]"}` + "\n",
		},
		{
			name:     "csv_with_formula_guard_and_quotes",
			driver:   CSVDriver(),
			pyModule: "tacet_format_csv",
			raw:      []byte("name,phone,expr\r\n\"Li, Wei\"," + testPhone + ",x=1+2\r\n"),
			planLines: `{"kind":"text","id":"op_1","part":"content","ordinal":5,"start":0,"end":11,"replacement":"a,b"}` + "\n" +
				`{"kind":"text","id":"op_2","part":"content","ordinal":6,"start":0,"end":1,"replacement":""}` + "\n",
		},
		{
			name:     "json_escapes_and_readonly_parts",
			driver:   JSONDriver(),
			pyModule: "tacet_format_json",
			raw:      []byte(`{"k":"\u5f20\u4e09 ` + testPhone + `","id":110101199003071234,"arr":["` + testPhone + `","ok"]}`),
			planLines: `{"kind":"text","id":"op_1","part":"values","ordinal":64,"start":3,"end":14,"replacement":"[号]"}` + "\n" +
				`{"kind":"text","id":"op_2","part":"values","ordinal":128,"start":0,"end":11,"replacement":"\"\\\n<>"}` + "\n" +
				`{"kind":"text","id":"op_3","part":"keys","ordinal":1,"start":0,"end":1,"replacement":"Z"}` + "\n" +
				`{"kind":"text","id":"op_4","part":"numbers","ordinal":1,"start":0,"end":18,"replacement":"0"}` + "\n",
		},
		{
			name:     "jsonl_multi_record",
			driver:   JSONDriver(),
			pyModule: "tacet_format_json",
			raw:      []byte("{\"a\":\"" + testPhone + "\"}\n\n{\"b\":\"hi " + testPhone + "\"}\n"),
			planLines: `{"kind":"text","id":"op_1","part":"values","ordinal":64,"start":0,"end":11,"replacement":"[P1]"}` + "\n" +
				`{"kind":"text","id":"op_2","part":"values","ordinal":128,"start":3,"end":14,"replacement":"[P2]"}` + "\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			goTr := runAllStages(t, ctx, dir, "go", tc.raw, []byte(tc.planLines), func(files []*os.File) (*host.Session, func()) {
				sess, done, err := NewSession(ctx, tc.driver, files, 15)
				if err != nil {
					t.Fatal(err)
				}
				return sess, done
			})

			pyTr := runAllStages(t, ctx, dir, "py", tc.raw, []byte(tc.planLines), func(files []*os.File) (*host.Session, func()) {
				w, err := host.Start(host.Spec{
					Path:       python,
					Args:       []string{"-I", "-m", tc.pyModule},
					Dir:        os.TempDir(),
					Env:        []string{"PATH=/usr/bin:/bin", "PYTHONDONTWRITEBYTECODE=1"},
					ExtraFiles: files,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := w.Session.Initialize(ctx, tc.driver.ID(), tc.driver.Version(), 15); err != nil {
					w.Terminate(time.Second)
					t.Fatal(err)
				}
				return w.Session, func() { w.Terminate(time.Second) }
			})

			if !reflect.DeepEqual(goTr.probe, pyTr.probe) {
				t.Fatalf("probe mismatch:\ngo=%#v\npy=%#v", goTr.probe, pyTr.probe)
			}
			if !reflect.DeepEqual(goTr.extract, pyTr.extract) {
				t.Fatalf("extract mismatch:\ngo=%#v\npy=%#v", goTr.extract, pyTr.extract)
			}
			if !bytes.Equal(goTr.cand, pyTr.cand) {
				t.Fatalf("candidate bytes mismatch:\ngo=%q\npy=%q", string(goTr.cand), string(pyTr.cand))
			}
			if !reflect.DeepEqual(goTr.write, pyTr.write) {
				t.Fatalf("write mismatch:\ngo=%#v\npy=%#v", goTr.write, pyTr.write)
			}
			if !reflect.DeepEqual(goTr.validate, pyTr.validate) {
				t.Fatalf("validate mismatch:\ngo=%#v\npy=%#v", goTr.validate, pyTr.validate)
			}
		})
	}
}

// BenchmarkNativeVsPythonColdStart compares a full 4-stage TXT file pipeline
// (probe -> extract -> write -> validate) across three execution paths:
//   - GoNativeDirect: direct FormatDriver calls in Go
//   - GoNativeSession: in-process host.Session protocol adapter (zero subprocess)
//   - PythonPooledProxy: reused Python worker via host.Pool + host.ResourceProxy
//   - PythonColdStart: baseline spawning fresh Python per stage
func BenchmarkNativeVsPythonColdStart(b *testing.B) {
	raw := []byte("联系人：张三\n电话：" + testPhone + "\n备注：测试文档\n")
	planBytes := []byte(`{"kind":"text","id":"op_1","part":"content","ordinal":128,"start":3,"end":14,"replacement":"[PHONE]"}` + "\n")
	driver := TextDriver()
	ctx := context.Background()

	b.Run("GoNativeDirect", func(b *testing.B) {
		ops, err := ParsePlan(bytes.NewReader(planBytes))
		if err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := driver.Probe(ctx, bytes.NewReader(raw)); err != nil {
				b.Fatal(err)
			}
			if err := driver.Extract(ctx, bytes.NewReader(raw), func(ExtractItem) error { return nil }); err != nil {
				b.Fatal(err)
			}
			var cand bytes.Buffer
			if err := driver.Write(ctx, bytes.NewReader(raw), ops, &cand, func(WriteItem) error { return nil }); err != nil {
				b.Fatal(err)
			}
			if err := driver.Validate(ctx, bytes.NewReader(raw), bytes.NewReader(cand.Bytes()), ops, func(ValidateItem) error { return nil }); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("GoNativeSession", func(b *testing.B) {
		dir := b.TempDir()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			runAllStages(b, ctx, dir, "ns"+strconv.Itoa(i), raw, planBytes, func(files []*os.File) (*host.Session, func()) {
				sess, done, err := NewSession(ctx, driver, files, 15)
				if err != nil {
					b.Fatal(err)
				}
				return sess, done
			})
		}
	})

	python := testenv.Python(b)

	b.Run("PythonPooledProxy", func(b *testing.B) {
		dir := b.TempDir()
		pool := host.NewPool(host.PoolConfig{MaxPerKey: 1, MaxTotal: 1, MaxUses: 10000})
		defer pool.Close(time.Second)
		key := host.PoolKey{
			PluginID:        "tacet.text",
			Version:         "0.1.0",
			EnvDigest:       host.DigestStrings("PATH=/usr/bin:/bin"),
			ConfigDigest:    host.DigestStrings("-I", "-m", "tacet_format_text"),
			OwnerGeneration: 15,
			Proxy:           true,
		}
		spec := host.WorkerSpec{
			Spec: host.Spec{
				Path: python,
				Args: []string{"-I", "-m", "tacet_format_text"},
				Dir:  os.TempDir(),
				Env:  []string{"PATH=/usr/bin:/bin", "PYTHONDONTWRITEBYTECODE=1"},
			},
			HandshakeTimeout: 15 * time.Second,
		}
		// Warm up 1 worker before timing steady-state pooled reuse.
		warm, err := pool.Acquire(ctx, key, spec)
		if err != nil {
			b.Fatal(err)
		}
		warm.Release(false)

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			runAllStages(b, ctx, dir, "pp"+strconv.Itoa(i), raw, planBytes, func(files []*os.File) (*host.Session, func()) {
				lease, err := pool.Acquire(ctx, key, spec)
				if err != nil {
					b.Fatal(err)
				}
				bindings := make([]host.ProxyBinding, len(files))
				for idx, f := range files {
					acc := host.ProxyRead
					if len(files) == 3 && idx == 2 {
						// In Write, handle 5 is candidate write; in Validate, handle 5 is read.
						// Detect write-only open flag via Stat/mode isn't needed; bind based on stage via try-read or check below.
					}
					bindings[idx] = host.ProxyBinding{Handle: 3 + idx, File: f, Access: acc}
				}
				// Check if 3rd file is write-only (empty newly created candidate file).
				if len(files) == 3 {
					if info, err := files[2].Stat(); err == nil && info.Size() == 0 {
						bindings[2].Access = host.ProxyWrite
					}
				}
				unbind, err := lease.Bind(bindings...)
				if err != nil {
					lease.Release(true)
					b.Fatal(err)
				}
				return lease.Session(), func() {
					unbind()
					lease.Release(false)
				}
			})
		}
	})

	b.Run("PythonColdStart", func(b *testing.B) {
		dir := b.TempDir()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			runAllStages(b, ctx, dir, "pc"+strconv.Itoa(i), raw, planBytes, func(files []*os.File) (*host.Session, func()) {
				w, err := host.Start(host.Spec{
					Path:       python,
					Args:       []string{"-I", "-m", "tacet_format_text"},
					Dir:        os.TempDir(),
					Env:        []string{"PATH=/usr/bin:/bin", "PYTHONDONTWRITEBYTECODE=1"},
					ExtraFiles: files,
				})
				if err != nil {
					b.Fatal(err)
				}
				if err := w.Session.Initialize(ctx, "tacet.text", "0.1.0", 15); err != nil {
					w.Terminate(time.Second)
					b.Fatal(err)
				}
				return w.Session, func() { w.Terminate(time.Second) }
			})
		}
	})
}
