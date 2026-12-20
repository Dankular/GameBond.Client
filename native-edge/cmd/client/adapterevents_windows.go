//go:build windows

package main

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"gamebond.local/nativeedge/client"
	"gamebond.local/nativeedge/uplink"
)

var (
	wevtapi              = windows.NewLazySystemDLL("wevtapi.dll")
	procEvtQuery         = wevtapi.NewProc("EvtQuery")
	procEvtNext          = wevtapi.NewProc("EvtNext")
	procEvtRender        = wevtapi.NewProc("EvtRender")
	procEvtClose         = wevtapi.NewProc("EvtClose")
	procEvtOpenPublisher = wevtapi.NewProc("EvtOpenPublisherMetadata")
	procEvtFormatMessage = wevtapi.NewProc("EvtFormatMessage")
)

const (
	evtQueryChannelPath      = 0x1
	evtQueryForward          = 0x100
	evtQueryReverse          = 0x200
	evtQueryTolerateErrors   = 0x1000
	evtRenderEventXML        = 1
	evtFormatMessageEvent    = 1
	adapterEventPollInterval = 2 * time.Second
)

// adapterChannels are the Windows event logs that carry adapter, link, address and Wi-Fi events. A channel that does not
// exist on this machine is skipped.
var adapterChannels = []string{
	"System",
	"Microsoft-Windows-NDIS/Operational",
	"Microsoft-Windows-NetworkProfile/Operational",
	"Microsoft-Windows-WLAN-AutoConfig/Operational",
	"Microsoft-Windows-Dhcp-Client/Admin",
	"Microsoft-Windows-Dhcpv6-Client/Admin",
	"Microsoft-Windows-Kernel-PnP/Device Configuration",
	"Microsoft-Windows-Wired-AutoConfig/Operational",
	"Microsoft-Windows-NlaSvc/Operational",
}

func evtClose(h uintptr) { procEvtClose.Call(h) }

func evtQuery(channel, query string, flags uint32) (uintptr, error) {
	c, err := windows.UTF16PtrFromString(channel)
	if err != nil {
		return 0, err
	}
	q, err := windows.UTF16PtrFromString(query)
	if err != nil {
		return 0, err
	}
	h, _, callErr := procEvtQuery.Call(0, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(q)), uintptr(flags))
	if h == 0 {
		return 0, callErr
	}
	return h, nil
}

// evtNext returns up to len(out) event handles; none when the result set is exhausted.
func evtNext(set uintptr, out []uintptr) int {
	var n uint32
	r, _, _ := procEvtNext.Call(set, uintptr(len(out)), uintptr(unsafe.Pointer(&out[0])), 0, 0, uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return 0
	}
	return int(n)
}

func evtXML(ev uintptr) []byte {
	var used, props uint32
	procEvtRender.Call(0, ev, evtRenderEventXML, 0, 0, uintptr(unsafe.Pointer(&used)), uintptr(unsafe.Pointer(&props)))
	if used == 0 {
		return nil
	}
	buf := make([]uint16, used/2+1)
	r, _, _ := procEvtRender.Call(0, ev, evtRenderEventXML, uintptr(used), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&used)), uintptr(unsafe.Pointer(&props)))
	if r == 0 {
		return nil
	}
	return []byte(windows.UTF16ToString(buf))
}

// evtMessage formats the event's own message text; empty when the provider's message file is not available.
func evtMessage(provider string, ev uintptr) string {
	p, err := windows.UTF16PtrFromString(provider)
	if err != nil {
		return ""
	}
	meta, _, _ := procEvtOpenPublisher.Call(0, uintptr(unsafe.Pointer(p)), 0, 0, 0)
	if meta == 0 {
		return ""
	}
	defer evtClose(meta)
	var used uint32
	procEvtFormatMessage.Call(meta, ev, 0, 0, 0, evtFormatMessageEvent, 0, 0, uintptr(unsafe.Pointer(&used)))
	if used == 0 || used > 1<<16 {
		return ""
	}
	buf := make([]uint16, used+1)
	r, _, _ := procEvtFormatMessage.Call(meta, ev, 0, 0, 0, evtFormatMessageEvent, uintptr(used), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&used)))
	if r == 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}

// newestRecordID is the record id of the newest event in a channel, so polling starts after what is already there.
func newestRecordID(channel string) (uint64, bool) {
	set, err := evtQuery(channel, "*", evtQueryChannelPath|evtQueryReverse|evtQueryTolerateErrors)
	if err != nil {
		return 0, false
	}
	defer evtClose(set)
	var h [1]uintptr
	if evtNext(set, h[:]) == 0 {
		return 0, true // the channel exists and is empty
	}
	defer evtClose(h[0])
	e, err := parseEventXML(evtXML(h[0]))
	if err != nil {
		return 0, true
	}
	return e.System.RecordID, true
}

// startAdapterEvents journals what Windows logs about network adapters while the client runs: from now on, every event in the
// adapter-related channels that concerns a network provider or names one of this client's adapters, as a component event
// (source "nic:<adapter>" or "evt:<provider>"). It polls by event record id, so nothing is read twice and a burst loses nothing.
func startAdapterEvents(ctx context.Context, c *client.Client) {
	last := map[string]uint64{}
	for _, ch := range adapterChannels {
		if id, ok := newestRecordID(ch); ok {
			last[ch] = id
		}
	}
	tick := time.NewTicker(adapterEventPollInterval)
	defer tick.Stop()
	var names []adapterNames
	budget := eventBudget{note: func(m string) { c.NoteAdapterEvent("evt:flood", m) }}
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if n%15 == 0 { // adapter names change on re-plug
			names = names[:0]
			if rows, err := uplink.Adapters(); err == nil {
				for _, a := range rows {
					names = append(names, adapterNames{a.Name, a.Description})
				}
			}
		}
		for ch, after := range last {
			query := fmt.Sprintf("*[System[EventRecordID>%d]]", after)
			set, err := evtQuery(ch, query, evtQueryChannelPath|evtQueryForward|evtQueryTolerateErrors)
			if err != nil {
				continue
			}
			var batch [32]uintptr
			for {
				got := evtNext(set, batch[:])
				if got == 0 {
					break
				}
				for _, h := range batch[:got] {
					if e, err := parseEventXML(evtXML(h)); err == nil {
						if e.System.RecordID > last[ch] {
							last[ch] = e.System.RecordID
						}
						if src, note, ok := adapterEvent(e, evtMessage(e.System.Provider.Name, h), names); ok {
							if budget.take(time.Now()) {
								c.NoteAdapterEvent(src, strings.TrimSpace(note))
							}
						}
					}
					evtClose(h)
				}
			}
			evtClose(set)
		}
	}
}
