//go:build darwin

package platform

import (
	"fmt"
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// User-initiated activity that still lets the system sleep when idle (architecture 6.2):
// it keeps App Nap from slowing a batch down, never the machine from sleeping.
// Values match Foundation's NSActivityOptions in NSProcessInfo.h.
const (
	nsActivityIdleSystemSleepDisabled              uint64 = 1 << 20
	nsActivityUserInitiated                        uint64 = 0x00FFFFFF | nsActivityIdleSystemSleepDisabled
	nsActivityUserInitiatedAllowingIdleSystemSleep uint64 = nsActivityUserInitiated &^ nsActivityIdleSystemSleepDisabled
)

var activityAPI struct {
	once sync.Once
	err  error

	clsNSProcessInfo objc.Class
	clsNSString      objc.Class

	selProcessInfo   objc.SEL
	selBeginActivity objc.SEL
	selEndActivity   objc.SEL
	selAlloc         objc.SEL
	selInitWithUTF8  objc.SEL
	selRetain        objc.SEL
	selRelease       objc.SEL
}

func initActivityAPI() error {
	activityAPI.once.Do(func() {
		if err := initObjcPool(); err != nil {
			activityAPI.err = err
			return
		}
		if _, err := purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
			activityAPI.err = fmt.Errorf("dlopen Foundation: %w", err)
			return
		}
		activityAPI.clsNSProcessInfo = objc.GetClass("NSProcessInfo")
		activityAPI.clsNSString = objc.GetClass("NSString")
		if activityAPI.clsNSProcessInfo == 0 || activityAPI.clsNSString == 0 {
			activityAPI.err = fmt.Errorf("objc classes unavailable: NSProcessInfo=%v NSString=%v", activityAPI.clsNSProcessInfo, activityAPI.clsNSString)
			return
		}
		activityAPI.selProcessInfo = objc.RegisterName("processInfo")
		activityAPI.selBeginActivity = objc.RegisterName("beginActivityWithOptions:reason:")
		activityAPI.selEndActivity = objc.RegisterName("endActivity:")
		activityAPI.selAlloc = objc.RegisterName("alloc")
		activityAPI.selInitWithUTF8 = objc.RegisterName("initWithUTF8String:")
		activityAPI.selRetain = objc.RegisterName("retain")
		activityAPI.selRelease = objc.RegisterName("release")
	})
	return activityAPI.err
}

func activityBegin() objc.ID {
	if err := initActivityAPI(); err != nil {
		return 0
	}
	pool := objcPool.push()
	defer objcPool.pop(pool)

	pi := objc.ID(activityAPI.clsNSProcessInfo).Send(activityAPI.selProcessInfo)
	if pi == 0 {
		return 0
	}
	reason := objc.ID(activityAPI.clsNSString).Send(activityAPI.selAlloc).Send(activityAPI.selInitWithUTF8, "Tacet is processing documents")
	if reason == 0 {
		return 0
	}
	defer reason.Send(activityAPI.selRelease)

	token := pi.Send(activityAPI.selBeginActivity, nsActivityUserInitiatedAllowingIdleSystemSleep, reason)
	if token == 0 {
		return 0
	}
	return token.Send(activityAPI.selRetain)
}

func activityEnd(token objc.ID) {
	if err := initActivityAPI(); err != nil {
		return
	}
	pool := objcPool.push()
	defer objcPool.pop(pool)

	pi := objc.ID(activityAPI.clsNSProcessInfo).Send(activityAPI.selProcessInfo)
	if pi != 0 {
		pi.Send(activityAPI.selEndActivity, token)
	}
	token.Send(activityAPI.selRelease)
}

var activity struct {
	mu    sync.Mutex
	token objc.ID
}

// DeclareActivity declares (on) or revokes (off) that the process is doing work the user started. Repeating
// the current state does nothing.
func DeclareActivity(on bool) error {
	activity.mu.Lock()
	defer activity.mu.Unlock()
	switch {
	case on && activity.token == 0:
		activity.token = activityBegin()
		if activity.token == 0 {
			return ErrActivityUnavailable
		}
	case !on && activity.token != 0:
		activityEnd(activity.token)
		activity.token = 0
	}
	return nil
}

func activityDeclared() bool {
	activity.mu.Lock()
	defer activity.mu.Unlock()
	return activity.token != 0
}
