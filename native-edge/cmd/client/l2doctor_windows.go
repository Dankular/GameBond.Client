package main

import (
	"golang.org/x/sys/windows"
	"strings"
	"unsafe"
)

// adapterRxPackets is how many frames the bridge adapter's driver has received since it came up, from the
// interface counters. It counts what reached the NIC, not what the packet-filter tap delivered to the bridge,
// so comparing the two shows a tap that has gone deaf while the wire is busy.
func adapterRxPackets(interfaceID string) (uint64, bool) {
	g, err := windows.GUIDFromString("{" + strings.Trim(interfaceID, "{} ") + "}")
	if err != nil {
		return 0, false
	}
	var luid uint64
	if r, _, _ := procGuidToLuid.Call(uintptr(unsafe.Pointer(&g)), uintptr(unsafe.Pointer(&luid))); r != 0 {
		return 0, false
	}
	row := windows.MibIfRow2{InterfaceLuid: luid}
	if err := windows.GetIfEntry2Ex(0, &row); err != nil {
		return 0, false
	}
	return row.InUcastPkts + row.InNUcastPkts, true
}

// cycleBridgeAdapter disables and re-enables the bridge adapter, the same reset a person does by hand.
func cycleBridgeAdapter(interfaceID string) error {
	alias, err := adapterAlias(interfaceID)
	if err != nil {
		return err
	}
	return newAdapterManager().cycle(alias)
}
