//go:build !linux && !windows

package pppoeline

import (
	"errors"

	"github.com/Dankular/GameBond.Core/pppoe"
)

// OpenFrameIO is unavailable on this platform.
func OpenFrameIO(Line) (pppoe.FrameIO, error) {
	return nil, errors.New("pppoe raw frame access is not implemented on this platform")
}
