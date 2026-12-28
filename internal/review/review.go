package review

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jorben/tacet/internal/findings"
	"github.com/jorben/tacet/internal/kernel"
	"github.com/jorben/tacet/internal/store"
)

var errNoRows = sql.ErrNoRows

var (
	ErrInvalid      = errors.New("REVIEW_INVALID")
	ErrScopeChanged = errors.New("SCOPE_CHANGED")
	ErrNotFound     = errors.New("REVIEW_DECISION_NOT_FOUND")
	ErrStore        = errors.New("REVIEW_STORE_FAILED")
)

// Module owns the decision tables. Members are references and position facts of
// findings, never text or values.
func Module() store.Module {
	return store.Module{Name: "review", Prefix: "review_", Migrations: []store.Migration{{Version: 1, SQL: []string{
		`CREATE TABLE review_decision(id TEXT PRIMARY KEY, request TEXT NOT NULL UNIQUE, batch TEXT NOT NULL,
			kind TEXT NOT NULL CHECK(kind IN ('item','bulk')), keep INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('pending','committed')),
			seq INTEGER, revokes TEXT, members INTEGER NOT NULL DEFAULT 0)`,
		`CREATE INDEX review_decision_revokes ON review_decision(revokes)`,
		`CREATE TABLE review_member(decision TEXT NOT NULL REFERENCES review_decision(id), finding INTEGER NOT NULL, job TEXT NOT NULL,
			unit TEXT NOT NULL, text_version INTEGER NOT NULL, start INTEGER NOT NULL, stop INTEGER NOT NULL, category TEXT NOT NULL,
			result INTEGER NOT NULL, PRIMARY KEY(decision, finding))`,
		`CREATE INDEX review_member_target ON review_member(job, unit, start, stop)`,
		`CREATE TABLE review_version(job TEXT PRIMARY KEY, version INTEGER NOT NULL)`,
		`CREATE TABLE review_position(key TEXT PRIMARY KEY, filter TEXT NOT NULL, grp TEXT NOT NULL, cursor TEXT NOT NULL)`,
	}}, {Version: 2, SQL: []string{
		`CREATE TABLE review_terms(batch TEXT NOT NULL, version INTEGER NOT NULL, request TEXT NOT NULL UNIQUE, blob BLOB NOT NULL, count INTEGER NOT NULL,
			PRIMARY KEY(batch, version))`,
	}}, {Version: 3, SQL: []string{
		// Every decision asks for the next sequence number, inside a commit that holds the workspace lock for a whole
		// file's list: without this, that query reads the table and the commit grows with the square of the list.
		`CREATE INDEX review_decision_seq ON review_decision(seq)`,
	}}, {Version: 4, SQL: []string{
		// Decisions written together by one user action share an action key so UndoLast revokes the whole action atomically.
		`ALTER TABLE review_decision ADD COLUMN action TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX review_decision_action ON review_decision(action)`,
	}}}}
}

// Commit is workspace.Commit; review may import neither workspace nor jobs.
type Commit func(ctx context.Context, fn func(store.Tx) error) error

// DefaultChunk is how many members one write commit carries.
const DefaultChunk = 200

type Service struct {
	// Terms encrypts a batch's supplement terms (the batch key, keys.Batch). Without
	// it the term functions refuse to run: terms are user text and are never stored plain.
	Terms    TermCipher
	Commit   Commit
	Findings *findings.Repository
	Chunk    int // members per commit; 0 means DefaultChunk (at most findings.MaxPage)
}

func (s *Service) chunk() int {
	if s.Chunk <= 0 || s.Chunk > findings.MaxPage {
		return min(DefaultChunk, findings.MaxPage)
	}
	return s.Chunk
}

func (s *Service) ok() bool { return s != nil && s.Commit != nil && s.Findings != nil }

// In is this service with its commits joined to tx: what it writes stands or falls with the rest of the caller's
// commit. Only for the calls that write in one commit; DecideBulk works outside it (MD-11).
func (s *Service) In(tx store.Tx) *Service {
	joined := *s
	joined.Commit = func(_ context.Context, write func(store.Tx) error) error { return write(tx) }
	return &joined
}

