package gvisorlink

import (
	"encoding/binary"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// fillZeroUDPChecksum gives an unfragmented IPv4 UDP datagram whose checksum field is zero ("no
// checksum", legal for IPv4) a real checksum, in place. gVisor's NAT updates the checksum
// incrementally, which turns zero into an arbitrary nonzero value, so a zero-checksum flow would
// leave the client with a checksum the exit rightly rejects. Linux's NAT leaves such datagrams
// alone; computing the checksum before translation gives the same end result.
func fillZeroUDPChecksum(ip []byte) {
	if len(ip) < header.IPv4MinimumSize+header.UDPMinimumSize || ip[9] != uint8(header.UDPProtocolNumber) {
		return
	}
	ihl := int(ip[0]&0x0f) * 4
	total := int(binary.BigEndian.Uint16(ip[2:4]))
	if ihl < header.IPv4MinimumSize || total < ihl+header.UDPMinimumSize || total > len(ip) {
		return
	}
	if binary.BigEndian.Uint16(ip[6:8])&0x3fff != 0 { // a fragment: the checksum covers the whole datagram
		return
	}
	udp := ip[ihl:total]
	if udp[6] != 0 || udp[7] != 0 {
		return
	}
	n := int(binary.BigEndian.Uint16(udp[4:6]))
	if n < header.UDPMinimumSize || n > len(udp) {
		return
	}
	udp = udp[:n]
	pseudo := header.PseudoHeaderChecksum(header.UDPProtocolNumber, tcpip.AddrFrom4([4]byte(ip[12:16])), tcpip.AddrFrom4([4]byte(ip[16:20])), uint16(n))
	sum := ^checksum.Checksum(udp, pseudo)
	if sum == 0 {
		sum = 0xffff // zero would mean "no checksum" again
	}
	binary.BigEndian.PutUint16(udp[6:8], sum)
}
