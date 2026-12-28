//go:build darwin || windows

package workspace

import (
	"errors"
	"testing"
	"time"

	"github.com/jorben/tacet/internal/kernel"
	"github.com/jorben/tacet/internal/store"
)

func readTestRegistry(t *testing.T) *store.Registry {
	t.Helper()
	reg, err := store.NewRegistry(store.Module{
		Name:   "demo",
		Prefix: "demo_",
		Migrations: []store.Migration{{Version: 1, SQL: []string{
			`CREATE TABLE demo_item(id TEXT PRIMARY KEY, val TEXT NOT NULL)`,
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// TestManagedReadDoesNotContendWithWriteCommit proves that ws.Read executes on
// the WAL read-only pool without waiting on ws.Commit's write mutex.
func TestManagedReadDoesNotContendWithWriteCommit(t *testing.T) {
	ctx := t.Context()
	ws, err := OpenManaged(ctx, t.TempDir(), Managed{
		UserKey:  &userKey{},
		Registry: readTestRegistry(t),
		Create:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	if err := ws.Commit(ctx, func(tx store.Tx) error {
		t, err := store.InTransaction(tx)
		if err != nil {
			return err
		}
		sc, err := t.Module("demo")
		if err != nil {
			return err
		}
		_, err = sc.Exec(`INSERT INTO demo_item(id, val) VALUES('k1', 'v1')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	inWrite := make(chan struct{})
	releaseWrite := make(chan struct{})
	commitDone := make(chan error, 1)
	go func() {
		commitDone <- ws.Commit(ctx, func(tx store.Tx) error {
			t, err := store.InTransaction(tx)
			if err != nil {
				return err
			}
			sc, err := t.Module("demo")
			if err != nil {
				return err
			}
			if _, err = sc.Exec(`INSERT INTO demo_item(id, val) VALUES('k2', 'v2')`); err != nil {
				return err
			}
			close(inWrite)
			<-releaseWrite
			return nil
		})
	}()

	<-inWrite

	// While the writer holds ws.mu and an open WAL write transaction, ws.Read
	// must complete immediately and observe the last committed snapshot ('v1').
	readDone := make(chan error, 1)
	var got string
	go func() {
		readDone <- ws.Read(ctx, func(tx store.Tx) error {
			t, err := store.InTransaction(tx)
			if err != nil {
				return err
			}
			return t.QueryRow(`SELECT val FROM demo_item WHERE id='k1'`).Scan(&got)
		})
	}()

	select {
	case err := <-readDone:
		if err != nil {
			close(releaseWrite)
			t.Fatalf("ws.Read during active ws.Commit failed: %v", err)
		}
		if got != "v1" {
			close(releaseWrite)
			t.Fatalf("ws.Read got %q, want v1", got)
		}
	case <-time.After(3 * time.Second):
		close(releaseWrite)
		t.Fatal("ws.Read blocked on ws.Commit (write mutex contention)")
	}

	close(releaseWrite)
	if err := <-commitDone; err != nil {
		t.Fatalf("ws.Commit failed: %v", err)
	}
}

func TestManagedReadRefusesWrites(t *testing.T) {
	ctx := t.Context()
	ws, err := OpenManaged(ctx, t.TempDir(), Managed{
		UserKey:  &userKey{},
		Registry: readTestRegistry(t),
		Create:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	err = ws.Read(ctx, func(tx store.Tx) error {
		txn, err := store.InTransaction(tx)
		if err != nil {
			return err
		}
		sc, err := txn.Module("demo")
		if err != nil {
			return err
		}
		_, err = sc.Exec(`INSERT INTO demo_item(id, val) VALUES('bad', 'nope')`)
		return err
	})
	if !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("expected ErrReadOnly on write inside ws.Read, got %v", err)
	}

	// Verify OutboxGeneration bumps only on committed emits.
	before := ws.DB().OutboxGeneration()
	if err := ws.Commit(ctx, func(tx store.Tx) error {
		tx.Emit(store.Event{Type: "JobStateChanged", Subject: kernel.ArtifactRef{Kind: "job", ID: "j1", Version: 1}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if after := ws.DB().OutboxGeneration(); after <= before {
		t.Fatalf("OutboxGeneration did not advance: before=%d after=%d", before, after)
	}
}

func TestCloseWaitsForInFlightRead(t *testing.T) {
	ctx := t.Context()
	ws, err := OpenManaged(ctx, t.TempDir(), Managed{
		UserKey:  &userKey{},
		Registry: readTestRegistry(t),
		Create:   true,
	})
	if err != nil {
		t.Fatal(err)
	}

	inRead := make(chan struct{})
	releaseRead := make(chan struct{})
	readErr := make(chan error, 1)
	go func() {
		readErr <- ws.Read(ctx, func(tx store.Tx) error {
			close(inRead)
			<-releaseRead
			txn, err := store.InTransaction(tx)
			if err != nil {
				return err
			}
			var n int
			return txn.QueryRow(`SELECT count(*) FROM demo_item`).Scan(&n)
		})
	}()
	<-inRead

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- ws.Close()
	}()

	select {
	case err := <-closeDone:
		close(releaseRead)
		t.Fatalf("Close returned before in-flight Read finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseRead)
	if err := <-readErr; err != nil {
		t.Fatalf("in-flight Read failed: %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := ws.Read(ctx, func(store.Tx) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("Read after Close: got %v, want ErrClosed", err)
	}
}