func scope(tx store.Tx) (*store.Txn, *store.Scope, error) {
	t, err := store.InTransaction(tx)
	if err != nil {
		return nil, nil, err
	}
	sc, err := t.Module("review")
	return t, sc, err
}

func newID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", ErrStore
	}
	return "dec_" + hex.EncodeToString(b), nil
}

func validRequest(r string) bool { return r != "" && len(r) <= 128 }

// Version is the job's decision version: it rises on every committed decision
// or revocation that touches the job, and the disposition stage commits only
// against the version it read (module design 7.1).
func Version(tx store.Tx, job string) (uint64, error) {
	t, _, err := scope(tx)
	if err != nil {
		return 0, err
	}
	var v uint64
	switch err = t.QueryRow("SELECT version FROM review_version WHERE job=?", job).Scan(&v); {
	case errors.Is(err, sql.ErrNoRows):
		return 0, nil
	case err != nil:
		return 0, err
	}
	return v, nil
}

func bump(tx store.Tx, t *store.Txn, sc *store.Scope, jobs []string) error {
	for _, job := range jobs {
		if _, err := sc.Exec(`INSERT INTO review_version(job, version) VALUES(?,1) ON CONFLICT(job) DO UPDATE SET version=version+1`, job); err != nil {
			return err
		}
		var v uint64
		if err := t.QueryRow("SELECT version FROM review_version WHERE job=?", job).Scan(&v); err != nil {
			return err
		}
		tx.Emit(store.Event{Type: "DecisionsChanged", Subject: kernel.ArtifactRef{Kind: "decisions", ID: job, Version: v}})
	}
	return nil
}

const nextSeqQuery = "SELECT MAX(seq) FROM review_decision"

func nextSeq(t *store.Txn) (int64, error) {
	var n sql.NullInt64
	if err := t.QueryRow(nextSeqQuery).Scan(&n); err != nil {
		return 0, err
	}
	return n.Int64 + 1, nil
}

