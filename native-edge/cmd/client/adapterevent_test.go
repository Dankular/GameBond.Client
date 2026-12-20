package main

import (
	"strings"
	"testing"
	"time"
)

const ndisLinkDown = `<Event xmlns="http://schemas.microsoft.com/win/2004/08/events/event"><System><Provider Name="Microsoft-Windows-NDIS"/><EventID Qualifiers="0">10400</EventID><Level>3</Level><TimeCreated SystemTime="2026-12-20T14:56:35.100Z"/><EventRecordID>9001</EventRecordID><Channel>System</Channel></System><EventData><Data Name="MiniportName">Realtek Gaming GbE Family Controller</Data><Data Name="Status">link down</Data></EventData></Event>`

const dnsNoise = `<Event xmlns="http://schemas.microsoft.com/win/2004/08/events/event"><System><Provider Name="Microsoft-Windows-DNS-Client"/><EventID>8016</EventID><Level>2</Level><TimeCreated SystemTime="2026-12-20T14:50:00.000Z"/><EventRecordID>9000</EventRecordID><Channel>System</Channel></System><EventData><Data Name="QueryName">example.test</Data></EventData></Event>`

func TestAdapterEventsAreKeptWhenTheyConcernAnAdapter(t *testing.T) {
	e, err := parseEventXML([]byte(ndisLinkDown))
	if err != nil {
		t.Fatal(err)
	}
	if e.System.EventID != 10400 || e.System.RecordID != 9001 || e.System.Provider.Name != "Microsoft-Windows-NDIS" {
		t.Fatalf("parsed %+v", e.System)
	}
	src, note, ok := adapterEvent(e, "", []adapterNames{{"Ethernet", "Realtek Gaming GbE Family Controller"}, {"WiFi 2", ""}})
	if !ok || src != "nic:Ethernet" || !strings.Contains(note, "NDIS 10400 L3") || !strings.Contains(note, "link down") {
		t.Fatalf("got %q %q %v", src, note, ok)
	}
	// With no adapter named in the text the event still counts: NDIS is a network provider.
	src, _, ok = adapterEvent(e, "A miniport reset", []adapterNames{{"WiFi 2", ""}})
	if !ok || src != "evt:NDIS" {
		t.Fatalf("got %q %v", src, ok)
	}
}

func TestUnrelatedSystemEventsAreIgnored(t *testing.T) {
	e, _ := parseEventXML([]byte(dnsNoise))
	if _, _, ok := adapterEvent(e, "", []adapterNames{{"Ethernet", ""}}); ok {
		t.Fatal("an unrelated System event was journalled")
	}
	// ...unless its text names one of the adapters.
	if src, _, ok := adapterEvent(e, "resolver on Ethernet failed", []adapterNames{{"Ethernet", ""}}); !ok || src != "nic:Ethernet" {
		t.Fatalf("got %q %v", src, ok)
	}
}

func TestAnEventFloodIsCappedAndReported(t *testing.T) {
	var said []string
	b := eventBudget{note: func(m string) { said = append(said, m) }}
	at := time.Unix(6000, 0)
	admitted := 0
	for i := 0; i < 500; i++ {
		if b.take(at) {
			admitted++
		}
	}
	if admitted != adapterEventsPerMinute || len(said) != 0 {
		t.Fatalf("admitted %d, said %v", admitted, said)
	}
	if !b.take(at.Add(time.Minute)) || len(said) != 1 || !strings.Contains(said[0], "440 adapter events") {
		t.Fatalf("next minute: %v", said)
	}
}
