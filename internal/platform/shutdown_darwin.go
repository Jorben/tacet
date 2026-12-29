//go:build darwin

package platform

import (
	"fmt"
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

var shutdownAPI struct {
	once sync.Once
	err  error

	clsNSWorkspace       objc.Class
	powerOffNotification objc.ID

	selSharedWorkspace      objc.SEL
	selNotificationCenter   objc.SEL
	selAddObserverForName   objc.SEL
	selPostNotificationName objc.SEL
	selRetain               objc.SEL
}

func initShutdownAPI() error {
	shutdownAPI.once.Do(func() {
		if err := initObjcPool(); err != nil {
			shutdownAPI.err = err
			return
		}
		appKit, err := purego.Dlopen("/System/Library/Frameworks/AppKit.framework/AppKit", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			shutdownAPI.err = fmt.Errorf("dlopen AppKit: %w", err)
			return
		}
		notif, err := dlsymPtr(appKit, "NSWorkspaceWillPowerOffNotification")
		if err != nil {
			shutdownAPI.err = err
			return
		}
		cls := objc.GetClass("NSWorkspace")
		if cls == 0 {
			shutdownAPI.err = fmt.Errorf("objc class NSWorkspace unavailable")
			return
		}
		shutdownAPI.clsNSWorkspace = cls
		shutdownAPI.powerOffNotification = objc.ID(notif)
		shutdownAPI.selSharedWorkspace = objc.RegisterName("sharedWorkspace")
		shutdownAPI.selNotificationCenter = objc.RegisterName("notificationCenter")
		shutdownAPI.selAddObserverForName = objc.RegisterName("addObserverForName:object:queue:usingBlock:")
		shutdownAPI.selPostNotificationName = objc.RegisterName("postNotificationName:object:")
		shutdownAPI.selRetain = objc.RegisterName("retain")
	})
	return shutdownAPI.err
}

var ending struct {
	mu          sync.Mutex
	fn          []func()
	observeOnce sync.Once
	observer    objc.ID
}

// OnSystemEnding calls fn when the system is about to log out, restart or shut down (architecture 6.2:
// the time left is short). It needs the application's run loop, which the desktop application has.
func OnSystemEnding(fn func()) {
	ending.mu.Lock()
	ending.fn = append(ending.fn, fn)
	ending.mu.Unlock()
	observePowerOff()
}

// NSWorkspaceWillPowerOffNotification is posted when the user logs out, restarts or shuts down.
func observePowerOff() {
	ending.observeOnce.Do(func() {
		if err := initShutdownAPI(); err != nil {
			return
		}
		pool := objcPool.push()
		defer objcPool.pop(pool)

		ws := objc.ID(shutdownAPI.clsNSWorkspace).Send(shutdownAPI.selSharedWorkspace)
		if ws == 0 {
			return
		}
		center := ws.Send(shutdownAPI.selNotificationCenter)
		if center == 0 {
			return
		}
		block := objc.NewBlock(func(_ objc.Block, _ objc.ID) {
			tacetSystemEnding()
		})
		defer block.Release()

		obs := center.Send(
			shutdownAPI.selAddObserverForName,
			shutdownAPI.powerOffNotification,
			objc.ID(0),
			objc.ID(0),
			block,
		)
		if obs != 0 {
			ending.observer = obs.Send(shutdownAPI.selRetain)
		}
	})
}

func tacetSystemEnding() {
	ending.mu.Lock()
	fns := append([]func(){}, ending.fn...)
	ending.mu.Unlock()
	for _, f := range fns {
		f()
	}
}

// Only for tests: what the system posts before it powers off.
func postSystemEndingForTest() {
	if err := initShutdownAPI(); err != nil {
		return
	}
	pool := objcPool.push()
	defer objcPool.pop(pool)

	ws := objc.ID(shutdownAPI.clsNSWorkspace).Send(shutdownAPI.selSharedWorkspace)
	if ws == 0 {
		return
	}
	center := ws.Send(shutdownAPI.selNotificationCenter)
	if center == 0 {
		return
	}
	center.Send(shutdownAPI.selPostNotificationName, shutdownAPI.powerOffNotification, objc.ID(0))
}
