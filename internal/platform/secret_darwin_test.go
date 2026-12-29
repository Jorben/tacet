//go:build darwin

package platform

import (
	"bytes"
	"errors"
	"testing"

	"github.com/ebitengine/purego"
)

func TestKeychainStatusMapping(t *testing.T) {
	cases := []struct {
		code int32
		want error
	}{
		{errSecSuccess, nil},
		{errSecItemNotFound, ErrSecretNotFound},
		{errSecDuplicateItem, ErrSecretExists},
		{-25291, ErrSecretUnavailable}, // errSecNotAvailable
		{-128, ErrSecretUnavailable},   // errSecUserCanceled
		{-25308, ErrSecretUnavailable}, // errSecInteractionNotAllowed
	}
	for _, tc := range cases {
		if got := status(tc.code); !errors.Is(got, tc.want) {
			t.Fatalf("status(%d) = %v, want %v", tc.code, got, tc.want)
		}
	}
}

func TestKeychainPureGoSymbolsAndQueries(t *testing.T) {
	if err := initKeychain(); err != nil {
		t.Fatalf("initKeychain: %v", err)
	}

	cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatalf("dlopen CoreFoundation: %v", err)
	}
	var cfDictionaryGetValue func(theDict uintptr, key uintptr) uintptr
	var cfEqual func(cf1 uintptr, cf2 uintptr) uint8
	if err := registerSym(&cfDictionaryGetValue, cf, "CFDictionaryGetValue"); err != nil {
		t.Fatal(err)
	}
	if err := registerSym(&cfEqual, cf, "CFEqual"); err != nil {
		t.Fatal(err)
	}

	wantSvc := newCFString("tacet-unit-svc")
	defer keychain.cfRelease(wantSvc)
	wantAcct := newCFString("tacet-unit-acct")
	defer keychain.cfRelease(wantAcct)

	payload := []byte{0x00, 0x5a, 0xff, 0x10, 0x00, 0xde, 0xad, 0xbe, 0xef}

	addQ, err := buildAddQuery("tacet-unit-svc", "tacet-unit-acct", payload)
	if err != nil {
		t.Fatalf("buildAddQuery: %v", err)
	}
	defer keychain.cfRelease(addQ)

	if cfEqual(cfDictionaryGetValue(addQ, keychain.kSecClass), keychain.kSecClassGenericPassword) == 0 {
		t.Fatal("add query kSecClass != kSecClassGenericPassword")
	}
	if cfEqual(cfDictionaryGetValue(addQ, keychain.kSecAttrService), wantSvc) == 0 {
		t.Fatal("add query kSecAttrService mismatch")
	}
	if cfEqual(cfDictionaryGetValue(addQ, keychain.kSecAttrAccount), wantAcct) == 0 {
		t.Fatal("add query kSecAttrAccount mismatch")
	}
	if cfEqual(cfDictionaryGetValue(addQ, keychain.kSecAttrAccessible), keychain.kSecAttrAccessibleWhenUnlockedThisDeviceOnly) == 0 {
		t.Fatal("add query kSecAttrAccessible != kSecAttrAccessibleWhenUnlockedThisDeviceOnly")
	}
	dataRef := cfDictionaryGetValue(addQ, keychain.kSecValueData)
	if dataRef == 0 {
		t.Fatal("add query missing kSecValueData")
	}
	got, err := copyCFDataBytes(dataRef)
	if err != nil {
		t.Fatalf("copyCFDataBytes: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("copyCFDataBytes = %x, want %x", got, payload)
	}

	// Verify 0-byte CFData extraction returns empty non-nil slice without panicking.
	emptyData := keychain.cfDataCreate(0, nil, 0)
	if emptyData == 0 {
		t.Fatal("cfDataCreate(0) returned nil")
	}
	defer keychain.cfRelease(emptyData)
	emptyGot, err := copyCFDataBytes(emptyData)
	if err != nil || emptyGot == nil || len(emptyGot) != 0 {
		t.Fatalf("copyCFDataBytes(empty) = (%v, %v), want empty slice", emptyGot, err)
	}

	loadQ, err := buildLoadQuery("tacet-unit-svc", "tacet-unit-acct")
	if err != nil {
		t.Fatalf("buildLoadQuery: %v", err)
	}
	defer keychain.cfRelease(loadQ)

	if cfEqual(cfDictionaryGetValue(loadQ, keychain.kSecClass), keychain.kSecClassGenericPassword) == 0 {
		t.Fatal("load query kSecClass != kSecClassGenericPassword")
	}
	if cfEqual(cfDictionaryGetValue(loadQ, keychain.kSecReturnData), keychain.kCFBooleanTrue) == 0 {
		t.Fatal("load query kSecReturnData != kCFBooleanTrue")
	}
	if cfEqual(cfDictionaryGetValue(loadQ, keychain.kSecMatchLimit), keychain.kSecMatchLimitOne) == 0 {
		t.Fatal("load query kSecMatchLimit != kSecMatchLimitOne")
	}
}

func TestSecretSaveRejectsEmptyWithoutTouchingKeychain(t *testing.T) {
	s, err := NewSecret("tacet-empty-check", "acct")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range [][]byte{nil, {}} {
		if err := s.Save(v); !errors.Is(err, ErrSecretUnavailable) {
			t.Fatalf("Save(%v) = %v, want ErrSecretUnavailable", v, err)
		}
	}
}
