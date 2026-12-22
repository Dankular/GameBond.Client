//go:build windows

package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"gamebond.local/nativeedge/client"
)

// Windows logs "ephemeral ports ran out" (Tcpip 4205, 4227, 4231, 4266) after the fact and never says who held them, and by
// then the burst is over. This samples the socket tables once a second and journals the process holding the most sockets as
// soon as one holds an unusual number, so the next exhaustion names its owner.
var (
	iphlpapi         = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetTCPTable  = iphlpapi.NewProc("GetExtendedTcpTable")
	procGetUDPTable  = iphlpapi.NewProc("GetExtendedUdpTable")
	portWatchEvery   = time.Second
	portWatchMin     = 1500 // sockets held by one process before it is reported
	portWatchQuiet   = 30 * time.Second
	tcpTableOwnerAll = 5
	udpTableOwnerPID = 1
	afInet           = 2
)

// socketsByPID counts the IPv4 sockets each process holds, from the owner-PID table of the given kind.
func socketsByPID(proc *windows.LazyProc, class, rowSize, pidOffset int) (map[uint32]int, error) {
	size := uint32(64 << 10)
	var buf []byte
	for try := 0; try < 4; try++ {
		buf = make([]byte, size)
		r, _, _ := proc.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0, uintptr(afInet), uintptr(class), 0)
		if r == 0 {
			n := int(*(*uint32)(unsafe.Pointer(&buf[0])))
			out := map[uint32]int{}
			for i := 0; i < n && 4+(i+1)*rowSize <= len(buf); i++ {
				out[*(*uint32)(unsafe.Pointer(&buf[4+i*rowSize+pidOffset]))]++
			}
			return out, nil
		}
		if syscall.Errno(r) != syscall.ERROR_INSUFFICIENT_BUFFER {
			return nil, syscall.Errno(r)
		}
	}
	return nil, syscall.ERROR_INSUFFICIENT_BUFFER
}

func processName(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "?"
	}
	defer windows.CloseHandle(h)
	var buf [windows.MAX_PATH]uint16
	n := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &n) != nil {
		return "?"
	}
	p := windows.UTF16ToString(buf[:n])
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		p = p[i+1:]
	}
	return p
}

func startPortWatch(ctx context.Context, c *client.Client) {
	var lastNote time.Time
	tick := time.NewTicker(portWatchEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			udp, err1 := socketsByPID(procGetUDPTable, udpTableOwnerPID, 12, 8)
			tcp, err2 := socketsByPID(procGetTCPTable, tcpTableOwnerAll, 24, 20)
			if err1 != nil && err2 != nil {
				continue
			}
			type row struct {
				pid      uint32
				udp, tcp int
			}
			var rows []row
			seen := map[uint32]bool{}
			for pid, n := range udp {
				rows = append(rows, row{pid, n, tcp[pid]})
				seen[pid] = true
			}
			for pid, n := range tcp {
				if !seen[pid] {
					rows = append(rows, row{pid, 0, n})
				}
			}
			sort.Slice(rows, func(i, j int) bool { return rows[i].udp+rows[i].tcp > rows[j].udp+rows[j].tcp })
			if len(rows) == 0 || rows[0].pid == 0 || rows[0].udp+rows[0].tcp < portWatchMin || now.Sub(lastNote) < portWatchQuiet {
				continue
			}
			lastNote = now
			c.NoteAdapterEvent("evt:ports", fmt.Sprintf("%s pid %d holds %d UDP + %d TCP sockets", processName(rows[0].pid), rows[0].pid, rows[0].udp, rows[0].tcp))
		}
	}
}
