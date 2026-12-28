package nativefmt

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"github.com/jorben/tacet/internal/host"
	"github.com/jorben/tacet/internal/store"
)

type pipePair struct {
	r    *io.PipeReader
	w    *io.PipeWriter
	once sync.Once
}

func (p *pipePair) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipePair) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipePair) Close() error {
	p.once.Do(func() {
		_ = p.r.Close()
		_ = p.w.Close()
	})
	return nil
}

// NewSession starts an in-process *host.Session backed by driver and the
// caller's resource files (matching host.Spec.ExtraFiles handle numbering 3, 4, ...).
//
// This lets every existing stage module (preflight.PluginProber,
// extract.Pipeline, export.Service, validate.Service) use nativefmt directly
// through the exact JSON-RPC 2.0 format protocol with zero Python subprocess
// overhead while strictly preserving AR-01.
//
// The returned close function stops the in-process protocol loop and closes
// the session; always defer it.
func NewSession(ctx context.Context, driver FormatDriver, files []*os.File, ownerGeneration uint64) (*host.Session, func(), error) {
	if driver == nil || ownerGeneration == 0 {
		return nil, nil, ErrProtocolInvalid
	}
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	clientTransport := &pipePair{r: s2cR, w: c2sW}
	serverTransport := &pipePair{r: c2sR, w: s2cW}

	srv := &inprocServer{
		driver:    driver,
		files:     append([]*os.File(nil), files...),
		transport: serverTransport,
		done:      make(chan struct{}),
	}
	go srv.run()

	sess, err := host.NewSession(clientTransport)
	if err != nil {
		_ = clientTransport.Close()
		_ = serverTransport.Close()
		<-srv.done
		return nil, nil, err
	}
	if err := sess.Initialize(ctx, driver.ID(), driver.Version(), ownerGeneration); err != nil {
		_ = sess.Close()
		_ = serverTransport.Close()
		<-srv.done
		return nil, nil, err
	}

	var closeOnce sync.Once
	closeFn := func() {
		closeOnce.Do(func() {
			_ = sess.Close()
			_ = serverTransport.Close()
			<-srv.done
		})
	}
	return sess, closeFn, nil
}

type inprocServer struct {
	driver    FormatDriver
	files     []*os.File
	transport *pipePair
	sendMu    sync.Mutex
	done      chan struct{}
}

type wireRef struct {
	Ref        string `json:"ref"`
	Mode       string `json:"mode"`
	Handle     int    `json:"handle"`
	Encryption *struct {
		Version    int    `json:"version"`
		ResourceID string `json:"resource_id"`
		KeyHex     string `json:"key_hex"`
	} `json:"encryption"`
}

func (s *inprocServer) send(msg any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	defer clear(body)
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return host.WriteFrame(s.transport, body)
}

func (s *inprocServer) run() {
	defer close(s.done)
	defer s.transport.Close()

	type rpcMsg struct {
		ID     uint64          `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}

	var (
		taskMu     sync.Mutex
		taskCancel context.CancelFunc
		creditCh   chan struct{}
		wg         sync.WaitGroup
		ownerGen   uint64
	)

	defer func() {
		taskMu.Lock()
		if taskCancel != nil {
			taskCancel()
		}
		taskMu.Unlock()
		wg.Wait()
	}()

	for {
		raw, err := host.ReadFrame(s.transport)
		if err != nil {
			return
		}
		var msg rpcMsg
		if json.Unmarshal(raw, &msg) != nil {
			return
		}
		clear(raw)

		switch msg.Method {
		case "initialize":
			var p struct {
				OwnerGeneration uint64 `json:"owner_generation"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			ownerGen = p.OwnerGeneration
			if err := s.send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"protocol":     "1.0",
					"plugin":       map[string]string{"id": s.driver.ID(), "version": s.driver.Version()},
					"roles":        []string{"format"},
					"capabilities": map[string]bool{},
				},
			}); err != nil {
				return
			}

		case "health":
			if err := s.send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  map[string]string{"status": "ready"},
			}); err != nil {
				return
			}

		case "stream.credit":
			taskMu.Lock()
			ch := creditCh
			taskMu.Unlock()
			if ch != nil {
				select {
				case ch <- struct{}{}:
				default:
				}
			}

		case "task.cancel":
			taskMu.Lock()
			if taskCancel != nil {
				taskCancel()
			}
			taskMu.Unlock()

		case "format.probe", "format.extract", "format.write", "format.validate":
			tctx, cancel := context.WithCancel(context.Background())
			ch := make(chan struct{}, 1)
			taskMu.Lock()
			taskCancel = cancel
			creditCh = ch
			taskMu.Unlock()

			wg.Add(1)
			go func(id uint64, method string, params json.RawMessage) {
				defer wg.Done()
				defer cancel()
				releaseSlot := func() {
					taskMu.Lock()
					if creditCh == ch {
						taskCancel = nil
						creditCh = nil
					}
					taskMu.Unlock()
				}
				defer releaseSlot()
				s.execTask(tctx, id, method, params, ownerGen, ch, releaseSlot)
			}(msg.ID, msg.Method, msg.Params)

		default:
			if msg.ID != 0 {
				_ = s.send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"error": map[string]any{
						"code":    -32000,
						"message": "Plugin request failed",
						"data":    map[string]any{"code": "METHOD_UNSUPPORTED", "retry": "none"},
					},
				})
			}
		}
	}
}

