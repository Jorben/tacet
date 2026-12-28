//go:build darwin

package app

import (
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jorben/tacet/internal/config"
)

func dirTreeSnapshot(t *testing.T, root string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		out[rel] = info.Size()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRedactTextInMemoryWithZeroDiskSideEffects(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "ws")
	e := openEngine(t, ws, &memKey{}, true)
	defer e.Close()

	ctx := t.Context()
	beforeFiles := dirTreeSnapshot(t, ws)

	text := "😀联系 13812345678，邮箱 li.lei@example.com，证件 110101199003074519。"
	res, err := e.RedactText(ctx, text, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.PresetName == "" {
		t.Fatalf("expected non-empty PresetName: %+v", res)
	}
	if strings.Contains(res.RedactedText, "13812345678") ||
		strings.Contains(res.RedactedText, "li.lei@example.com") ||
		strings.Contains(res.RedactedText, "110101199003074519") {
		t.Fatalf("sensitive text remained in RedactedText: %q", res.RedactedText)
	}
	if len(res.Findings) != 3 {
		t.Fatalf("expected 3 findings, got %+v", res.Findings)
	}
	for _, h := range res.Findings {
		if utf16Slice(text, h.Start, h.End) != h.Text {
			t.Fatalf("UTF-16 slice mismatch: hit=%+v slice=%q", h, utf16Slice(text, h.Start, h.End))
		}
		if h.Action != "placeholder" || h.Replacement == "" || h.Replacement == h.Text {
			t.Fatalf("unexpected hit: %+v", h)
		}
	}

	// Zero files created on disk (not even resources or bodies) and zero batches in workspace.
	afterFiles := dirTreeSnapshot(t, ws)
	for rel := range afterFiles {
		if _, existed := beforeFiles[rel]; !existed {
			t.Fatalf("RedactText created unexpected file on disk: %s", rel)
		}
	}
	if open, err := e.Unfinished(ctx); err != nil || len(open) != 0 {
		t.Fatalf("RedactText must not create batches: %+v %v", open, err)
	}
}

func TestRedactTextHonorsPresetSchemeActions(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "ws")
	e := openEngine(t, ws, &memKey{}, true)
	defer e.Close()

	ctx := t.Context()
	schemeJSON, err := json.Marshal(config.SchemeContent{
		CategoryActions: map[string]string{
			"phone":     "mask",
			"email":     "keep",
			"id_number": "delete",
		},
		ImageDefault: "remove",
	})
	if err != nil {
		t.Fatal(err)
	}
	sItem, err := e.ConfigCreate(ctx, "scheme", "快速脱敏自定义方案", "", string(schemeJSON))
	if err != nil {
		t.Fatal(err)
	}
	presetJSON, err := json.Marshal(config.PresetContent{
		RuleSetID:   RuleSetID,
		SchemeID:    sItem.ID,
		Mode:        "guided",
		RulesOnly:   true,
		MemoryBytes: 1 << 30,
		DPI:         200,
		Style:       "default",
	})
	if err != nil {
		t.Fatal(err)
	}
	pItem, err := e.ConfigCreate(ctx, "preset", "混合动作预设", "", string(presetJSON))
	if err != nil {
		t.Fatal(err)
	}

	text := "手机13812345678 邮箱alice@example.com 证件110101199003074519结束"
	res, err := e.RedactText(ctx, text, pItem.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.PresetName != "混合动作预设" {
		t.Fatalf("PresetName = %q", res.PresetName)
	}
	want := "手机138****5678 邮箱alice@example.com 证件结束"
	if res.RedactedText != want {
		t.Fatalf("RedactedText = %q, want %q (hits=%+v)", res.RedactedText, want, res.Findings)
	}
	byCat := map[string]QuickTextHit{}
	for _, h := range res.Findings {
		byCat[h.Category] = h
	}
	if byCat["phone"].Action != "mask" || byCat["phone"].Replacement != "138****5678" {
		t.Fatalf("phone hit = %+v", byCat["phone"])
	}
	if byCat["email"].Action != "keep" || byCat["email"].Replacement != "alice@example.com" {
		t.Fatalf("email hit = %+v", byCat["email"])
	}
	if byCat["id_number"].Action != "delete" || byCat["id_number"].Replacement != "" {
		t.Fatalf("id_number hit = %+v", byCat["id_number"])
	}
}

func TestRedactTextValidationAndBounds(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "ws")
	e := openEngine(t, ws, &memKey{}, true)
	defer e.Close()

	ctx := t.Context()
	empty, err := e.RedactText(ctx, "", "")
	if err != nil || empty.RedactedText != "" || len(empty.Findings) != 0 || empty.PresetName == "" {
		t.Fatalf("empty text: %+v %v", empty, err)
	}
	if _, err := e.RedactText(ctx, "\xff\xfe", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid UTF-8: %v", err)
	}
	if _, err := e.RedactText(ctx, strings.Repeat("a", MaxQuickTextBytes+1), ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversize input: %v", err)
	}
	if _, err := e.RedactText(ctx, "13812345678", "no-such-preset"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown preset: %v", err)
	}
}

func TestRedactTextMergesExtraRuleSets(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "ws")
	e := openEngine(t, ws, &memKey{}, true)
	defer e.Close()

	ctx := t.Context()
	extraRulesJSON, err := json.Marshal(config.RulesContent{
		Rules: []config.RuleContent{
			{
				ID:       "custom_proj_code",
				Name:     "项目代号",
				Category: "secret",
				Pattern:  `PROJ-\d{4}`,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	extraRS, err := e.ConfigCreate(ctx, "ruleset", "自定义项目代号规则", "", string(extraRulesJSON))
	if err != nil {
		t.Fatal(err)
	}
	presetJSON, err := json.Marshal(config.PresetContent{
		RuleSetID:       RuleSetID,
		ExtraRuleSetIDs: []string{extraRS.ID},
		SchemeID:        SchemeID,
		Mode:            "guided",
		RulesOnly:       true,
		MemoryBytes:     1 << 30,
		DPI:             200,
		Style:           "default",
	})
	if err != nil {
		t.Fatal(err)
	}
	pItem, err := e.ConfigCreate(ctx, "preset", "含扩展规则预设", "", string(presetJSON))
	if err != nil {
		t.Fatal(err)
	}

	text := "代号 PROJ-9988，联系人电话 13812345678。"
	res, err := e.RedactText(ctx, text, pItem.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.RedactedText, "PROJ-9988") || strings.Contains(res.RedactedText, "13812345678") {
		t.Fatalf("expected both extra ruleset and base ruleset to redact, got: %q (hits=%+v)", res.RedactedText, res.Findings)
	}
	if len(res.Findings) != 2 {
		t.Fatalf("expected 2 findings (secret + phone), got: %+v", res.Findings)
	}
}
