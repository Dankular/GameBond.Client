package main

import (
	"time"

	"github.com/Dankular/GameBond.Core/bond"
)

// routedFramePolicy is the classification the L2 bridge gives a frame it forwards, as a queued packet
// without its payload. The routed LAN files it under the device's flow so the NAT'd packet that leaves the
// bond NIC keeps the device's priority, duplication and queue limits.
func routedFramePolicy(classifier *bond.Classifier, frame []byte, now time.Time) (bond.QueuedPacket, bool) {
	if classifier == nil {
		return bond.QueuedPacket{}, false
	}
	c, _, err := classifier.ClassifyFrame(frame, now)
	if err != nil {
		return bond.QueuedPacket{}, false
	}
	q := bond.QueuedPacket{Flow: c.Info.Flow, Priority: c.Policy.Priority, Replicate: c.Policy.Replicate, Tag: c.Tag,
		ClassCapacity: c.Policy.Capacity, Expires: now.Add(5 * time.Second)}
	if c.Policy.MaxAgeMS > 0 {
		q.Expires = now.Add(time.Duration(c.Policy.MaxAgeMS * float64(time.Millisecond)))
	}
	return q, true
}