func (s *inprocServer) openRead(ref wireRef) (io.ReadSeeker, func(), error) {
	idx := ref.Handle - 3
	if ref.Mode != "read" || idx < 0 || idx >= len(s.files) || s.files[idx] == nil {
		return nil, nil, ErrProtocolInvalid
	}
	f := s.files[idx]
	info, err := f.Stat()
	if err != nil {
		return nil, nil, ErrInputCorrupt
	}
	if ref.Encryption != nil {
		key, err := hex.DecodeString(ref.Encryption.KeyHex)
		if err != nil {
			return nil, nil, ErrProtocolInvalid
		}
		rr, err := store.OpenResource(f, info.Size(), key, ref.Encryption.ResourceID)
		clear(key)
		if err != nil {
			return nil, nil, ErrInputCorrupt
		}
		sr := io.NewSectionReader(rr, 0, rr.Size())
		return sr, func() { _ = rr.Close() }, nil
	}
	sr := io.NewSectionReader(f, 0, info.Size())
	return sr, func() {}, nil
}

func (s *inprocServer) openWrite(ref wireRef, limit uint64) (io.WriteCloser, error) {
	idx := ref.Handle - 3
	if ref.Mode != "write" || ref.Encryption == nil || idx < 0 || idx >= len(s.files) || s.files[idx] == nil {
		return nil, ErrProtocolInvalid
	}
	key, err := hex.DecodeString(ref.Encryption.KeyHex)
	if err != nil {
		return nil, ErrProtocolInvalid
	}
	defer clear(key)
	w, err := store.NewResourceWriter(s.files[idx], key, ref.Encryption.ResourceID, limit)
	if err != nil {
		return nil, ErrProtocolInvalid
	}
	return w, nil
}

