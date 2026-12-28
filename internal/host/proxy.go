package host

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strconv"
	"sync"
)

// ResourceProxy provides per-task host-proxied resource I/O over a dedicated
// pair of OS pipes inherited once at worker spawn time (architecture 4.4).
//
// Why pipes instead of per-spawn ExtraFiles or SCM_RIGHTS:
//   - A long-lived pooled format/PDF worker can serve many sequential files and
//     preview pages without respawning Python for each stage/page.
//   - No filesystem path ever crosses the process boundary; the worker still
//     only sees integer handle numbers (>= 3) and AES-256-GCM resource keys.
//   - Pure os.Pipe avoids syscall imports (preserving MD-03/archtest) and works
//     uniformly with all existing format plugins via tacet_plugin_sdk.resources.
//   - Bind/unbind synchronizes under RWMutex so revoking a task's handles is
//     immediate and race-free before the host closes the underlying *os.File.
type ResourceProxy struct {
	reqR   *os.File // host reads worker requests
	respW  *os.File // host writes responses to worker
	childR *os.File // child reads responses (closed in parent after Start)
	childW *os.File // child writes requests (closed in parent after Start)

	mu       sync.RWMutex
	bindings map[uint32]ProxyBinding
	started  bool
	closed   bool

	closeOnce sync.Once
	doneOnce  sync.Once
	done      chan struct{}
}

// ProxyAccess constrains which operations the worker may invoke on a bound handle.
type ProxyAccess uint8

const (
	ProxyRead  ProxyAccess = 1
	ProxyWrite ProxyAccess = 2
)

// ProxyBinding maps a protocol handle number (>= 3, matching refs.Wire.Handle)
// to a host-owned *os.File and its permitted access mode for one task call.
type ProxyBinding struct {
	Handle int
	File   *os.File
	Access ProxyAccess
}

const (
	proxyOpSize   byte = 1
	proxyOpPRead  byte = 2
	proxyOpAppend byte = 3

	proxyStatusOK  byte = 0
	proxyStatusErr byte = 1

	// maxProxyChunk bounds a single proxied read/write payload (2 MiB).
	maxProxyChunk = 2 << 20

	proxyReqHeaderSize  = 17 // op(1) + handle(4) + offset(8) + length(4)
	proxyRespHeaderSize = 13 // status(1) + value(8) + length(4)
)

var (
	ErrProxyClosed  = errors.New("RESOURCE_PROXY_CLOSED")
	ErrProxyBinding = errors.New("RESOURCE_PROXY_BINDING_INVALID")
)

// NewResourceProxy allocates the two pipe pairs for a pooled worker.
// Call Attach(&spec) before Start(spec), ReleaseChildEnds() right after Start,
// and Close() when terminating the worker.
func NewResourceProxy() (*ResourceProxy, error) {
	reqR, childW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	childR, respW, err := os.Pipe()
	if err != nil {
		reqR.Close()
		childW.Close()
		return nil, err
	}
	p := &ResourceProxy{
		reqR:     reqR,
		respW:    respW,
		childR:   childR,
		childW:   childW,
		bindings: make(map[uint32]ProxyBinding),
		done:     make(chan struct{}),
	}
	return p, nil
}

// Attach appends the proxy's child pipe ends to spec.ExtraFiles and adds
// TACET_PROXY_RFD / TACET_PROXY_WFD to spec.Env. Call StartLoop() after Start
// succeeds, or Close() if Start fails.
func (p *ResourceProxy) Attach(spec *Spec) {
	base := 3 + len(spec.ExtraFiles)
	spec.ExtraFiles = append(spec.ExtraFiles, p.childR, p.childW)
	spec.Env = append(spec.Env,
		"TACET_PROXY_RFD="+strconv.Itoa(base),
		"TACET_PROXY_WFD="+strconv.Itoa(base+1),
	)
}

// ReleaseChildEnds closes the parent's duplicate descriptors for the child's
// pipe ends. Must be called immediately after host.Start returns (whether it
// succeeded or failed) so EOF is observed when the worker exits.
func (p *ResourceProxy) ReleaseChildEnds() {
	if p.childR != nil {
		_ = p.childR.Close()
		p.childR = nil
	}
	if p.childW != nil {
		_ = p.childW.Close()
		p.childW = nil
	}
}

// StartLoop spawns the background goroutine serving resource I/O requests until
// the worker exits or Close is called. Calling StartLoop after Close is a no-op.
func (p *ResourceProxy) StartLoop() {
	p.mu.Lock()
	if p.closed || p.started {
		p.mu.Unlock()
		return
	}
	p.started = true
	p.mu.Unlock()
	go p.serve()
}

