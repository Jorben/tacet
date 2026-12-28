package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/jorben/tacet/internal/findings"
	"github.com/jorben/tacet/internal/host"
	"github.com/jorben/tacet/internal/jobs"
	"github.com/jorben/tacet/internal/kernel"
	"github.com/jorben/tacet/internal/preview"
	"github.com/jorben/tacet/internal/refs"
	"github.com/jorben/tacet/internal/review"
	"github.com/jorben/tacet/internal/store"
)

// ErrPreviewUnsupported says the file's format has no page preview.
var ErrPreviewUnsupported = errors.New("PREVIEW_UNSUPPORTED")

const (
	previewCacheEntries = 24
	previewCacheBytes   = 96 << 20
)

// previewState is what the engine keeps for page previews: which jobs have a preview
// running (for admission), the bounded cache of rendered pages, and bounded async
// prefetch of page+1. Pages live in memory only and are served once decrypted by
// the host, never written to a user-visible place.
type previewState struct {
	mu             sync.Mutex
	running        map[string]string // job -> attempt id of the preview in progress
	byKey          map[string]string // cache key -> token
	images         map[string]*cached
	order          []string // tokens, oldest first
	bytes          int
	pager          *preview.Pager
	jobLock        map[string]*sync.Mutex
	prefetchCtx    context.Context
	prefetchCancel context.CancelFunc
	prefetchSem    chan struct{}
	prefetching    map[string]struct{}
	prefetchClosed bool
	prefetchWG     sync.WaitGroup
}

type cached struct {
	key  string
	png  []byte
	page PagePreview
}

func newPreviewState() (*previewState, error) {
	p, err := preview.NewPager()
	if err != nil {
		return nil, err
	}
	pctx, pcancel := context.WithCancel(context.Background())
	return &previewState{
		running:        map[string]string{},
		byKey:          map[string]string{},
		images:         map[string]*cached{},
		pager:          p,
		jobLock:        map[string]*sync.Mutex{},
		prefetchCtx:    pctx,
		prefetchCancel: pcancel,
		prefetchSem:    make(chan struct{}, 1),
		prefetching:    map[string]struct{}{},
	}, nil
}

// stopPrefetch cancels any in-flight or queued page+1 prefetch and prevents new
// prefetch goroutines from starting. Safe to call multiple times or on nil.
func (p *previewState) stopPrefetch() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.prefetchClosed = true
	cancel := p.prefetchCancel
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// waitPrefetch blocks until all started prefetch goroutines have exited.
func (p *previewState) waitPrefetch() {
	if p == nil {
		return
	}
	p.prefetchWG.Wait()
}

// versions is the workspace's view of which attempt of a job is current. A page preview is
// not a stage, so it has no record of its own: while one runs and no stage of the job is
// running, it is the current attempt; a stage that starts, or any change of the job, makes
// it stale at once and the plugin's references stop being admitted.
type versions struct{ e *Engine }

func (v versions) Current(tx store.Tx, job string) (string, uint64, bool) {
	attempt, version, ok := v.e.jobs.Current(tx, job)
	if ok || v.e.pv == nil {
		return attempt, version, ok // a stage is running (or the job is unknown): that is the attempt
	}
	v.e.pv.mu.Lock()
	pv, running := v.e.pv.running[job]
	v.e.pv.mu.Unlock()
	if !running {
		return attempt, version, ok
	}
	j, err := v.e.jobs.Get(tx, job)
	if err != nil || j.AttemptID != "" {
		return attempt, version, ok
	}
	return pv, j.Version, true
}

func (p *previewState) lock(job string) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.jobLock[job]
	if !ok {
		m = &sync.Mutex{}
		p.jobLock[job] = m
	}
	return m
}

func (p *previewState) put(c *cached) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if tok, ok := p.byKey[c.key]; ok {
		return tok
	}
	var r [12]byte
	rand.Read(r[:])
	tok := hex.EncodeToString(r[:])
	p.images[tok], p.byKey[c.key] = c, tok
	p.order = append(p.order, tok)
	p.bytes += len(c.png)
	for len(p.order) > previewCacheEntries || (p.bytes > previewCacheBytes && len(p.order) > 1) {
		old := p.order[0]
		p.order = p.order[1:]
		if o := p.images[old]; o != nil {
			p.bytes -= len(o.png)
			delete(p.byKey, o.key)
			delete(p.images, old)
		}
	}
	return tok
}

// dropJob forgets the pages of one job (its data was cleaned).
func (p *previewState) dropJob(job string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	keep := p.order[:0]
	for _, tok := range p.order {
		if c := p.images[tok]; c != nil && c.page.Job == job {
			p.bytes -= len(c.png)
			delete(p.byKey, c.key)
			delete(p.images, tok)
			continue
		}
		keep = append(keep, tok)
	}
	p.order = keep
}

