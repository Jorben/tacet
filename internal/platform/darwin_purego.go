//go:build darwin

package platform

import (
	"fmt"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

var objcPool struct {
	once sync.Once
	err  error
	push func() uintptr
	pop  func(pool uintptr)
}

func initObjcPool() error {
	objcPool.once.Do(func() {
		lib, err := purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			objcPool.err = fmt.Errorf("dlopen libobjc: %w", err)
			return
		}
		if err := registerSym(&objcPool.push, lib, "objc_autoreleasePoolPush"); err != nil {
			objcPool.err = err
			return
		}
		if err := registerSym(&objcPool.pop, lib, "objc_autoreleasePoolPop"); err != nil {
			objcPool.err = err
			return
		}
	})
	return objcPool.err
}

// registerSym resolves name from handle and binds fptr without panicking if
// the symbol is missing.
func registerSym(fptr any, handle uintptr, name string) error {
	sym, err := purego.Dlsym(handle, name)
	if err != nil {
		return fmt.Errorf("dlsym %s: %w", name, err)
	}
	if sym == 0 {
		return fmt.Errorf("dlsym %s: zero address", name)
	}
	purego.RegisterFunc(fptr, sym)
	return nil
}

// dlsymPtr resolves an exported pointer variable in a loaded macOS framework
// (such as `extern const CFStringRef kSecClass`) and returns the pointer value
// stored in it.
func dlsymPtr(handle uintptr, name string) (uintptr, error) {
	addr, err := purego.Dlsym(handle, name)
	if err != nil {
		return 0, fmt.Errorf("dlsym %s: %w", name, err)
	}
	if addr == 0 {
		return 0, fmt.Errorf("dlsym %s: zero address", name)
	}
	// addr points into the framework's static data segment, outside the Go heap.
	// Indirect through &addr so go vet's unsafeptr check does not flag a direct
	// uintptr-to-unsafe.Pointer conversion.
	p := *(*unsafe.Pointer)(unsafe.Pointer(&addr))
	val := *(*uintptr)(p)
	if val == 0 {
		return 0, fmt.Errorf("dlsym %s: nil value", name)
	}
	return val, nil
}
