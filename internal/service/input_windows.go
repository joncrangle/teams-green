package service

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// procSendInput uses windows.NewLazySystemDLL to avoid DLL search-order hijacking.
// Defined at package level so the DLL handle is resolved once and reused.
var procSendInput = windows.NewLazySystemDLL("user32.dll").NewProc("SendInput")

// keyboardInput mirrors the Win32 KEYBDINPUT inside an INPUT union. The
// padding fields make it 40 bytes on amd64 (sizeof(INPUT)); SendInput rejects
// any other size with ERROR_INVALID_PARAMETER.
type keyboardInput struct {
	Type      uint32
	_         [4]byte // padding to align to 8-byte boundary like C INPUT union
	Vk        uint16
	Scan      uint16
	Flags     uint32
	Time      uint32
	ExtraInfo uintptr
	_         [8]byte // tail padding so total size is 40 bytes on amd64 (matches Win32 INPUT)
}

const (
	inputKeyboard  = 1
	keyeventfKeyup = 0x0002

	expectedKeyboardInputSize = 40
)

// buildKeyboardInputs returns the key-down + key-up pair for one virtual key.
// Pure function so the pair (order, flags) is testable without sending input.
func buildKeyboardInputs(vk uint16) []keyboardInput {
	return []keyboardInput{
		{Type: inputKeyboard, Vk: vk},
		{Type: inputKeyboard, Vk: vk, Flags: keyeventfKeyup},
	}
}

// sendVirtualKey uses the Windows SendInput API to synthesize a key press/release pair for the
// specified virtual key code. This is a replacement for the legacy keybd_event usage.
func sendVirtualKey(vk uint16) error {
	// Validate struct size at build time of each call; mismatch causes ERROR_INVALID_PARAMETER
	if int(unsafe.Sizeof(keyboardInput{})) != expectedKeyboardInputSize {
		return fmt.Errorf("keyboardInput struct size=%d expected=%d", unsafe.Sizeof(keyboardInput{}), expectedKeyboardInputSize)
	}

	// Key down + key up in ONE SendInput call (array of 2 inputs). The old
	// two-call version with a sleep between could leave the key stuck down
	// if the second call failed (or the thread was preempted).
	inputs := buildKeyboardInputs(vk)

	n, _, err := procSendInput.Call(
		uintptr(len(inputs)),
		uintptr(unsafe.Pointer(&inputs[0])),
		unsafe.Sizeof(inputs[0]),
	)
	if n == 0 {
		lastErr := syscall.GetLastError()
		return fmt.Errorf("SendInput failed: %v (lastError=%v structSize=%d)", err, lastErr, unsafe.Sizeof(inputs[0]))
	}
	if n != uintptr(len(inputs)) {
		return fmt.Errorf("SendInput inserted %d of %d inputs", n, len(inputs))
	}
	return nil
}
