package service

import (
	"testing"
	"unsafe"
)

func TestElapsedTicks(t *testing.T) {
	tests := []struct {
		current uint32
		last    uint32
		want    uint64
	}{
		{100, 40, 60},
		{40, 40, 0},
		{0, 0, 0},
		{10, 0xFFFFFFF0, 26}, // wrapped: 16 ticks to boundary + 10
		{0, 0xFFFFFFFF, 1},   // wrapped by one tick
		{5, 10, 4294967291},  // almost full cycle (mod 2^32)
		{0xFFFFFFFF, 0, 4294967295},
	}
	for _, tt := range tests {
		if got := elapsedTicks(tt.current, tt.last); got != tt.want {
			t.Errorf("elapsedTicks(%d, %d) = %d, want %d", tt.current, tt.last, got, tt.want)
		}
	}
}

func TestBuildKeyboardInputs(t *testing.T) {
	inputs := buildKeyboardInputs(0x7E)
	if len(inputs) != 2 {
		t.Fatalf("buildKeyboardInputs returned %d inputs, want 2 (down+up)", len(inputs))
	}
	if inputs[0].Type != inputKeyboard || inputs[0].Vk != 0x7E || inputs[0].Flags != 0 {
		t.Errorf("key-down input = %+v, want type=%d vk=0x7E flags=0", inputs[0], inputKeyboard)
	}
	if inputs[1].Type != inputKeyboard || inputs[1].Vk != 0x7E || inputs[1].Flags != keyeventfKeyup {
		t.Errorf("key-up input = %+v, want type=%d vk=0x7E flags=keyeventfKeyup(%d)", inputs[1], inputKeyboard, keyeventfKeyup)
	}
	if got := int(unsafe.Sizeof(keyboardInput{})); got != expectedKeyboardInputSize {
		t.Errorf("keyboardInput size = %d, want %d (sizeof Win32 INPUT)", got, expectedKeyboardInputSize)
	}
}
