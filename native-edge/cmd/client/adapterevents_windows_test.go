//go:build windows

package main

import "testing"

// The reader's calls into the Windows event log work: it finds the newest record of the System log, reads the events after
// an earlier record, parses them and formats their messages.
func TestEventLogReaderReadsTheSystemLog(t *testing.T) {
	newest, ok := newestRecordID("System")
	if !ok || newest == 0 {
		t.Skip("System log not readable or empty on this machine")
	}
	set, err := evtQuery("System", "*[System[EventRecordID>"+uitoa(newest-50)+"]]", evtQueryChannelPath|evtQueryForward|evtQueryTolerateErrors)
	if err != nil {
		t.Fatal(err)
	}
	defer evtClose(set)
	var batch [16]uintptr
	got := evtNext(set, batch[:])
	if got == 0 {
		t.Fatal("no events returned for the newest 50 records")
	}
	formatted := 0
	for _, h := range batch[:got] {
		e, err := parseEventXML(evtXML(h))
		if err != nil || e.System.RecordID <= newest-50 || e.System.Provider.Name == "" {
			t.Fatalf("event did not parse: %+v %v", e.System, err)
		}
		if evtMessage(e.System.Provider.Name, h) != "" {
			formatted++
		}
		evtClose(h)
	}
	t.Logf("%d events read, %d with a formatted message", got, formatted)
}

func uitoa(n uint64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