// PreviewImage returns a rendered page by the token PagePreview gave.
func (e *Engine) PreviewImage(token string) ([]byte, bool) {
	e.pv.mu.Lock()
	defer e.pv.mu.Unlock()
	c, ok := e.pv.images[token]
	if !ok {
		return nil, false
	}
	return c.png, true
}

func allowedPreviewDPI(d int) bool { return d == 72 || d == 100 || d == 150 }

// PagePreview renders one page of a file waiting for review or publication, with the place
// of every candidate on it. Only PDF has pages. On success it triggers a bounded
// background prefetch of page+1 (when within the page count) into the 96 MiB cache.
func (e *Engine) PagePreview(ctx context.Context, job string, page, dpi int) (PagePreview, error) {
	if page < 1 || page > 100000 {
		return PagePreview{}, ErrInvalid
	}
	if dpi == 0 {
		dpi = 100
	}
	if !allowedPreviewDPI(dpi) {
		return PagePreview{}, ErrInvalid
	}
	pp, err := e.renderPage(ctx, job, page, dpi)
	if err != nil {
		return PagePreview{}, err
	}
	if pp.Pages > 0 && page < pp.Pages {
		e.schedulePrefetch(job, page+1, dpi)
	}
	return pp, nil
}

// schedulePrefetch queues a bounded background render of page into e.pv's cache.
// At most one prefetch runs at a time across the engine, duplicate (job,page,dpi)
// requests are coalesced, and Close/CloseForSystem cancels and awaits it cleanly.
func (e *Engine) schedulePrefetch(job string, page, dpi int) {
	if e.pv == nil || page < 1 || page > 100000 {
		return
	}
	dedupe := fmt.Sprintf("%s|%d|%d", job, page, dpi)
	e.pv.mu.Lock()
	if e.pv.prefetchClosed {
		e.pv.mu.Unlock()
		return
	}
	if _, dup := e.pv.prefetching[dedupe]; dup {
		e.pv.mu.Unlock()
		return
	}
	e.pv.prefetching[dedupe] = struct{}{}
	pctx := e.pv.prefetchCtx
	e.pv.prefetchWG.Add(1)
	e.pv.mu.Unlock()

	go func() {
		defer e.pv.prefetchWG.Done()
		defer func() {
			e.pv.mu.Lock()
			delete(e.pv.prefetching, dedupe)
			e.pv.mu.Unlock()
		}()
		select {
		case e.pv.prefetchSem <- struct{}{}:
			defer func() { <-e.pv.prefetchSem }()
		case <-pctx.Done():
			return
		}
		if pctx.Err() != nil {
			return
		}
		_, _ = e.renderPage(pctx, job, page, dpi)
	}()
}

