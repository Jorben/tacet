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

// TestProjectionTxReadsConsistentSnapshotDuringConcurrentPump proves that
// CountsTx and MembersTx inside a single read-only WAL transaction observe one
// coherent snapshot even while a concurrent Pump commits a state transition.
func TestProjectionTxReadsConsistentSnapshotDuringConcurrentPump(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, store.KeyLen)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "proj_snap.db")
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
		"j1": {ID: "j1", Batch: "b1", State: "completed", Version: 1, Ordinal: 1},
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
	if _, err := proj.Pump(ctx, 100); err != nil {
		t.Fatal(err)
	}

	// Open one read-only WAL snapshot and read CountsTx first (locks the snapshot).
	rtx, err := db.BeginReadOnly(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rtx.Rollback()

	cBefore, err := proj.CountsTx(rtx, "b1")
	if err != nil || cBefore["preflighting"] != 1 || cBefore["completed"] != 1 {
		t.Fatalf("initial CountsTx: %v %v", cBefore, err)
	}

	// Concurrently transition j0 -> completed and pump the projection on the writer.
	views["j0"] = JobView{ID: "j0", Batch: "b1", State: "completed", Version: 2, Ordinal: 0}
	wtx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wtx.Emit(store.Event{Type: "JobStateChanged", Subject: kernel.ArtifactRef{Kind: "job", ID: "j0", Version: 2}})
	if err := wtx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n, err := proj.Pump(ctx, 100); err != nil || n != 1 {
		t.Fatalf("concurrent Pump: n=%d err=%v", n, err)
	}

	// Inside the same read-only transaction, MembersTx MUST still agree with cBefore (no skew).
	members, err := proj.MembersTx(rtx, "b1", -1, "", 10)
	if err != nil || len(members) != 2 {
		t.Fatalf("MembersTx in held snapshot: %+v %v", members, err)
	}
	if members[0].ID != "j0" || members[0].State != "preflighting" {
		t.Fatalf("snapshot skew: CountsTx saw preflighting=1, MembersTx saw %+v", members[0])
	}

	// A new read outside rtx observes the pumped state (completed=2).
	cAfter, err := proj.Counts(ctx, "b1")
	if err != nil || cAfter["completed"] != 2 || cAfter["preflighting"] != 0 {
		t.Fatalf("fresh Counts after Pump: %v %v", cAfter, err)
	}
}
