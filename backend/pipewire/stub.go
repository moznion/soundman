//go:build !(linux && cgo && pipewire)

package pipewire

import (
	"context"
	"fmt"

	"github.com/moznion/soundman/pipeline"
)

// Overloads, Discontinuities, LateCallbacks and InputGaps are 0: nothing runs.
func Overloads() int64       { return 0 }
func Discontinuities() int64 { return 0 }
func LateCallbacks() int64   { return 0 }
func InputGaps() int64       { return 0 }

// Run reports ErrUnavailable: this binary was built without the native backend.
func Run(context.Context, Options, *pipeline.Pipeline) error {
	return fmt.Errorf("%w: built without it (rebuild on Linux with CGO_ENABLED=1 -tags pipewire and libpipewire-0.3 installed)", ErrUnavailable)
}
