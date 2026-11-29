package vlanshim

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// TAP-Windows6 control codes: CTL_CODE(FILE_DEVICE_UNKNOWN, n, METHOD_BUFFERED, FILE_ANY_ACCESS).
const (
	tapIoctlGetMAC         = 0x00220004 // function 1
	tapIoctlSetMediaStatus = 0x00220018 // function 6
	tapReadBuffer          = 2048
)

// TAP is one TAP-Windows6 virtual Ethernet adapter used as a VLAN port. Windows sees an ordinary
// NIC: it can run DHCP on it, hold several addresses, and pin sockets to it. Frames the OS sends
// are returned by Read; frames passed to Write appear to the OS as received from the wire.
type TAP struct {
	name   string
	handle windows.Handle
	mac    [6]byte

	frames chan []byte
	done   chan struct{}
	once   sync.Once

	wmu sync.Mutex
}

// OpenTAP opens the adapter with the given Windows connection name and marks its media connected.
func OpenTAP(name string) (*TAP, error) {
	guid, err := adapterGUID(name)
	if err != nil {
		return nil, err
	}
	path, err := windows.UTF16PtrFromString(`\\.\Global\` + guid + `.tap`)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_SYSTEM|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return nil, fmt.Errorf("vlanshim: open TAP %q: %w", name, err)
	}
	t := &TAP{name: name, handle: h, frames: make(chan []byte, 1024), done: make(chan struct{})}
	var n uint32
	if err := windows.DeviceIoControl(h, tapIoctlGetMAC, nil, 0, &t.mac[0], 6, &n, nil); err != nil {
		windows.CloseHandle(h)
		return nil, fmt.Errorf("vlanshim: TAP %q MAC: %w", name, err)
	}
	up := uint32(1)
	if err := windows.DeviceIoControl(h, tapIoctlSetMediaStatus, (*byte)(unsafe.Pointer(&up)), 4, (*byte)(unsafe.Pointer(&up)), 4, &n, nil); err != nil {
		windows.CloseHandle(h)
		return nil, fmt.Errorf("vlanshim: TAP %q media status: %w", name, err)
	}
	go t.readLoop()
	return t, nil
}

func (t *TAP) MAC() [6]byte { return t.mac }

func (t *TAP) readLoop() {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		close(t.frames)
		return
	}
	defer windows.CloseHandle(ev)
	buf := make([]byte, tapReadBuffer)
	for {
		select {
		case <-t.done:
			return
		default:
		}
		var ov windows.Overlapped
		ov.HEvent = ev
		_ = windows.ResetEvent(ev)
		var n uint32
		err := windows.ReadFile(t.handle, buf, &n, &ov)
		if err == windows.ERROR_IO_PENDING {
			err = windows.GetOverlappedResult(t.handle, &ov, &n, true)
		}
		if err != nil {
			select {
			case <-t.done:
			default:
				close(t.frames) // adapter went away: Read reports it as closed
			}
			return
		}
		if n == 0 {
			continue
		}
		f := append([]byte(nil), buf[:n]...)
		select {
		case t.frames <- f:
		default: // reader is behind: drop rather than block the OS stack
		}
	}
}

// Read returns the next frame the OS sent on this adapter, or nil after timeout.
func (t *TAP) Read(timeout time.Duration) ([]byte, error) {
	select {
	case f, ok := <-t.frames:
		if !ok {
			return nil, errors.New("adapter closed")
		}
		return f, nil
	case <-t.done:
		return nil, errors.New("adapter closed")
	case <-time.After(timeout):
		return nil, nil
	}
}

// Write delivers a frame to the OS as if it arrived from the wire.
func (t *TAP) Write(frame []byte) error {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ev)
	var ov windows.Overlapped
	ov.HEvent = ev
	var n uint32
	err = windows.WriteFile(t.handle, frame, &n, &ov)
	if err == windows.ERROR_IO_PENDING {
		err = windows.GetOverlappedResult(t.handle, &ov, &n, true)
	}
	return err
}

// Close releases the adapter; the OS sees its media disconnect.
func (t *TAP) Close() error {
	t.once.Do(func() {
		close(t.done)
		_ = windows.CancelIoEx(t.handle, nil)
		windows.CloseHandle(t.handle)
	})
	return nil
}

// adapterGUID returns the {GUID} of the adapter with the given connection name.
func adapterGUID(name string) (string, error) {
	var size uint32 = 15000
	for i := 0; i < 3; i++ {
		buf := make([]byte, size)
		aa := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, windows.GAA_FLAG_INCLUDE_ALL_INTERFACES, 0, aa, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err != nil {
			return "", err
		}
		for a := aa; a != nil; a = a.Next {
			if strings.EqualFold(windows.UTF16PtrToString(a.FriendlyName), name) {
				return windows.BytePtrToString(a.AdapterName), nil
			}
		}
		return "", fmt.Errorf("vlanshim: no adapter named %q", name)
	}
	return "", errors.New("vlanshim: adapter list changed while reading it")
}

// tapctl is OpenVPN's adapter tool; it needs an elevated process.
func tapctl(args ...string) (string, error) {
	path, err := exec.LookPath("tapctl.exe")
	if err != nil {
		path = `C:\Program Files\OpenVPN\bin\tapctl.exe`
	}
	var out bytes.Buffer
	cmd := exec.Command(path, args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// EnsureTAP creates the named TAP adapter if it does not exist yet. It never touches an adapter
// that is already there, so a restart does not reset its address configuration.
func EnsureTAP(name string) error {
	if _, err := adapterGUID(name); err == nil {
		return nil
	}
	if out, err := tapctl("create", "--name", name); err != nil {
		return fmt.Errorf("vlanshim: create TAP %q: %v: %s", name, err, out)
	}
	return nil
}