func jobsOf(t *store.Txn, decision string) ([]string, error) {
	rows, err := t.Query("SELECT DISTINCT job FROM review_member WHERE decision=? ORDER BY job", decision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var j string
		if err = rows.Scan(&j); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func insertMember(t *store.Txn, sc *store.Scope, decision string, f findings.Finding, result uint64) error {
	_, err := sc.Exec(`INSERT INTO review_member(decision, finding, job, unit, text_version, start, stop, category, result) VALUES(?,?,?,?,?,?,?,?,?)`,
		decision, f.ID, f.Job, f.Unit, f.TextVersion, f.Start, f.End, f.Category, result)
	return err
}

// ItemRequest is one decision on one finding.
type ItemRequest struct {
	Request string // idempotency key: a retried request returns the same decision
	Batch   string
	Job     string
	Finding int64
	Keep    bool // false: redact
	// Action optionally groups decisions created by one user action so UndoLast revokes them together.
	Action string
}

// ItemDecision is one finding's keep/redact choice inside a multi-item action.
type ItemDecision struct {
	Finding int64
	Keep    bool
}

// FindingState is the effective decision on one finding after an undo ("keep", "redact", or "" for none).
type FindingState struct {
	ID       int64
	Decision string
}

// UndoResult reports what UndoLast reverted for a job.
type UndoResult struct {
	Undone    bool
	Manual    bool           // a manual finding was withdrawn (caller should reload units)
	Remaining int            // remaining undoable actions on this job
	Findings  []FindingState // effective decisions of affected findings after the undo
}

// DecideItem commits a single human decision (FR-14, highest priority).
func (s *Service) DecideItem(ctx context.Context, r ItemRequest) (string, error) {
	if !s.ok() || !validRequest(r.Request) || r.Batch == "" || r.Job == "" || r.Finding < 1 {
		return "", ErrInvalid
	}
	var id string
	err := s.Commit(ctx, func(tx store.Tx) error {
		var err error
		id, err = s.decideItem(tx, r)
		return err
	})
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) {
		return "", err
	}
	if err != nil {
		return "", ErrStore
	}
	return id, nil
}

func (s *Service) decideItem(tx store.Tx, r ItemRequest) (string, error) {
	t, sc, err := scope(tx)
	if err != nil {
		return "", err
	}
	var existing string
	if t.QueryRow("SELECT id FROM review_decision WHERE request=?", r.Request).Scan(&existing) == nil {
		return existing, nil
	}
	got, err := s.Findings.ByIDs(tx, r.Job, []int64{r.Finding})
	if err != nil {
		return "", err
	}
	if len(got) != 1 {
		return "", ErrNotFound
	}
	result, err := s.Findings.ResultVersion(tx, r.Job)
	if err != nil {
		return "", err
	}
	seq, err := nextSeq(t)
	if err != nil {
		return "", err
	}
	id, err := newID()
	if err != nil {
		return "", err
	}
	if _, err = sc.Exec(`INSERT INTO review_decision(id, request, batch, kind, keep, state, seq, members, action) VALUES(?,?,?,'item',?,'committed',?,1,?)`,
		id, r.Request, r.Batch, boolInt(r.Keep), seq, r.Action); err != nil {
		return "", err
	}
	if err = insertMember(t, sc, id, got[0], result); err != nil {
		return "", err
	}
	return id, bump(tx, t, sc, []string{r.Job})
}

// DecideItems commits one or more single-file decisions as one atomic undoable action in a single
// commit, bumping the job's decision version once. A retried request returns the existing decision ids.
func (s *Service) DecideItems(ctx context.Context, batch, job, request string, items []ItemDecision) ([]string, error) {
	if !s.ok() || !validRequest(request) || len(request) > 110 || batch == "" || job == "" || len(items) == 0 {
		return nil, ErrInvalid
	}
	for _, it := range items {
		if it.Finding < 1 {
			return nil, ErrInvalid
		}
	}
	var ids []string
	err := s.Commit(ctx, func(tx store.Tx) error {
		var err error
		ids, err = s.decideItems(tx, batch, job, request, items)
		return err
	})
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if err != nil {
		return nil, ErrStore
	}
	return ids, nil
}

func (s *Service) decideItems(tx store.Tx, batch, job, request string, items []ItemDecision) ([]string, error) {
	t, sc, err := scope(tx)
	if err != nil {
		return nil, err
	}
	rows, err := t.Query(`SELECT id FROM review_decision WHERE action=? AND state='committed' AND revokes IS NULL ORDER BY seq`, request)
	if err != nil {
		return nil, err
	}
	var existing []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		existing = append(existing, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(existing) > 0 {
		return existing, nil
	}
	uniq := make([]int64, 0, len(items))
	seen := make(map[int64]bool, len(items))
	for _, it := range items {
		if !seen[it.Finding] {
			seen[it.Finding] = true
			uniq = append(uniq, it.Finding)
		}
	}
	byID := make(map[int64]findings.Finding, len(uniq))
	for rem := uniq; len(rem) > 0; {
		n := min(len(rem), findings.MaxPage)
		got, err := s.Findings.ByIDs(tx, job, rem[:n])
		if err != nil {
			return nil, err
		}
		for _, f := range got {
			byID[f.ID] = f
		}
		rem = rem[n:]
	}
	if len(byID) != len(uniq) {
		return nil, ErrNotFound
	}
	result, err := s.Findings.ResultVersion(tx, job)
	if err != nil {
		return nil, err
	}
	seq, err := nextSeq(t)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(items))
	for i, it := range items {
		id, err := newID()
		if err != nil {
			return nil, err
		}
		req := fmt.Sprintf("%s_%d", request, i)
		if _, err = sc.Exec(`INSERT INTO review_decision(id, request, batch, kind, keep, state, seq, members, action) VALUES(?,?,?,'item',?,'committed',?,1,?)`,
			id, req, batch, boolInt(it.Keep), seq+int64(i), request); err != nil {
			return nil, err
		}
		if err = insertMember(t, sc, id, byID[it.Finding], result); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, bump(tx, t, sc, []string{job})
}

// UndoLast revokes the latest active decision action scoped to job (or withdraws the latest manual
// redaction when that was the last action) and returns the post-undo state of affected findings.
// Returns ErrNotFound when no undoable decision exists on job.
func (s *Service) UndoLast(ctx context.Context, request, job string) (UndoResult, error) {
	if !s.ok() || !validRequest(request) || len(request) > 110 || job == "" {
		return UndoResult{}, ErrInvalid
	}
	var out UndoResult
	err := s.Commit(ctx, func(tx store.Tx) error {
		var err error
		out, err = s.undoLast(tx, request, job)
		return err
	})
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) {
		return UndoResult{}, err
	}
	if err != nil {
		return UndoResult{}, ErrStore
	}
	return out, nil
}

func (s *Service) undoLast(tx store.Tx, request, job string) (UndoResult, error) {
	t, sc, err := scope(tx)
	if err != nil {
		return UndoResult{}, err
	}
	var dup int
	if err = t.QueryRow(`SELECT COUNT(*) FROM review_decision WHERE request=? OR request=?`, request, request+":0").Scan(&dup); err != nil {
		return UndoResult{}, err
	}
	if dup > 0 {
		rem, err := countUndoable(t, job)
		return UndoResult{Undone: false, Remaining: rem}, err
	}
	var topID, action, decReq string
	err = t.QueryRow(`SELECT d.id, d.action, d.request
		FROM review_decision d
		JOIN review_member m ON m.decision=d.id
		WHERE m.job=? AND d.state='committed' AND d.revokes IS NULL
		AND NOT EXISTS (SELECT 1 FROM review_decision r WHERE r.revokes=d.id AND r.state='committed')
		AND (d.kind='item' OR NOT EXISTS (SELECT 1 FROM review_member m2 WHERE m2.decision=d.id AND m2.job!=?))
		ORDER BY d.seq DESC LIMIT 1`, job, job).Scan(&topID, &action, &decReq)
	if errors.Is(err, sql.ErrNoRows) {
		return UndoResult{}, ErrNotFound
	}
	if err != nil {
		return UndoResult{}, err
	}
	// If the latest decision was created by AddManual and its manual finding is still live, withdraw it.
	if action == "" && strings.HasPrefix(decReq, "manual:") {
		var fid int64
		if err = t.QueryRow(`SELECT finding FROM review_member WHERE decision=? AND job=? LIMIT 1`, topID, job).Scan(&fid); err != nil {
			return UndoResult{}, err
		}
		got, err := s.Findings.ByIDs(tx, job, []int64{fid})
		if err != nil {
			return UndoResult{}, err
		}
		if len(got) == 1 && got[0].Source == kernel.SourceManual {
			activeIDs, err := activeDecisionsForFinding(t, job, fid)
			if err != nil {
				return UndoResult{}, err
			}
			if _, err = s.Findings.WithdrawManual(tx, job, fid); err != nil {
				return UndoResult{}, err
			}
			if err = revokeBatchIn(tx, t, sc, request, activeIDs, []string{job}); err != nil {
				return UndoResult{}, err
			}
			rem, err := countUndoable(t, job)
			return UndoResult{Undone: true, Manual: true, Remaining: rem}, err
		}
	}
	var toRevoke []string
	if action != "" {
		rows, err := t.Query(`SELECT DISTINCT d.id FROM review_decision d
			JOIN review_member m ON m.decision=d.id
			WHERE m.job=? AND d.action=? AND d.state='committed' AND d.revokes IS NULL
			AND NOT EXISTS (SELECT 1 FROM review_decision r WHERE r.revokes=d.id AND r.state='committed')
			ORDER BY d.seq DESC`, job, action)
		if err != nil {
			return UndoResult{}, err
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return UndoResult{}, err
			}
			toRevoke = append(toRevoke, id)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return UndoResult{}, err
		}
		rows.Close()
	} else {
		toRevoke = []string{topID}
	}
	fids, err := memberFindings(t, job, toRevoke)
	if err != nil {
		return UndoResult{}, err
	}
	if err = revokeBatchIn(tx, t, sc, request, toRevoke, []string{job}); err != nil {
		return UndoResult{}, err
	}
	states, err := s.findingStates(tx, job, fids)
	if err != nil {
		return UndoResult{}, err
	}
	rem, err := countUndoable(t, job)
	return UndoResult{Undone: true, Remaining: rem, Findings: states}, err
}