// Bind installs per-call handle bindings and returns an idempotent unbind
// function that removes them and waits for any in-flight I/O on those handles
// to finish before returning.
func (p *ResourceProxy) Bind(bindings ...ProxyBinding) (func(), error) {
	for _, b := range bindings {
		if b.Handle < 3 || b.File == nil || (b.Access != ProxyRead && b.Access != ProxyWrite) {
			return nil, ErrProxyBinding
		}
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, ErrProxyClosed
	}
	if len(p.bindings) > 0 {
		p.mu.Unlock()
		return nil, ErrProxyBinding
	}
	for _, b := range bindings {
		h := uint32(b.Handle)
		if _, dup := p.bindings[h]; dup {
			clear(p.bindings)
			p.mu.Unlock()
			return nil, ErrProxyBinding
		}
		p.bindings[h] = b
	}
	p.mu.Unlock()

	var once sync.Once
	unbind := func() {
		once.Do(func() {
			p.mu.Lock()
			clear(p.bindings)
			p.mu.Unlock()
		})
	}
	return unbind, nil
}

// Close shuts down the proxy pipes, clears all bindings, and unblocks Wait
// even if StartLoop was never called. Safe to call multiple times.
func (p *ResourceProxy) Close() error {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		notStarted := !p.started
		clear(p.bindings)
		p.mu.Unlock()
		p.ReleaseChildEnds()
		_ = p.reqR.Close()
		_ = p.respW.Close()
		if notStarted {
			p.doneOnce.Do(func() { close(p.done) })
		}
	})
	return nil
}

// Wait blocks until the server loop has exited (or returns immediately if
// Close was called before StartLoop).
func (p *ResourceProxy) Wait() {
	<-p.done
}

func (p *ResourceProxy) serve() {
	defer p.doneOnce.Do(func() { close(p.done) })
	var hdr [proxyReqHeaderSize]byte
	for {
		if _, err := io.ReadFull(p.reqR, hdr[:]); err != nil {
			return
		}
		op := hdr[0]
		handle := binary.BigEndian.Uint32(hdr[1:5])
		offset := int64(binary.BigEndian.Uint64(hdr[5:13]))
		length := binary.BigEndian.Uint32(hdr[13:17])

		if length > maxProxyChunk {
			// Protocol violation: refuse oversized allocation and close proxy.
			_ = p.writeResp(proxyStatusErr, 0, nil)
			return
		}

		var payload []byte
		if op == proxyOpAppend && length > 0 {
			payload = make([]byte, length)
			if _, err := io.ReadFull(p.reqR, payload); err != nil {
				clear(payload)
				return
			}
		}

		status, value, data := p.handleRequest(op, handle, offset, length, payload)
		if payload != nil {
			clear(payload)
		}
		err := p.writeResp(status, value, data)
		if data != nil {
			clear(data)
		}
		if err != nil {
			return
		}
	}
}

func (p *ResourceProxy) handleRequest(op byte, handle uint32, offset int64, length uint32, payload []byte) (byte, int64, []byte) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		return proxyStatusErr, 0, nil
	}
	b, ok := p.bindings[handle]
	if !ok || b.File == nil {
		return proxyStatusErr, 0, nil
	}
	switch op {
	case proxyOpSize:
		if b.Access != ProxyRead {
			return proxyStatusErr, 0, nil
		}
		info, err := b.File.Stat()
		if err != nil {
			return proxyStatusErr, 0, nil
		}
		return proxyStatusOK, info.Size(), nil

	case proxyOpPRead:
		if b.Access != ProxyRead || offset < 0 {
			return proxyStatusErr, 0, nil
		}
		if length == 0 {
			return proxyStatusOK, 0, nil
		}
		buf := make([]byte, length)
		n, err := b.File.ReadAt(buf, offset)
		if err != nil && !errors.Is(err, io.EOF) {
			clear(buf)
			return proxyStatusErr, 0, nil
		}
		return proxyStatusOK, int64(n), buf[:n]

	case proxyOpAppend:
		if b.Access != ProxyWrite {
			return proxyStatusErr, 0, nil
		}
		if len(payload) == 0 {
			return proxyStatusOK, 0, nil
		}
		n, err := b.File.Write(payload)
		if err != nil {
			return proxyStatusErr, 0, nil
		}
		return proxyStatusOK, int64(n), nil

	default:
		return proxyStatusErr, 0, nil
	}
}

func (p *ResourceProxy) writeResp(status byte, value int64, data []byte) error {
	var hdr [proxyRespHeaderSize]byte
	hdr[0] = status
	binary.BigEndian.PutUint64(hdr[1:9], uint64(value))
	binary.BigEndian.PutUint32(hdr[9:13], uint32(len(data)))
	if _, err := p.respW.Write(hdr[:]); err != nil {
		return err
	}
	if len(data) > 0 {
		if _, err := p.respW.Write(data); err != nil {
			return err
		}
	}
	return nil
}
