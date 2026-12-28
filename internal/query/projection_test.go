package query

import (
	"context"
	"crypto/rand"
	"path/filepath"
	"testing"

	"github.com/jorben/tacet/internal/kernel"
	"github.com/jorben/tacet/internal/store"
)

type stubJobs map[string]JobView

func (s stubJobs) View(_ store.Tx, id string) (JobView, error) {
	return s[id], nil
}

func TestProjectionOffsetAndKeysetPaginationOnEncryptedWAL(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, store.KeyLen)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "proj.db")
	raw, err := store.OpenEncrypted(ctx, dbPath, key)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := store.NewRegistry(Module())
	if err != nil {
		raw.Close()
		t.Fatal(err)
	}
	db, err := store.Open(ctx, raw, reg, nil)
	if err != nil {
		raw.Close()
		t.Fatal(err)
	}
	ro, err := store.OpenEncryptedReadOnly(ctx, dbPath, key)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.SetReader(ro)
	defer db.Close()

	views := stubJobs{
		"j0": {ID: "j0", Batch: "b1", State: "preflighting", Version: 1, Ordinal: 0},
		"j1": {ID: "j1", Batch: "b1", State: "completed", Version: 2, Ordinal: 1},
		"j2": {ID: "j2", Batch: "b1", State: "completed", Version: 2, Ordinal: 2},
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		tx.Emit(store.Event{Type: "JobStateChanged", Subject: kernel.ArtifactRef{Kind: "job", ID: v.ID, Version: v.Version}})
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	proj := NewProjection(db, views)
	if n, err := proj.Pump(ctx, 100); err != nil || n != 3 {
		t.Fatalf("Pump: n=%d err=%v", n, err)
	}
	counts, err := proj.Counts(ctx, "b1")
	if err != nil || counts["preflighting"] != 1 || counts["completed"] != 2 {
		t.Fatalf("Counts: %v %v", counts, err)
	}

	// Offset paging (afterID == ""): offset=0 -> j0,j1; offset=1 -> j1,j2; offset=2 -> j2
	p0, err := proj.Members(ctx, "b1", -1, "", 2)
	if err != nil || len(p0) != 2 || p0[0].ID != "j0" || p0[1].ID != "j1" {
		t.Fatalf("offset 0: %+v %v", p0, err)
	}
	p1, err := proj.Members(ctx, "b1", 0, "", 2)
	if err != nil || len(p1) != 2 || p1[0].ID != "j1" || p1[1].ID != "j2" {
		t.Fatalf("offset 1: %+v %v", p1, err)
	}
	p2, err := proj.Members(ctx, "b1", 1, "", 2)
	if err != nil || len(p2) != 1 || p2[0].ID != "j2" {
		t.Fatalf("offset 2: %+v %v", p2, err)
	}

	// Keyset paging (afterID != ""): after (0, "j0") -> j1, j2
	pk, err := proj.Members(ctx, "b1", p0[0].Ordinal, p0[0].ID, 2)
	if err != nil || len(pk) != 2 || pk[0].ID != "j1" || pk[1].ID != "j2" {
		t.Fatalf("keyset after j0: %+v %v", pk, err)
	}
}
