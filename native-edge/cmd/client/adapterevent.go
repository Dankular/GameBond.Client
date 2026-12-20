package main

import (
	"encoding/xml"
	"fmt"
	"strings"
	"time"
)

// Adapter events: what Windows itself logged about a network adapter (link up or down, driver reset, DHCP, Wi-Fi roam,
// profile change), journalled beside the tunnel's own link events so a line that goes quiet can be set against what the
// adapter did at that moment. The parsing and selection are here and platform independent; the reader is in
// adapterevents_windows.go.

type eventXML struct {
	System struct {
		Provider struct {
			Name string `xml:"Name,attr"`
		} `xml:"Provider"`
		EventID     uint32 `xml:"EventID"`
		Level       int    `xml:"Level"`
		RecordID    uint64 `xml:"EventRecordID"`
		Channel     string `xml:"Channel"`
		TimeCreated struct {
			At string `xml:"SystemTime,attr"`
		} `xml:"TimeCreated"`
	} `xml:"System"`
	EventData struct {
		Data []struct {
			Name  string `xml:"Name,attr"`
			Value string `xml:",chardata"`
		} `xml:"Data"`
	} `xml:"EventData"`
}

func parseEventXML(b []byte) (eventXML, error) {
	var e eventXML
	err := xml.Unmarshal(b, &e)
	return e, err
}

// networkProviders are the System-log sources that speak about adapters, links and addresses. Anything else in the System
// log counts only if its text names one of our adapters.
var networkProviders = map[string]bool{
	"Microsoft-Windows-NDIS": true, "Microsoft-Windows-Kernel-PnP": true, "Microsoft-Windows-NetworkProfile": true,
	"Microsoft-Windows-WLAN-AutoConfig": true, "Microsoft-Windows-DHCP-Client": true, "Dhcp": true, "Tcpip": true,
	"Microsoft-Windows-Iphlpsvc": true, "Microsoft-Windows-WLAN-Autoconfig": true, "Microsoft-Windows-Wired-AutoConfig": true,
	"e1dexpress": true, "e2fexpress": true, "rt640x64": true, "rt68cx21": true, "Netwtw10": true, "Netwtw14": true,
	"RtlWlanu": true, "Rtwlanu": true, "Rtwlane": true, "b57nd60a": true, "L1C63x64": true, "ndisrd": true,
	"Microsoft-Windows-Dhcpv6-Client": true,
}

// adapterEvent decides whether an event is about an adapter and, if so, what to journal: a source ("nic:Ethernet" when the
// text names one of our adapters, else "evt:<provider>") and a short note. message is the formatted event text; when empty
// the event's data values stand in for it.
// adapterNames is how one adapter is named: its connection name ("Ethernet") and the driver's description, which is the
// name Windows event text uses.
type adapterNames struct{ Name, Description string }

func adapterEvent(e eventXML, message string, adapters []adapterNames) (source, note string, ok bool) {
	text := message
	if text == "" {
		var parts []string
		for _, d := range e.EventData.Data {
			if v := strings.TrimSpace(d.Value); v != "" {
				if d.Name != "" {
					v = d.Name + "=" + v
				}
				parts = append(parts, v)
			}
		}
		text = strings.Join(parts, " ")
	}
	text = strings.Join(strings.Fields(text), " ")
	lower := strings.ToLower(text)
	named := ""
	for _, a := range adapters {
		for _, n := range []string{a.Name, a.Description} {
			if n != "" && strings.Contains(lower, strings.ToLower(n)) {
				named = a.Name
			}
		}
		if named != "" {
			break
		}
	}
	provider := e.System.Provider.Name
	if e.System.Channel == "System" && !networkProviders[provider] && named == "" {
		return "", "", false
	}
	short := strings.TrimPrefix(provider, "Microsoft-Windows-")
	source = "evt:" + short
	if named != "" {
		source = "nic:" + named
	}
	if len(text) > 160 {
		text = text[:160] + "…"
	}
	return source, fmt.Sprintf("%s %d L%d: %s", short, e.System.EventID, e.System.Level, text), true
}

// eventBudget keeps a flood of events (a driver resetting in a loop) from filling the journal: it admits adapterEventsPerMinute
// events a minute and, when the minute ends, journals how many it turned away.
type eventBudget struct {
	minute     int64
	admitted   int
	suppressed int
	note       func(string)
}

const adapterEventsPerMinute = 60

// take reports whether one more event may be journalled in the minute containing now.
func (b *eventBudget) take(now time.Time) bool {
	minute := now.Unix() / 60
	if minute != b.minute {
		if b.suppressed > 0 && b.note != nil {
			b.note(fmt.Sprintf("%d adapter events not journalled (over %d a minute)", b.suppressed, adapterEventsPerMinute))
		}
		b.minute, b.admitted, b.suppressed = minute, 0, 0
	}
	if b.admitted >= adapterEventsPerMinute {
		b.suppressed++
		return false
	}
	b.admitted++
	return true
}