func (e *Engine) renderPage(ctx context.Context, job string, page, dpi int) (PagePreview, error) {
	mu := e.pv.lock(job)
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return PagePreview{}, err
	}

	var m Member
	var j jobs.Job
	var fs []findings.Finding
	var eff map[int64]review.Applied
	var units []unitRef
	if err := e.ws.Read(ctx, func(tx store.Tx) error {
		var err error
		if m, err = getMember(tx, job); err != nil {
			return ErrNotFound
		}
		if j, err = e.jobs.Get(tx, job); err != nil {
			return ErrNotFound
		}
		if j.Position.State != jobs.AwaitingReview && j.Position.State != jobs.ReadyToPublish {
			return fmt.Errorf("%w: the file is not waiting for review", ErrNotAllowed)
		}
		if m.Format != "pdf" {
			return ErrPreviewUnsupported
		}
		attempt, ok, err := e.units.Sealed(tx, job)
		if err != nil || !ok {
			return ErrNotReady
		}
		us, err := e.units.ByPart(tx, attempt, fmt.Sprintf("page/%d", page), 10000)
		if err != nil {
			return err
		}
		ids := make([]string, len(us))
		for i, u := range us {
			ids[i] = u.UnitID
			units = append(units, unitRef{id: u.UnitID, ordinal: u.Ordinal})
		}
		for from := int64(0); len(ids) > 0; {
			pg, err := e.fr.Page(tx, findings.Filter{Job: job, Units: ids}, from, findings.MaxPage)
			if err != nil {
				return err
			}
			if len(pg) == 0 {
				break
			}
			fs, from = append(fs, pg...), pg[len(pg)-1].ID
		}
		eff, err = review.Effective(tx, fs)
		return err
	}); err != nil {
		return PagePreview{}, err
	}
	ordinalOf := map[string]int{}
	for _, u := range units {
		ordinalOf[u.id] = u.ordinal
	}
	sort.Slice(fs, func(a, b int) bool { return fs[a].ID < fs[b].ID })
	marks := make([]preview.Mark, 0, len(fs))
	byMark := map[string]findings.Finding{}
	for _, f := range fs {
		id := fmt.Sprint(f.ID)
		marks = append(marks, preview.Mark{ID: id, Ordinal: ordinalOf[f.Unit], Start: f.Start, End: f.End})
		byMark[id] = f
	}
	if len(marks) > 4096 {
		marks = marks[:4096] // the page is still shown; the rest are not outlined
	}
	h := sha256.New()
	fmt.Fprint(h, job, "|", m.Input, "|", page, "|", dpi)
	for _, mk := range marks {
		fmt.Fprint(h, "|", mk.ID, ":", mk.Ordinal, ":", mk.Start, ":", mk.End)
	}
	key := hex.EncodeToString(h.Sum(nil))
	e.pv.mu.Lock()
	if tok, ok := e.pv.byKey[key]; ok {
		c := e.pv.images[tok]
		e.pv.mu.Unlock()
		out := c.page
		out.Image = tok
		out.Boxes = withDecisions(out.Boxes, byMark, eff)
		return out, nil
	}
	e.pv.mu.Unlock()

	attemptID := "pv_" + randomID()
	a := kernel.AttemptRef{JobID: job, AttemptID: attemptID, OwnerGeneration: e.ws.Generation(), JobVersion: j.Version}
	e.pv.mu.Lock()
	e.pv.running[job] = attemptID
	e.pv.mu.Unlock()
	defer func() {
		e.refs.Revoke(a)
		e.pv.mu.Lock()
		delete(e.pv.running, job)
		e.pv.mu.Unlock()
	}()
	in, err := e.refs.IssueRead(a, m.Input)
	if err != nil {
		return PagePreview{}, classifyPreview(err)
	}
	out, err := e.refs.IssueWrite(a, preview.MaxPNG)
	if err != nil {
		return PagePreview{}, classifyPreview(err)
	}
	files, wires, err := refs.Handoff(in, out)
	if err != nil {
		return PagePreview{}, classifyPreview(err)
	}
	plug, ok := e.plugins[m.Format]
	if !ok {
		return PagePreview{}, ErrPreviewUnsupported
	}
	rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	sess, release, err := e.formatSession(rctx, m.Format, plug, files, []host.ProxyBinding{
		{Handle: wires[0].Handle, File: files[0], Access: host.ProxyRead},
		{Handle: wires[1].Handle, File: files[1], Access: host.ProxyWrite},
	}, false)
	if err != nil {
		if ctx.Err() != nil {
			return PagePreview{}, ctx.Err()
		}
		return PagePreview{}, errors.New("PLUGIN_START_FAILED")
	}
	discard := true
	defer func() { release(discard) }()
	var png []byte
	res, err := e.pv.pager.Render(rctx, sess, a, wires[0], wires[1], page, dpi, marks, func() (int64, error) {
		var rerr error
		png, rerr = out.ReadBack(preview.MaxPNG)
		return int64(len(png)), rerr
	})
	if err != nil {
		return PagePreview{}, err
	}
	discard = rctx.Err() != nil
	pp := PagePreview{Job: job, Page: res.Page, Pages: res.Pages, Width: res.WidthPx, Height: res.HeightPx}
	for _, b := range res.Boxes {
		pp.Boxes = append(pp.Boxes, PreviewBox{Finding: mustInt(b.ID), Rect: b.Rect})
	}
	for _, u := range res.Unmapped {
		pp.Unmapped = append(pp.Unmapped, mustInt(u))
	}
	tok := e.pv.put(&cached{key: key, png: png, page: pp})
	pp.Image = tok
	pp.Boxes = withDecisions(pp.Boxes, byMark, eff)
	return pp, nil
}

type unitRef struct {
	id      string
	ordinal int
}

func withDecisions(boxes []PreviewBox, by map[string]findings.Finding, eff map[int64]review.Applied) []PreviewBox {
	out := make([]PreviewBox, len(boxes))
	for i, b := range boxes {
		b.Category = by[fmt.Sprint(b.Finding)].Category
		b.Decision = ""
		if a, ok := eff[b.Finding]; ok {
			b.Decision = "redact"
			if a.Keep {
				b.Decision = "keep"
			}
		}
		out[i] = b
	}
	return out
}

func mustInt(s string) int64 {
	var n int64
	fmt.Sscan(s, &n)
	return n
}

func randomID() string {
	var r [8]byte
	rand.Read(r[:])
	return hex.EncodeToString(r[:])
}

func classifyPreview(err error) error {
	switch {
	case errors.Is(err, refs.ErrQuota):
		return errors.New("RESOURCE_UNAVAILABLE")
	}
	return errors.New("PREVIEW_FAILED")
}
