//go:build darwin

package platform

import (
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	errSecSuccess       int32 = 0
	errSecDuplicateItem int32 = -25299
	errSecItemNotFound  int32 = -25300

	kCFStringEncodingUTF8 uint32 = 0x08000100
)

var keychain struct {
	once sync.Once
	err  error

	// CoreFoundation functions
	cfDictionaryCreateMutable func(allocator uintptr, capacity int64, keyCallBacks uintptr, valueCallBacks uintptr) uintptr
	cfDictionarySetValue      func(theDict uintptr, key uintptr, value uintptr)
	cfStringCreateWithBytes   func(alloc uintptr, bytes *byte, numBytes int64, encoding uint32, isExternalRepresentation uint8) uintptr
	cfDataCreate              func(allocator uintptr, bytes *byte, length int64) uintptr
	cfDataGetLength           func(theData uintptr) int64
	cfDataGetBytePtr          func(theData uintptr) unsafe.Pointer
	cfRelease                 func(cf uintptr)

	// Security functions
	secItemAdd          func(attributes uintptr, result uintptr) int32
	secItemCopyMatching func(query uintptr, result *uintptr) int32
	secItemDelete       func(query uintptr) int32

	// CoreFoundation constants
	kCFTypeDictionaryKeyCallBacks   uintptr // address of struct, not dereferenced
	kCFTypeDictionaryValueCallBacks uintptr // address of struct, not dereferenced
	kCFBooleanTrue                  uintptr // CFBooleanRef

	// Security constants (CFStringRef)
	kSecClass                                    uintptr
	kSecClassGenericPassword                     uintptr
	kSecAttrService                              uintptr
	kSecAttrAccount                              uintptr
	kSecValueData                                uintptr
	kSecAttrAccessible                           uintptr
	kSecAttrAccessibleWhenUnlockedThisDeviceOnly uintptr
	kSecReturnData                               uintptr
	kSecMatchLimit                               uintptr
	kSecMatchLimitOne                            uintptr
}

func initKeychain() error {
	keychain.once.Do(func() {
		cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			keychain.err = fmt.Errorf("dlopen CoreFoundation: %w", err)
			return
		}
		sec, err := purego.Dlopen("/System/Library/Frameworks/Security.framework/Security", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			keychain.err = fmt.Errorf("dlopen Security: %w", err)
			return
		}

		for _, fn := range []struct {
			fptr   any
			handle uintptr
			name   string
		}{
			{&keychain.cfDictionaryCreateMutable, cf, "CFDictionaryCreateMutable"},
			{&keychain.cfDictionarySetValue, cf, "CFDictionarySetValue"},
			{&keychain.cfStringCreateWithBytes, cf, "CFStringCreateWithBytes"},
			{&keychain.cfDataCreate, cf, "CFDataCreate"},
			{&keychain.cfDataGetLength, cf, "CFDataGetLength"},
			{&keychain.cfDataGetBytePtr, cf, "CFDataGetBytePtr"},
			{&keychain.cfRelease, cf, "CFRelease"},
			{&keychain.secItemAdd, sec, "SecItemAdd"},
			{&keychain.secItemCopyMatching, sec, "SecItemCopyMatching"},
			{&keychain.secItemDelete, sec, "SecItemDelete"},
		} {
			if err := registerSym(fn.fptr, fn.handle, fn.name); err != nil {
				keychain.err = err
				return
			}
		}

		if keychain.kCFTypeDictionaryKeyCallBacks, err = purego.Dlsym(cf, "kCFTypeDictionaryKeyCallBacks"); err != nil || keychain.kCFTypeDictionaryKeyCallBacks == 0 {
			keychain.err = fmt.Errorf("dlsym kCFTypeDictionaryKeyCallBacks: %v", err)
			return
		}
		if keychain.kCFTypeDictionaryValueCallBacks, err = purego.Dlsym(cf, "kCFTypeDictionaryValueCallBacks"); err != nil || keychain.kCFTypeDictionaryValueCallBacks == 0 {
			keychain.err = fmt.Errorf("dlsym kCFTypeDictionaryValueCallBacks: %v", err)
			return
		}

		for _, c := range []struct {
			dst    *uintptr
			handle uintptr
			name   string
		}{
			{&keychain.kCFBooleanTrue, cf, "kCFBooleanTrue"},
			{&keychain.kSecClass, sec, "kSecClass"},
			{&keychain.kSecClassGenericPassword, sec, "kSecClassGenericPassword"},
			{&keychain.kSecAttrService, sec, "kSecAttrService"},
			{&keychain.kSecAttrAccount, sec, "kSecAttrAccount"},
			{&keychain.kSecValueData, sec, "kSecValueData"},
			{&keychain.kSecAttrAccessible, sec, "kSecAttrAccessible"},
			{&keychain.kSecAttrAccessibleWhenUnlockedThisDeviceOnly, sec, "kSecAttrAccessibleWhenUnlockedThisDeviceOnly"},
			{&keychain.kSecReturnData, sec, "kSecReturnData"},
			{&keychain.kSecMatchLimit, sec, "kSecMatchLimit"},
			{&keychain.kSecMatchLimitOne, sec, "kSecMatchLimitOne"},
		} {
			val, err := dlsymPtr(c.handle, c.name)
			if err != nil {
				keychain.err = err
				return
			}
			*c.dst = val
		}
	})
	return keychain.err
}

