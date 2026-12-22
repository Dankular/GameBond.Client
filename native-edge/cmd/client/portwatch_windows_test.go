//go:build windows

package main

import (
	"os"
	"testing"
)

// The socket tables are read through iphlpapi; this process owns at least one socket, so it must appear in both.
func TestSocketTablesNameTheOwningProcess(t *testing.T) {
	udp, err := socketsByPID(procGetUDPTable, udpTableOwnerPID, 12, 8)
	if err != nil || len(udp) == 0 {
		t.Fatal("UDP table not read", err, len(udp))
	}
	tcp, err := socketsByPID(procGetTCPTable, tcpTableOwnerAll, 24, 20)
	if err != nil || len(tcp) == 0 {
		t.Fatal("TCP table not read", err, len(tcp))
	}
	if n := processName(uint32(os.Getpid())); n == "?" || n == "" {
		t.Fatal("own process name not resolved", n)
	}
}
