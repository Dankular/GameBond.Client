package main

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// listAdapters enumerates the IPv4-capable adapters the way the promiscuous watcher already does.
func listAdapters() ([]adapterInfo, error) {
	size := uint32(32 * 1024)
	for i := 0; i < 4; i++ {
		buf := make([]byte, size)
		aa := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, windows.GAA_FLAG_SKIP_ANYCAST|windows.GAA_FLAG_SKIP_MULTICAST|windows.GAA_FLAG_SKIP_DNS_SERVER|windows.GAA_FLAG_INCLUDE_GATEWAYS, 0, aa, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("GetAdaptersAddresses: %w", err)
		}
		var out []adapterInfo
		for ; aa != nil; aa = aa.Next {
			if aa.IfType == windows.IF_TYPE_SOFTWARE_LOOPBACK || aa.IfType == windows.IF_TYPE_TUNNEL {
				continue
			}
			a := adapterInfo{
				ID:          windows.BytePtrToString(aa.AdapterName),
				Alias:       windows.UTF16PtrToString(aa.FriendlyName),
				Description: windows.UTF16PtrToString(aa.Description),
				Up:          aa.OperStatus == windows.IfOperStatusUp,
				HasGateway:  aa.FirstGatewayAddress != nil,
			}
			if n := int(aa.PhysicalAddressLength); n > 0 && n <= len(aa.PhysicalAddress) {
				a.MAC = fmt.Sprintf("%x", aa.PhysicalAddress[:n])
			}
			out = append(out, a)
		}
		return out, nil
	}
	return nil, fmt.Errorf("GetAdaptersAddresses: buffer kept growing")
}
