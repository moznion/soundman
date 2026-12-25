package main

import "unsafe"

// Buffers shared with JavaScript. They are globals, so their addresses are fixed.
var (
	eng     engine
	input   [maxFrames * channels]float32
	output  [maxFrames * channels]float32
	text    []byte // configuration written by JavaScript
	message []byte // error of the last call
)

// result stores err for error_ptr and returns its length; 0 means success.
func result(err error) int32 {
	message = nil
	if err != nil {
		message = []byte(err.Error())
	}
	return int32(len(message)) //nolint:gosec // G115: error messages are short
}

//go:wasmexport input_ptr
func inputPtr() unsafe.Pointer { return unsafe.Pointer(&input) }

//go:wasmexport output_ptr
func outputPtr() unsafe.Pointer { return unsafe.Pointer(&output) }

//go:wasmexport max_frames
func maxFramesExport() int32 { return maxFrames }

//go:wasmexport error_ptr
func errorPtr() unsafe.Pointer { return unsafe.Pointer(unsafe.SliceData(message)) }

// textAlloc returns a buffer of n bytes for the configuration that the next call to
// validate or load reads.
//
//go:wasmexport text_alloc
func textAlloc(n int32) unsafe.Pointer {
	text = make([]byte, max(n, 0))
	return unsafe.Pointer(unsafe.SliceData(text))
}

//go:wasmexport validate
func validateExport(rate int32) int32 {
	_, err := buildChain(text, int(rate))
	return result(err)
}

//go:wasmexport start
func startExport(rate int32) int32 { return result(eng.start(int(rate))) }

//go:wasmexport load
func loadExport() int32 { return result(eng.load(text)) }

//go:wasmexport set_bypass
func setBypassExport(bypass int32) { eng.setBypass(bypass != 0) }

//go:wasmexport process
func processExport(frames int32) {
	n := min(max(int(frames), 0), maxFrames) * channels
	eng.process(input[:n], output[:n])
}
