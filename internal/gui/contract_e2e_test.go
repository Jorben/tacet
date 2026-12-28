package gui

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/jorben/tacet/internal/app"
	"github.com/jorben/tacet/internal/keys"
	"github.com/jorben/tacet/internal/platform"
	"github.com/jorben/tacet/internal/testenv"
)

type memUserKey struct{ b []byte }

func (m *memUserKey) Load() ([]byte, error) {
	if m.b == nil {
		return nil, keys.ErrKeyNotFound
	}
	return append([]byte(nil), m.b...), nil
}
func (m *memUserKey) Save(k []byte) error { m.b = append([]byte(nil), k...); return nil }
func (m *memUserKey) Delete() error       { m.b = nil; return nil }

func writeMinimalDOCX(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	entries := map[string]string{
		"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
		"_rels/.rels":         `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="m" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>`,
		"word/document.xml":   `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>` + text + `</w:t></w:r></w:p></w:body></w:document>`,
	}
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func waitBatchCondition(t *testing.T, svc *Service, batch string, desc string, pred func(app.BatchStatus) bool) app.BatchStatus {
	t.Helper()
	var last app.BatchStatus
	for {
		if err := t.Context().Err(); err != nil {
			t.Fatalf("timed out waiting for %s; last=%+v", desc, last)
		}
		st, err := svc.BatchStatus(batch, 50)
		if err != nil {
			t.Fatalf("BatchStatus(%s): %v", batch, err)
		}
		last = st
		if pred(st) {
			return st
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func sliceUTF16(s string, start, end int) string {
	u := utf16.Encode([]rune(s))
	if start < 0 || end < start || end > len(u) {
		return ""
	}
	return string(utf16.Decode(u[start:end]))
}

func workspaceMarkerPrefix(wsDir string) string {
	sum := sha256.Sum256([]byte(wsDir))
	return "tacet_" + hex.EncodeToString(sum[:])[:10] + "_"
}

// TestServiceRealKernelContractEndToEnd exercises the full P0/P1/P2 desktop Service
// surface against a real app.Engine (encrypted SQLCipher workspace, WAL ws.Read,
// query.Projection, nativefmt, sandboxed Python format plugin via WorkerPool &
// ResourceProxy, and netgate) with zero mocked kernel logic.
func TestServiceRealKernelContractEndToEnd(t *testing.T) {
	// Enforce python/.venv presence per repo test conventions (fails when TACET_REQUIRE_PLUGINS=1).
	_ = testenv.Python(t)
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skipf("real desktop engine runtime is supported on darwin/windows, got %s", runtime.GOOS)
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	wsDir := filepath.Join(t.TempDir(), "secret-gui-ws")
	inDir := t.TempDir()
	outDir := t.TempDir()

	keyStore := &memUserKey{}
	host := &fakeHost{}
	svc := NewService(func(ctx context.Context) (app.Core, error) {
		return app.OpenWith(ctx, app.Config{
			Workspace: wsDir,
			Root:      repoRoot,
			UserKey:   keyStore,
		})
	}, host)
	closed := false
	defer func() {
		if !closed {
			_ = Shutdown(svc)
		}
	}()

	// 1. AppInfo opens the real kernel and reports Ready=true.
	appInfo := svc.AppInfo()
	if !appInfo.Ready || appInfo.Problem != "" || appInfo.Name == "" {
		t.Fatalf("AppInfo() = %+v, want Ready=true", appInfo)
	}

	// 2. SecurityInfo reports encrypted workspace, OS sandbox posture, and 0 outbound requests
	//    without leaking workspace paths.
	sec, err := svc.SecurityInfo()
	if err != nil {
		t.Fatalf("SecurityInfo(): %v", err)
	}
	if !sec.WorkspaceEncrypted || sec.KeychainProtected || sec.OutboundCount != 0 || !sec.OfflineMode {
		t.Fatalf("unexpected SecurityInfo: %+v", sec)
	}
	if sec.SandboxSupported != platform.SandboxSupported() || sec.SandboxStatus != platform.SandboxStatus() {
		t.Fatalf("sandbox posture mismatch: got (%v, %q), want (%v, %q)",
			sec.SandboxSupported, sec.SandboxStatus, platform.SandboxSupported(), platform.SandboxStatus())
	}
	if secJSON, _ := json.Marshal(sec); strings.Contains(string(secJSON), wsDir) || strings.Contains(string(secJSON), "secret-gui-ws") {
		t.Fatalf("SecurityInfo leaked workspace path: %s", string(secJSON))
	}

	// 3. RedactText runs the real Go rules engine in memory with accurate UTF-16 offsets and zero disk side effects.
	quickInput := "😀 联系人电话 13812345678，邮箱 alice@example.com。"
	qt, err := svc.RedactText(quickInput, "")
	if err != nil {
		t.Fatalf("RedactText(): %v", err)
	}
	if strings.Contains(qt.RedactedText, "13812345678") || strings.Contains(qt.RedactedText, "alice@example.com") {
		t.Fatalf("RedactText leaked secrets: %q", qt.RedactedText)
	}
	if len(qt.Findings) < 2 || qt.PresetName == "" {
		t.Fatalf("expected >=2 findings and presetName, got %+v", qt)
	}
	for _, h := range qt.Findings {
		if got := sliceUTF16(quickInput, h.Start, h.End); got != h.Text {
			t.Fatalf("UTF-16 slice [%d:%d] = %q, want %q (hit=%+v)", h.Start, h.End, got, h.Text, h)
		}
	}
	if entries, err := os.ReadDir(outDir); err != nil || len(entries) != 0 {
		t.Fatalf("RedactText must write zero files to outDir: entries=%v err=%v", entries, err)
	}
	if unf, err := svc.UnfinishedBatches(); err != nil || len(unf) != 0 {
		t.Fatalf("RedactText must create zero workspace batches: unfinished=%+v err=%v", unf, err)
	}

	// 4. Multi-file batch spanning nativefmt (.txt) and sandboxed Python plugin (.docx):
	//    a.txt: shared phone (x2) + email + suspect ID checksum -> pauses in awaiting_review
	//    b.txt: shared phone (x1) + suspect ID checksum -> pauses in awaiting_review
	//    c.docx: shared phone (x1) -> runs through sandboxed format-docx worker -> ready_to_publish
	fileA := filepath.Join(inDir, "contract-a.txt")
	fileB := filepath.Join(inDir, "contract-b.txt")
	fileC := filepath.Join(inDir, "contract-c.docx")
	if err := os.WriteFile(fileA, []byte("电话 13812345678 再次 13812345678 邮箱 alice@example.com 疑似证件 110101199003074518\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("联系人 13812345678 疑似证件 110101199003074518\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeMinimalDOCX(t, fileC, "外发合同电话 13812345678 完毕")

	imported, err := svc.ImportFiles(ImportArgs{
		Files:     []string{fileA, fileB, fileC},
		Quick:     false,
		Preset:    app.PresetID,
		OutputDir: outDir,
	})
	if err != nil {
		t.Fatalf("ImportFiles(): %v", err)
	}
	batchID := imported.ID
	if imported.Total != 3 || len(imported.Files) != 3 {
		t.Fatalf("expected 3 imported files, got %+v", imported)
	}
	jobA, jobB, jobC := imported.Files[0].ID, imported.Files[1].ID, imported.Files[2].ID

	// Preflight inspects all 3 files (nativefmt + sandboxed Python docx worker).
	pre, err := svc.Preflight(batchID)
	if err != nil {
		t.Fatalf("Preflight(): %v", err)
	}
	if pre.Total != 3 {
		t.Fatalf("Preflight total = %d, want 3 (%+v)", pre.Total, pre)
	}

	// Start without publish authorization so all 3 files stay open for grouped review,
	// single finding decision, and kernel undo before publishing.
	if err := svc.Start(StartArgs{Batch: batchID, Preset: app.PresetID, Authorize: false}); err != nil {
		t.Fatalf("Start(): %v", err)
	}
	st := waitBatchCondition(t, svc, batchID, "initial batch parked", func(s app.BatchStatus) bool {
		return s.Started && s.Parked && s.Active == 0
	})
	stateByJob := map[string]string{}
	for _, f := range st.Files {
		stateByJob[f.ID] = f.State
	}
	if stateByJob[jobA] != "awaiting_review" || stateByJob[jobB] != "awaiting_review" || stateByJob[jobC] != "ready_to_publish" {
		t.Fatalf("unexpected parked states: %+v", stateByJob)
	}

	// Verify BatchFiles pagination parity via query.Projection single-snapshot WAL read.
	paged, err := svc.BatchFiles(batchID, 1, 2)
	if err != nil || len(paged) != 2 || paged[0].ID != jobB || paged[1].ID != jobC {
		t.Fatalf("BatchFiles(offset=1,limit=2) = %+v, err=%v", paged, err)
	}

	// 5. BatchGroups + DecideBatchGroup: keep shared phone 13812345678 across all 3 files (4 findings).
	groups, err := svc.BatchGroups(batchID)
	if err != nil {
		t.Fatalf("BatchGroups(): %v", err)
	}
	var phoneGroup *app.BatchValueGroup
	for i := range groups {
		if groups[i].Category == "phone" && groups[i].Sample == "13812345678" {
			phoneGroup = &groups[i]
			break
		}
	}
	if phoneGroup == nil {
		t.Fatalf("shared phone group missing in %+v", groups)
	}
	if phoneGroup.Count != 4 || phoneGroup.Files != 3 || phoneGroup.Decision != "redact" {
		t.Fatalf("unexpected phone group before bulk keep: %+v", phoneGroup)
	}

	bulkRes, err := svc.DecideBatchGroup(batchID, phoneGroup.Key, true)
	if err != nil {
		t.Fatalf("DecideBatchGroup(keep=true): %v", err)
	}
	if bulkRes.Applied != 3 || bulkRes.AppliedFindings != 4 || bulkRes.Skipped != 0 {
		t.Fatalf("DecideBatchGroup = %+v, want {Applied:3 AppliedFindings:4 Skipped:0}", bulkRes)
	}
	waitBatchCondition(t, svc, batchID, "parked after DecideBatchGroup", func(s app.BatchStatus) bool {
		return s.Parked && s.Active == 0
	})

	groupsAfter, err := svc.BatchGroups(batchID)
	if err != nil {
		t.Fatalf("BatchGroups() after bulk keep: %v", err)
	}
	var keptPhone *app.BatchValueGroup
	for i := range groupsAfter {
		if groupsAfter[i].Key == phoneGroup.Key {
			keptPhone = &groupsAfter[i]
			break
		}
	}
	if keptPhone == nil || keptPhone.Decision != "keep" || keptPhone.Pending != 0 {
		t.Fatalf("expected phone group decision=keep pending=0, got %+v", keptPhone)
	}

	// 6. DecideFinding + UndoDecision on jobA:
	//    Keep alice@example.com, confirm kernel persisted it, then UndoDecision and confirm it reverts.
	unitsA, err := svc.DocumentUnits(jobA, 0, 50)
	if err != nil || len(unitsA) == 0 {
		t.Fatalf("DocumentUnits(jobA) = %+v, err=%v", unitsA, err)
	}
	var emailID, suspectIDA int64
	for _, u := range unitsA {
		for _, f := range u.Findings {
			val := sliceUTF16(u.Text, f.Start, f.End)
			switch {
			case f.Category == "email" && val == "alice@example.com":
				emailID = f.ID
			case val == "110101199003074518":
				suspectIDA = f.ID
			}
		}
	}
	if emailID == 0 || suspectIDA == 0 {
		t.Fatalf("failed to locate email (%d) or suspect ID (%d) in %+v", emailID, suspectIDA, unitsA)
	}

	if err := svc.DecideFinding(jobA, emailID, true); err != nil {
		t.Fatalf("DecideFinding(email, keep=true): %v", err)
	}
	waitBatchCondition(t, svc, batchID, "parked after DecideFinding", func(s app.BatchStatus) bool {
		return s.Parked && s.Active == 0
	})

	undoRes, err := svc.UndoDecision(jobA)
	if err != nil {
		t.Fatalf("UndoDecision(jobA): %v", err)
	}
	if !undoRes.Undone || undoRes.Manual {
		t.Fatalf("unexpected UndoDecision result: %+v", undoRes)
	}
	waitBatchCondition(t, svc, batchID, "parked after UndoDecision", func(s app.BatchStatus) bool {
		return s.Parked && s.Active == 0
	})

	// Resolve remaining suspect ID exceptions on jobA & jobB (redact them) so every file becomes ready_to_publish.
	unitsB, err := svc.DocumentUnits(jobB, 0, 50)
	if err != nil || len(unitsB) == 0 {
		t.Fatalf("DocumentUnits(jobB) = %+v, err=%v", unitsB, err)
	}
	var suspectIDB int64
	for _, u := range unitsB {
		for _, f := range u.Findings {
			if sliceUTF16(u.Text, f.Start, f.End) == "110101199003074518" {
				suspectIDB = f.ID
			}
		}
	}
	if suspectIDB == 0 {
		t.Fatalf("failed to locate suspect ID in jobB: %+v", unitsB)
	}
	if err := svc.DecideFinding(jobA, suspectIDA, false); err != nil {
		t.Fatalf("DecideFinding(jobA suspectID, redact): %v", err)
	}
	if err := svc.DecideFinding(jobB, suspectIDB, false); err != nil {
		t.Fatalf("DecideFinding(jobB suspectID, redact): %v", err)
	}
	waitBatchCondition(t, svc, batchID, "all files ready_to_publish", func(s app.BatchStatus) bool {
		if !s.Parked || s.Active != 0 || len(s.Files) != 3 {
			return false
		}
		for _, f := range s.Files {
			if f.State != "ready_to_publish" {
				return false
			}
		}
		return true
	})

	// 7. PublishBatch -> wait for all 3 completed -> verify OutputPreview on both txt and docx!
	if err := svc.PublishBatch(batchID, false, ""); err != nil {
		t.Fatalf("PublishBatch(): %v", err)
	}
	done := waitBatchCondition(t, svc, batchID, "all files completed", func(s app.BatchStatus) bool {
		return s.Delivered == 3 && s.Active == 0
	})
	if done.ExitCode != 0 {
		t.Fatalf("expected ExitCode=0 after full delivery, got %+v", done)
	}

	// Text file OutputPreview must return exact validated redacted text matching disk:
	// - 13812345678 kept (via DecideBatchGroup)
	// - alice@example.com redacted (DecideFinding keep=true was reverted by UndoDecision)
	// - 110101199003074518 redacted (via DecideFinding keep=false)
	pvA, err := svc.OutputPreview(jobA)
	if err != nil {
		t.Fatalf("OutputPreview(jobA): %v", err)
	}
	if !pvA.Previewable || pvA.Truncated || pvA.Format != "txt" || pvA.Job != jobA {
		t.Fatalf("unexpected OutputPreview(jobA) metadata: %+v", pvA)
	}
	if !strings.HasPrefix(pvA.Digest, "sha256:") || pvA.Bytes <= 0 || pvA.OutputName == "" {
		t.Fatalf("unexpected OutputPreview(jobA) digest/name/bytes: %+v", pvA)
	}
	if !strings.Contains(pvA.Text, "13812345678") {
		t.Fatalf("bulk-kept phone missing from validated output: %q", pvA.Text)
	}
	if strings.Contains(pvA.Text, "alice@example.com") {
		t.Fatalf("undone email keep leaked into validated output: %q", pvA.Text)
	}
	if strings.Contains(pvA.Text, "110101199003074518") {
		t.Fatalf("redacted suspect ID leaked into validated output: %q", pvA.Text)
	}
	diskA, err := os.ReadFile(filepath.Join(outDir, pvA.OutputName))
	if err != nil {
		t.Fatalf("read delivered output %s: %v", pvA.OutputName, err)
	}
	if pvA.Text != string(diskA) {
		t.Fatalf("OutputPreview(jobA) text %q != delivered disk bytes %q", pvA.Text, string(diskA))
	}
	if rawA, _ := json.Marshal(pvA); strings.Contains(string(rawA), inDir) || strings.Contains(string(rawA), outDir) || strings.Contains(string(rawA), wsDir) || strings.Contains(string(rawA), "contract-a") {
		t.Fatalf("OutputPreview(jobA) leaked filesystem path or source name: %s", string(rawA))
	}

	// Non-text (.docx) OutputPreview returns metadata with Previewable=false and valid digest.
	pvC, err := svc.OutputPreview(jobC)
	if err != nil {
		t.Fatalf("OutputPreview(jobC): %v", err)
	}
	if pvC.Previewable || pvC.Text != "" || pvC.Format != "docx" || !strings.HasPrefix(pvC.Digest, "sha256:") {
		t.Fatalf("unexpected OutputPreview(jobC): %+v", pvC)
	}

	// Closed-decision guard after publish must return closed error code DECISIONS_CLOSED.
	if err := svc.DecideFinding(jobA, emailID, true); err == nil || err.Error() != "DECISIONS_CLOSED" {
		t.Fatalf("DecideFinding after publish = %v, want DECISIONS_CLOSED", err)
	}
	if _, err := svc.UndoDecision(jobA); err == nil || err.Error() != "DECISIONS_CLOSED" {
		t.Fatalf("UndoDecision after publish = %v, want DECISIONS_CLOSED", err)
	}

	// SecurityInfo remains 0 outbound requests / offline throughout the entire batch.
	secAfter, err := svc.SecurityInfo()
	if err != nil {
		t.Fatalf("SecurityInfo() after batch: %v", err)
	}
	if secAfter.OutboundCount != 0 || !secAfter.OfflineMode {
		t.Fatalf("expected 0 outbound requests after offline batch, got %+v", secAfter)
	}

	// 8. Shutdown closes the real engine cleanly and leaves zero worker processes behind.
	closed = true
	if err := Shutdown(svc); err != nil {
		t.Fatalf("Shutdown(): %v", err)
	}
	if n, err := platform.ReapMarkedPrefix(workspaceMarkerPrefix(wsDir)); err != nil || n != 0 {
		t.Fatalf("worker processes leaked after Shutdown: n=%d err=%v", n, err)
	}
}
