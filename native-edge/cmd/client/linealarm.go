package main

import (
	"fmt"
	"strings"

	"github.com/Dankular/GameBond.Core/bond"
)

// A bond that has lost a line still passes traffic, so nothing looks wrong until the second line goes too.
// lineWatch raises that early: "single_line" once fewer than two configured lines have been healthy for
// lineAlarmTicks ticks (a tick is about a second), and "no_line" once none has for noLineAlarmTicks.
// Like the other transport alarms it only reports: it changes no behaviour.
const (
	lineAlarmTicks   = 5
	noLineAlarmTicks = 3
)

type lineWatch struct {
	single, none int
}

// observe takes each configured line's name and health, in slot order, and returns the alarms active now.
func (w *lineWatch) observe(names []string, healthy []bool) []bond.Alarm {
	up := 0
	var down []string
	for i, h := range healthy {
		if h {
			up++
		} else if i < len(names) {
			down = append(down, names[i])
		}
	}
	if len(healthy) < 2 { // a single-line setup has nothing to lose
		w.single, w.none = 0, 0
		return nil
	}
	if up < 2 {
		w.single++
	} else {
		w.single = 0
	}
	if up == 0 {
		w.none++
	} else {
		w.none = 0
	}
	var alarms []bond.Alarm
	if w.none >= noLineAlarmTicks {
		alarms = append(alarms, bond.Alarm{Kind: "no_line", Link: 0, Detail: "no line is healthy: traffic cannot leave this PC through the bond"})
	} else if w.single >= lineAlarmTicks {
		alarms = append(alarms, bond.Alarm{Kind: "single_line", Link: 0, Detail: fmt.Sprintf("running on one line; down: %s. A second failure takes the network down", strings.Join(down, ", "))})
	}
	return alarms
}
