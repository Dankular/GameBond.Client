package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/tun"
)

var frameLock sync.Mutex

// inflightIn and inflightOut are when the stdin reader entered the call it is in (a device write or a control
// frame) and when the stdout writer started its write; 0 when idle. watchStalls dumps every goroutine to stderr the
// first time either stays put for stallDump, so the next time the stack stops reading the cause is on record
// (2026-12-20 03:13: one write to this process's stdin blocked for 188 s).
var inflightIn, inflightOut atomic.Int64

const stallDump = 3 * time.Second

func watchStalls() {
	go func() {
		dumped := false
		for range time.Tick(time.Second) {
			now := time.Now().UnixNano()
			inAge, outAge := ageOf(now, inflightIn.Load()), ageOf(now, inflightOut.Load())
			if inAge < stallDump && outAge < stallDump {
				dumped = false
				continue
			}
			if dumped {
				continue
			}
			dumped = true
			fmt.Fprintf(os.Stderr, "netstack stall: stdin reader stuck %s, stdout writer stuck %s; goroutines follow\n", inAge.Round(time.Millisecond), outAge.Round(time.Millisecond))
			pprof.Lookup("goroutine").WriteTo(os.Stderr, 2)
		}
	}()
}

func ageOf(now, since int64) time.Duration {
	if since == 0 {
		return 0
	}
	return time.Duration(now - since)
}

// Private child-process IPC: endpoint byte, uint16 length, then one IP packet.
// Endpoints 0/1 carry packets; endpoint 2 carries the test phase marker.
func writeFrame(endpoint byte, packet []byte) error {
	if len(packet) == 0 || len(packet) > 65535 {
		return fmt.Errorf("invalid frame length")
	}
	frameLock.Lock()
	defer frameLock.Unlock()
	inflightOut.Store(time.Now().UnixNano())
	defer inflightOut.Store(0)
	frame := make([]byte, 3+len(packet))
	frame[0] = endpoint
	binary.BigEndian.PutUint16(frame[1:3], uint16(len(packet)))
	copy(frame[3:], packet)
	_, err := io.Copy(os.Stdout, bytes.NewReader(frame))
	return err
}

func bridgeDevices(devices ...tun.Device) {
	watchStalls()
	for index, device := range devices {
		go func(index int, device tun.Device) {
			buffer, sizes := make([]byte, 65535), make([]int, 1)
			for {
				count, err := device.Read([][]byte{buffer}, sizes, 0)
				if err != nil {
					return
				}
				if count == 1 {
					if err := writeFrame(byte(index), buffer[:sizes[0]]); err != nil {
						return
					}
				}
			}
		}(index, device)
	}
	go func() {
		// One large buffered reader: the pipe's own buffer is a few KB, so reading a
		// header and a payload per packet straight from it made two system calls per
		// packet and let the writer block whenever this loop was descheduled.
		in := bufio.NewReaderSize(os.Stdin, 1<<20)
		for {
			var header [3]byte
			if _, err := io.ReadFull(in, header[:]); err != nil {
				return
			}
			length := int(binary.BigEndian.Uint16(header[1:]))
			if header[0] == 3 {
				if length < 2 || length > 4096 {
					return
				}
				packet := make([]byte, length)
				if _, err := io.ReadFull(in, packet); err != nil {
					return
				}
				inflightIn.Store(time.Now().UnixNano())
				handleControlFrame(packet)
				inflightIn.Store(0)
				continue
			}
			if int(header[0]) >= len(devices) || length < 20 || length > 1280 {
				return
			}
			packet := make([]byte, length)
			if _, err := io.ReadFull(in, packet); err != nil {
				return
			}
			inflightIn.Store(time.Now().UnixNano())
			_, err := devices[header[0]].Write([][]byte{packet}, 0)
			inflightIn.Store(0)
			if err != nil {
				return
			}
		}
	}()
}
