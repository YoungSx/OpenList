//go:build linux && (386 || amd64 || arm || arm64 || loong64 || riscv64)

package v4l2m2m

import (
	"testing"
	"unsafe"
)

func TestV4L2IoctlABI(t *testing.T) {
	if unsafe.Sizeof(v4l2Capability{}) != 104 || unsafe.Sizeof(v4l2Fmtdesc{}) != 64 || unsafe.Sizeof(v4l2Frmsizeenum{}) != 44 {
		t.Fatal("V4L2 fixed-size ABI changed")
	}
	expectedSize, expectedOffset := uintptr(204), uintptr(4)
	if unsafe.Sizeof(uintptr(0)) == 8 {
		expectedSize, expectedOffset = 208, 8
	}
	var format v4l2Format
	if unsafe.Sizeof(format) != expectedSize || unsafe.Offsetof(format.Data) != expectedOffset {
		t.Fatalf("format size=%d data offset=%d", unsafe.Sizeof(format), unsafe.Offsetof(format.Data))
	}
}

func TestDriverQueuePolicyFollowsSelectedFormats(t *testing.T) {
	decoder := Caps{Decode: map[string]Size{"H264": {1920, 1080}}}
	encoder := Caps{Encode: map[string]Size{"H264": {1920, 1088}}}
	decoder.setQueueBuffers("meson-vdec")
	encoder.setQueueBuffers("meson-venc")
	merged := Caps{Decode: map[string]Size{}, Encode: map[string]Size{}}
	merged.add(decoder)
	merged.add(encoder)
	if merged.DecodeBuffers["H264"] != (QueueBuffers{Capture: 24, Output: 2}) || merged.EncodeBuffers["H264"] != (QueueBuffers{Output: 4}) {
		t.Fatalf("queue policy lost while merging devices: %+v", merged)
	}
	// A different selected device must not inherit Meson8b's memory policy.
	other := Caps{Decode: map[string]Size{"H264": {3840, 2160}}}
	other.setQueueBuffers("other-driver")
	merged.add(other)
	if len(merged.BufferOptions("h264_v4l2m2m", false)) != 0 ||
		len(merged.BufferOptions("libx264", true)) != 0 {
		t.Fatal("queue policy leaked to another driver or software codec")
	}
}
