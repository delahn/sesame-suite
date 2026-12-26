//go:build windows

package main

// DPAPI: CryptProtectData verschlüsselt mit dem Schlüssel des angemeldeten
// Benutzers. Ohne CGO, über crypt32.dll, damit ein einzelnes Binary bleibt.

import (
	"errors"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	crypt32           = syscall.NewLazyDLL("crypt32.dll")
	procProtectData   = crypt32.NewProc("CryptProtectData")
	procUnprotectData = crypt32.NewProc("CryptUnprotectData")
	kernel32          = syscall.NewLazyDLL("kernel32.dll")
	procLocalFree     = kernel32.NewProc("LocalFree")
)

type dataBlob struct {
	cbData uint32
	pbData *byte
}

// protectBlob baut einen DATA_BLOB auf eine Kopie der Daten. Die Kopie muss am
// Leben bleiben, solange Windows den Zeiger benutzt — daher zurückgegeben.
func protectBlob(b []byte) (*dataBlob, []byte) {
	buf := make([]byte, len(b))
	copy(buf, b)
	if len(buf) == 0 {
		return &dataBlob{}, buf
	}
	return &dataBlob{cbData: uint32(len(buf)), pbData: &buf[0]}, buf
}

func secretProtect(data []byte) ([]byte, error) {
	in, inBuf := protectBlob(data)
	var out dataBlob
	ret, _, err := procProtectData.Call(
		uintptr(unsafe.Pointer(in)),
		0, // Beschreibung
		0, // Entropie
		0, // reserviert
		0, // Prompt-Struktur
		0, // Flags
		uintptr(unsafe.Pointer(&out)),
	)
	runtime.KeepAlive(inBuf)
	if ret == 0 {
		return nil, err
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	return append([]byte(nil), unsafe.Slice(out.pbData, out.cbData)...), nil
}

func secretUnprotect(data []byte) ([]byte, error) {
	in, inBuf := protectBlob(data)
	var out dataBlob
	ret, _, err := procUnprotectData.Call(
		uintptr(unsafe.Pointer(in)),
		0,
		0,
		0,
		0,
		0,
		uintptr(unsafe.Pointer(&out)),
	)
	runtime.KeepAlive(inBuf)
	if ret == 0 {
		return nil, err
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	return append([]byte(nil), unsafe.Slice(out.pbData, out.cbData)...), nil
}

var _ = errors.New