func status(st int32) error {
	switch st {
	case errSecSuccess:
		return nil
	case errSecItemNotFound:
		return ErrSecretNotFound
	case errSecDuplicateItem:
		return ErrSecretExists
	}
	return ErrSecretUnavailable // locked, no session, access denied...: stop, never fall back
}

func newCFString(s string) uintptr {
	var ptr *byte
	if len(s) > 0 {
		ptr = unsafe.StringData(s)
	}
	ref := keychain.cfStringCreateWithBytes(0, ptr, int64(len(s)), kCFStringEncodingUTF8, 0)
	runtime.KeepAlive(s)
	return ref
}

func buildBaseQuery(service, account string) (uintptr, error) {
	if err := initKeychain(); err != nil {
		return 0, ErrSecretUnavailable
	}
	q := keychain.cfDictionaryCreateMutable(0, 0, keychain.kCFTypeDictionaryKeyCallBacks, keychain.kCFTypeDictionaryValueCallBacks)
	if q == 0 {
		return 0, ErrSecretUnavailable
	}
	svc := newCFString(service)
	if svc == 0 {
		keychain.cfRelease(q)
		return 0, ErrSecretUnavailable
	}
	acct := newCFString(account)
	if acct == 0 {
		keychain.cfRelease(svc)
		keychain.cfRelease(q)
		return 0, ErrSecretUnavailable
	}
	keychain.cfDictionarySetValue(q, keychain.kSecClass, keychain.kSecClassGenericPassword)
	keychain.cfDictionarySetValue(q, keychain.kSecAttrService, svc)
	keychain.cfDictionarySetValue(q, keychain.kSecAttrAccount, acct)
	keychain.cfRelease(svc)
	keychain.cfRelease(acct)
	return q, nil
}

func buildAddQuery(service, account string, value []byte) (uintptr, error) {
	q, err := buildBaseQuery(service, account)
	if err != nil {
		return 0, err
	}
	d := keychain.cfDataCreate(0, &value[0], int64(len(value)))
	runtime.KeepAlive(value)
	if d == 0 {
		keychain.cfRelease(q)
		return 0, ErrSecretUnavailable
	}
	keychain.cfDictionarySetValue(q, keychain.kSecValueData, d)
	// usable only while this device is unlocked, never synced or backed up elsewhere
	keychain.cfDictionarySetValue(q, keychain.kSecAttrAccessible, keychain.kSecAttrAccessibleWhenUnlockedThisDeviceOnly)
	keychain.cfRelease(d)
	return q, nil
}

func buildLoadQuery(service, account string) (uintptr, error) {
	q, err := buildBaseQuery(service, account)
	if err != nil {
		return 0, err
	}
	keychain.cfDictionarySetValue(q, keychain.kSecReturnData, keychain.kCFBooleanTrue)
	keychain.cfDictionarySetValue(q, keychain.kSecMatchLimit, keychain.kSecMatchLimitOne)
	return q, nil
}

func copyCFDataBytes(data uintptr) ([]byte, error) {
	n := keychain.cfDataGetLength(data)
	if n < 0 {
		return nil, ErrSecretUnavailable
	}
	if n == 0 {
		return []byte{}, nil
	}
	ptr := keychain.cfDataGetBytePtr(data)
	if ptr == nil {
		return nil, ErrSecretUnavailable
	}
	// Copy directly from CoreFoundation's immutable CFData into the returned Go slice
	// so no intermediate C heap copy of the secret is allocated or left lingering.
	value := make([]byte, int(n))
	copy(value, unsafe.Slice((*byte)(ptr), int(n)))
	runtime.KeepAlive(data)
	return value, nil
}

func (s *Secret) Save(value []byte) error {
	if len(value) == 0 {
		return ErrSecretUnavailable
	}
	q, err := buildAddQuery(s.service, s.account, value)
	if err != nil {
		return err
	}
	defer keychain.cfRelease(q)
	return status(keychain.secItemAdd(q, 0))
}

func (s *Secret) Load() ([]byte, error) {
	q, err := buildLoadQuery(s.service, s.account)
	if err != nil {
		return nil, err
	}
	defer keychain.cfRelease(q)
	var result uintptr
	if err := status(keychain.secItemCopyMatching(q, &result)); err != nil {
		return nil, err
	}
	if result == 0 {
		return nil, ErrSecretUnavailable
	}
	defer keychain.cfRelease(result)
	return copyCFDataBytes(result)
}

func (s *Secret) Delete() error {
	q, err := buildBaseQuery(s.service, s.account)
	if err != nil {
		return err
	}
	defer keychain.cfRelease(q)
	err = status(keychain.secItemDelete(q))
	if err == ErrSecretNotFound {
		return nil // idempotent
	}
	return err
}
