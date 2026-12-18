// clockpoc measures how precisely this machine can wake a Go program at a requested instant, using the wait
// strategies the bond stack uses or could use. It has no dependencies.
//
//	go run . [-n 2000] [-pace-mbps 80] [-pace-secs 3]
//
// Part 1 asks each strategy to wake after a target delay and records how late it actually was.
// Part 2 uses each strategy as a packet pacer (one 1280-byte packet every size*8/rate seconds) and reports the rate
// achieved and the CPU it burned, which is what the 1 ms wait floor does to the server's sender.
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"sort"
	"syscall"
	"time"
)

// start is the monotonic reference; time.Since uses the monotonic clock.
var start = time.Now()

func now() int64 { return int64(time.Since(start)) } // nanoseconds

type strategy struct {
	name string
	wait func(deadline int64) // returns when now() >= deadline (or later, as late as the strategy allows)
	note string
}

var epfd int

func epollWaitMs(deadline int64) {
	// What edge/runtime_linux.go does: round the remaining time up to whole milliseconds, clamp to 0..2.
	ms := int((deadline - now() + 999_999) / 1_000_000)
	if ms <= 0 {
		return
	}
	if ms > 2 {
		ms = 2
	}
	var ev [1]syscall.EpollEvent
	syscall.EpollWait(epfd, ev[:], ms)
}

func nanosleep(deadline int64) {
	d := deadline - now()
	if d <= 0 {
		return
	}
	ts := syscall.NsecToTimespec(d)
	syscall.Nanosleep(&ts, nil)
}

func spin(deadline int64) {
	for now() < deadline {
	}
}

func spinYield(deadline int64) {
	for now() < deadline {
		runtime.Gosched()
	}
}

// hybrid sleeps until margin before the deadline, then spins: the usual way to get microsecond accuracy without
// burning a core between releases that are far apart.
func hybrid(margin int64) func(int64) {
	return func(deadline int64) {
		if d := deadline - now() - margin; d > 0 {
			time.Sleep(time.Duration(d))
		}
		for now() < deadline {
		}
	}
}

func strategies() []strategy {
	return []strategy{
		{"epoll_wait(ms) [server loop]", epollWaitMs, "whole-ms timeout, rounded up"},
		{"time.Sleep", func(d int64) {
			if r := d - now(); r > 0 {
				time.Sleep(time.Duration(r))
			}
		}, "Go runtime timer"},
		{"nanosleep syscall", nanosleep, "kernel hrtimer, no Go timer"},
		{"hybrid sleep+spin (200us)", hybrid(200_000), "sleep, then spin the last 200us"},
		{"hybrid sleep+spin (1ms)", hybrid(1_000_000), "sleep, then spin the last 1ms"},
		{"spin + Gosched", spinYield, "poll, yield between reads"},
		{"spin (busy poll)", spin, "poll, no yield"},
	}
}

func pct(s []int64, q float64) float64 { return float64(s[int(q*float64(len(s)-1))]) / 1000 } // ns -> us

func cpu() time.Duration {
	var r syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &r)
	return time.Duration(r.Utime.Nano() + r.Stime.Nano())
}

func main() {
	n := flag.Int("n", 2000, "samples per delay")
	mbps := flag.Float64("pace-mbps", 80, "paced rate for part 2")
	secs := flag.Float64("pace-secs", 3, "seconds per strategy in part 2")
	flag.Parse()
	runtime.LockOSThread()
	var err error
	if epfd, err = syscall.EpollCreate1(0); err != nil {
		fmt.Fprintln(os.Stderr, "epoll:", err)
		os.Exit(1)
	}

	// Clock itself.
	t0 := now()
	const reads = 1_000_000
	for i := 0; i < reads; i++ {
		now()
	}
	cost := float64(now()-t0) / reads
	fmt.Printf("CPUs=%d GOMAXPROCS=%d go=%s\nclock read cost: %.0f ns per read\n", runtime.NumCPU(), runtime.GOMAXPROCS(0), runtime.Version(), cost)
	var steps []int64
	for last, i := now(), 0; i < 200000; {
		if t := now(); t != last {
			steps = append(steps, t-last)
			last = t
			i++
		}
	}
	sort.Slice(steps, func(i, j int) bool { return steps[i] < steps[j] })
	fmt.Printf("smallest observable clock step: %d ns (median step %d ns)\n\n", steps[0], steps[len(steps)/2])

	fmt.Println("PART 1: wake-up lateness (microseconds late; negative is impossible by construction). Target delays 50us, 200us, 1ms.")
	fmt.Printf("%-30s %8s %9s %9s %9s %9s %9s\n", "strategy", "delay", "p50", "p90", "p99", "p99.9", "max")
	for _, s := range strategies() {
		for _, delay := range []int64{50_000, 200_000, 1_000_000} {
			late := make([]int64, 0, *n)
			for i := 0; i < *n; i++ {
				d := now() + delay
				s.wait(d)
				late = append(late, now()-d)
			}
			sort.Slice(late, func(i, j int) bool { return late[i] < late[j] })
			fmt.Printf("%-30s %7dus %9.1f %9.1f %9.1f %9.1f %9.1f\n", s.name, delay/1000, pct(late, .5), pct(late, .9), pct(late, .99), pct(late, .999), pct(late, 1))
		}
	}

	size := 1280.0
	interval := int64(size * 8 / (*mbps * 1e6) * 1e9)
	fmt.Printf("\nPART 2: pacer. One %.0f-byte packet every %d ns (%.0f Mbit/s). Each strategy waits for the next release time;\n"+
		"if it wakes late the schedule is NOT rebuilt (releases run in a catch-up burst), as a token-bucket pacer would,\n"+
		"so 'achieved' shows whether the strategy can hold the rate at all.\n", size, interval, *mbps)
	fmt.Printf("%-30s %10s %10s %11s %10s %10s\n", "strategy", "target", "achieved", "late p99", "cpu used", "wakeups/s")
	for _, s := range strategies() {
		runtime.GC()
		c0, t1 := cpu(), now()
		end := t1 + int64(*secs*1e9)
		next, sent, wakes := t1, 0, 0
		var late []int64
		for now() < end {
			s.wait(next)
			wakes++
			// release everything due (a catch-up burst after a late wake)
			for now() >= next {
				late = append(late, now()-next)
				sent++
				next += interval
			}
		}
		el := float64(now()-t1) / 1e9
		sort.Slice(late, func(i, j int) bool { return late[i] < late[j] })
		cpuUsed := float64(cpu()-c0) / 1e9 / el * 100
		fmt.Printf("%-30s %7.1f Mb %7.1f Mb %9.1fus %8.0f%% %10.0f\n", s.name, *mbps, float64(sent)*size*8/el/1e6, pct(late, .99), cpuUsed, float64(wakes)/el)
	}
	fmt.Println("\n(Numbers are for THIS machine and kernel. This box is a VM; run it on the real server host to see its floor.)")
}