func activeDecisionsForFinding(t *store.Txn, job string, finding int64) ([]string, error) {
	rows, err := t.Query(`SELECT d.id FROM review_decision d JOIN review_member m ON m.decision=d.id
		WHERE m.finding=? AND m.job=? AND d.state='committed' AND d.revokes IS NULL
		AND NOT EXISTS (SELECT 1 FROM review_decision r WHERE r.revokes=d.id AND r.state='committed')
		ORDER BY d.seq DESC`, finding, job)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func memberFindings(t *store.Txn, job string, decisions []string) ([]int64, error) {
	seen := map[int64]bool{}
	var out []int64
	for len(decisions) > 0 {
		n := min(len(decisions), 400)
		args := []any{job}
		for _, d := range decisions[:n] {
			args = append(args, d)
		}
		rows, err := t.Query(`SELECT DISTINCT finding FROM review_member WHERE job=? AND decision IN (?`+strings.Repeat(",?", n-1)+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var fid int64
			if err = rows.Scan(&fid); err != nil {
				rows.Close()
				return nil, err
			}
			if !seen[fid] {
				seen[fid] = true
				out = append(out, fid)
			}
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		decisions = decisions[n:]
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func (s *Service) findingStates(tx store.Tx, job string, fids []int64) ([]FindingState, error) {
	if len(fids) == 0 {
		return nil, nil
	}
	var fs []findings.Finding
	for rem := fids; len(rem) > 0; {
		n := min(len(rem), findings.MaxPage)
		got, err := s.Findings.ByIDs(tx, job, rem[:n])
		if err != nil {
			return nil, err
		}
		fs = append(fs, got...)
		rem = rem[n:]
	}
	eff, err := Effective(tx, fs)
	if err != nil {
		return nil, err
	}
	out := make([]FindingState, 0, len(fids))
	for _, fid := range fids {
		dec := ""
		if a, ok := eff[fid]; ok {
			if a.Keep {
				dec = "keep"
			} else {
				dec = "redact"
			}
		}
		out = append(out, FindingState{ID: fid, Decision: dec})
	}
	return out, nil
}

func countUndoable(t *store.Txn, job string) (int, error) {
	var n int
	err := t.QueryRow(`SELECT COUNT(DISTINCT CASE WHEN d.action != '' THEN 'a:' || d.action ELSE 'd:' || d.id END)
		FROM review_decision d
		JOIN review_member m ON m.decision=d.id
		WHERE m.job=? AND d.state='committed' AND d.revokes IS NULL
		AND NOT EXISTS (SELECT 1 FROM review_decision r WHERE r.revokes=d.id AND r.state='committed')
		AND (d.kind='item' OR NOT EXISTS (SELECT 1 FROM review_member m2 WHERE m2.decision=d.id AND m2.job!=?))`, job, job).Scan(&n)
	return n, err
}

func revokeBatchIn(tx store.Tx, t *store.Txn, sc *store.Scope, request string, decisions, jobs []string) error {
	if len(decisions) == 0 {
		return nil
	}
	seq, err := nextSeq(t)
	if err != nil {
		return err
	}
	for i, decision := range decisions {
		req := request
		if len(decisions) > 1 {
			req = fmt.Sprintf("%s:%d", request, i)
		}
		id, err := newID()
		if err != nil {
			return err
		}
		if _, err = sc.Exec(`INSERT INTO review_decision(id, request, batch, kind, keep, state, seq, revokes, members)
			SELECT ?, ?, batch, kind, keep, 'committed', ?, id, 0 FROM review_decision WHERE id=?`, id, req, seq+int64(i), decision); err != nil {
			return err
		}
	}
	return bump(tx, t, sc, jobs)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Revoke records that a decision no longer applies. History is kept: the
// revocation is a new record that names the original and copies no members
// (PF-14). Revoking twice is a no-op, so a retried undo changes nothing.
func (s *Service) Revoke(ctx context.Context, request, decision string) error {
	if !s.ok() || !validRequest(request) || decision == "" {
		return ErrInvalid
	}
	err := s.Commit(ctx, func(tx store.Tx) error { return revokeIn(tx, request, decision) })
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) {
		return err
	}
	if err != nil {
		return ErrStore
	}
	return nil
}

// DropPending removes decisions that never reached "committed", after a crash
// or an abandoned bulk request (MD-11). Readers ignore them meanwhile.
func (s *Service) DropPending(ctx context.Context) (int, error) {
	if !s.ok() {
		return 0, ErrInvalid
	}
	n := 0
	err := s.Commit(ctx, func(tx store.Tx) error {
		t, sc, err := scope(tx)
		if err != nil {
			return err
		}
		if _, err = sc.Exec("DELETE FROM review_member WHERE decision IN (SELECT id FROM review_decision WHERE state='pending')"); err != nil {
			return err
		}
		return t.QueryRow("SELECT COUNT(*) FROM review_decision WHERE state='pending'").Scan(&n)
	})
	if err != nil {
		return 0, ErrStore
	}
	err = s.Commit(ctx, func(tx store.Tx) error {
		_, sc, err := scope(tx)
		if err != nil {
			return err
		}
		_, err = sc.Exec("DELETE FROM review_decision WHERE state='pending'")
		return err
	})
	if err != nil {
		return 0, ErrStore
	}
	return n, nil
}

// Purge deletes everything review holds for a job (retention). A bulk decision
// that spans several jobs loses only this job's members.
func Purge(tx store.Tx, job string) error {
	if job == "" {
		return ErrInvalid
	}
	_, sc, err := scope(tx)
	if err != nil {
		return err
	}
	for _, q := range []string{
		"DELETE FROM review_member WHERE job=?",
		"DELETE FROM review_version WHERE job=?",
	} {
		if _, err = sc.Exec(q, job); err != nil {
			return err
		}
	}
	return nil
}

// revokeIn is Revoke inside the caller's commit.
func revokeIn(tx store.Tx, request, decision string) error {
	t, sc, err := scope(tx)
	if err != nil {
		return err
	}
	var kind, state string
	var keep int
	var revokes sql.NullString
	if err = t.QueryRow("SELECT kind, keep, state, revokes FROM review_decision WHERE id=?", decision).Scan(&kind, &keep, &state, &revokes); err != nil {
		return ErrNotFound
	}
	if state != "committed" || revokes.Valid {
		return ErrInvalid // pending decisions are dropped, revocations are not revoked
	}
	var n int
	if err = t.QueryRow("SELECT COUNT(*) FROM review_decision WHERE request=? OR (revokes=? AND state='committed')", request, decision).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	seq, err := nextSeq(t)
	if err != nil {
		return err
	}
	id, err := newID()
	if err != nil {
		return err
	}
	if _, err = sc.Exec(`INSERT INTO review_decision(id, request, batch, kind, keep, state, seq, revokes, members)
		SELECT ?, ?, batch, kind, keep, 'committed', ?, id, 0 FROM review_decision WHERE id=?`, id, request, seq, decision); err != nil {
		return err
	}
	jobs, err := jobsOf(t, decision)
	if err != nil {
		return err
	}
	return bump(tx, t, sc, jobs)
}
