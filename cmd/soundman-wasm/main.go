// Command soundman-wasm is the audio engine of the browser demo in web/. Built for
// GOOS=wasip1 with -buildmode=c-shared, it is a library whose exported functions
// (exports_wasip1.go) are called by web/engine.js; main is never run.
package main

func main() {}