func (s *inprocServer) execTask(ctx context.Context, id uint64, method string, rawParams json.RawMessage, ownerGen uint64, creditCh <-chan struct{}, releaseSlot func()) {
	var hdr struct {
		OwnerGeneration uint64 `json:"owner_generation"`
		DeadlineMS      int64  `json:"deadline_ms"`
		Stream          struct {
			ID string `json:"id"`
		} `json:"stream"`
		Input     wireRef `json:"input"`
		Plan      wireRef `json:"plan"`
		Candidate wireRef `json:"candidate"`
	}
	if json.Unmarshal(rawParams, &hdr) != nil || hdr.OwnerGeneration != ownerGen || hdr.Stream.ID == "" {
		releaseSlot()
		_ = s.sendEnd(id, hdr.Stream.ID, 0, "failed", "PROTOCOL_INVALID")
		return
	}
	if hdr.DeadlineMS > 0 {
		var dlCancel context.CancelFunc
		ctx, dlCancel = context.WithTimeout(ctx, time.Duration(hdr.DeadlineMS)*time.Millisecond)
		defer dlCancel()
	}

	var seq uint64
	emitRaw := func(item any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		seq++
		if err := s.send(map[string]any{
			"jsonrpc": "2.0",
			"method":  "stream.item",
			"params": map[string]any{
				"stream": hdr.Stream.ID,
				"seq":    seq,
				"item":   item,
			},
		}); err != nil {
			return err
		}
		// Wait for host credit ack (host grants items=1 per item).
		select {
		case <-creditCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	var err error
	switch method {
	case "format.probe":
		var src io.ReadSeeker
		var closeSrc func()
		src, closeSrc, err = s.openRead(hdr.Input)
		if err == nil {
			defer closeSrc()
			var res ProbeResult
			res, err = s.driver.Probe(ctx, src)
			if err == nil {
				err = emitRaw(res)
			}
		}

	case "format.extract":
		var src io.ReadSeeker
		var closeSrc func()
		src, closeSrc, err = s.openRead(hdr.Input)
		if err == nil {
			defer closeSrc()
			err = s.driver.Extract(ctx, src, func(it ExtractItem) error { return emitRaw(it) })
		}

	case "format.write":
		var planSrc io.ReadSeeker
		var closePlan func()
		planSrc, closePlan, err = s.openRead(hdr.Plan)
		if err == nil {
			var ops []Op
			ops, err = ParsePlan(planSrc)
			closePlan()
			if err == nil {
				var src io.ReadSeeker
				var closeSrc func()
				src, closeSrc, err = s.openRead(hdr.Input)
				if err == nil {
					defer closeSrc()
					var dst io.WriteCloser
					dst, err = s.openWrite(hdr.Candidate, 8<<30)
					if err == nil {
						werr := s.driver.Write(ctx, src, ops, dst, func(it WriteItem) error { return emitRaw(it) })
						cerr := dst.Close()
						if werr != nil {
							err = werr
						} else if cerr != nil {
							err = cerr
						}
					}
				}
			}
		}

	case "format.validate":
		var planSrc io.ReadSeeker
		var closePlan func()
		planSrc, closePlan, err = s.openRead(hdr.Plan)
		if err == nil {
			var ops []Op
			ops, err = ParsePlan(planSrc)
			closePlan()
			if err == nil {
				var src, cand io.ReadSeeker
				var closeSrc, closeCand func()
				src, closeSrc, err = s.openRead(hdr.Input)
				if err == nil {
					defer closeSrc()
					cand, closeCand, err = s.openRead(hdr.Candidate)
					if err == nil {
						defer closeCand()
						err = s.driver.Validate(ctx, src, cand, ops, func(it ValidateItem) error { return emitRaw(it) })
					}
				}
			}
		}
	}

	// Release the active task slot BEFORE sending stream.end so a caller
	// immediately starting the next sequential Stream on this session never
	// races with cleanup of creditCh / taskCancel.
	releaseSlot()
	if err == nil {
		_ = s.sendEnd(id, hdr.Stream.ID, seq, "completed", "")
		return
	}
	if errors.Is(err, context.Canceled) {
		_ = s.sendEnd(id, hdr.Stream.ID, seq, "cancelled", "")
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		_ = s.sendEnd(id, hdr.Stream.ID, seq, "failed", "DEADLINE_EXCEEDED")
		return
	}
	code := "PLUGIN_TASK_FAILED"
	switch {
	case errors.Is(err, ErrFormatUnsupported):
		code = "FORMAT_UNSUPPORTED"
	case errors.Is(err, ErrInputCorrupt):
		code = "INPUT_CORRUPT"
	case errors.Is(err, ErrResourceLimit):
		code = "RESOURCE_LIMIT"
	case errors.Is(err, ErrProtocolInvalid):
		code = "PROTOCOL_INVALID"
	}
	_ = s.sendEnd(id, hdr.Stream.ID, seq, "failed", code)
}

func (s *inprocServer) sendEnd(id uint64, streamID string, lastSeq uint64, status, errCode string) error {
	result := map[string]any{
		"type":     "stream.end",
		"stream":   streamID,
		"last_seq": lastSeq,
		"status":   status,
	}
	if errCode != "" {
		result["error"] = map[string]any{"code": errCode, "retry": "none"}
	}
	return s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}
