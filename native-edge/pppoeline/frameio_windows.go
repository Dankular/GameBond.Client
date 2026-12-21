//go:build windows

package pppoeline

import (
	"errors"

	"gamebond.local/nativeedge/pktfilter"
	"github.com/Dankular/GameBond.Core/pppoe"
)

// OpenFrameIO attaches the Windows Packet Filter driver to the adapter. The
// driver puts the adapter in tunnel mode (host traffic toward it is discarded),
// so use a dedicated NIC. Not exercised on a real Windows host from this build.
func OpenFrameIO(l Line) (pppoe.FrameIO, error) {
	if l.InterfaceID == "" {
		return nil, errors.New("pppoe on Windows needs \"interface_id\" (adapter GUID)")
	}
	dev, err := pktfilter.OpenDevice()
	if err != nil {
		return nil, err
	}
	a, err := pktfilter.Open(l.InterfaceID, dev)
	if err != nil {
		dev.Close()
		return nil, err
	}
	return a.OwnDriver(), nil
}
