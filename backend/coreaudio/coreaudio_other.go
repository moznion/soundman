//go:build !darwin || !cgo

package coreaudio

import (
	"context"
	"errors"

	"github.com/moznion/soundman/pipeline"
)

// Overloads returns 0: there is no Core Audio backend in this build.
func Overloads() int64 { return 0 }

// Discontinuities returns 0: there is no Core Audio backend in this build.
func Discontinuities() int64 { return 0 }

// LateCallbacks returns 0: there is no Core Audio backend in this build.
func LateCallbacks() int64 { return 0 }

// InputGaps returns 0: there is no Core Audio backend in this build.
func InputGaps() int64 { return 0 }

// Run always fails: the Core Audio backend needs macOS and cgo.
func Run(context.Context, Options, *pipeline.Pipeline) error {
	return errors.New("this binary was built without Core Audio support (build on macOS with CGO_ENABLED=1)")
}
