package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"gamebond.local/nativeedge/homenet"
	"gamebond.local/nativeedge/procjob"
)

const createNoWindow = 0x08000000

// homenetDir is HomeNet's folder, next to the client root (D:\Dev Proj\Speedify -> D:\Dev Proj\HomeNet).
func (h *assistantHost) homenetDir() string {
	root := h.abs(".")
	return filepath.Join(filepath.Dir(root), "HomeNet")
}

// childProc is the running HomeNet; Wait reaps it once and closes the log files it was writing.
type childProc struct {
	cmd   *exec.Cmd
	files []*os.File
}

func (c *childProc) Wait() error {
	err := c.cmd.Wait()
	for _, f := range c.files {
		f.Close()
	}
	return err
}
func (c *childProc) Kill() error { return c.cmd.Process.Kill() }

// findPython looks for the interpreter HomeNet runs under: HOMENET_PYTHON, then PATH, then the usual install folders.
func findPython() (string, error) {
	if p := os.Getenv("HOMENET_PYTHON"); p != "" {
		return p, nil
	}
	if p, err := exec.LookPath("python.exe"); err == nil {
		return p, nil
	}
	for _, pat := range []string{`C:\Python3*\python.exe`, `C:\Program Files\Python3*\python.exe`, os.Getenv("LOCALAPPDATA") + `\Programs\Python\Python3*\python.exe`} {
		if m, _ := filepath.Glob(pat); len(m) > 0 {
			return m[len(m)-1], nil
		}
	}
	return "", fmt.Errorf("python.exe not found (set HOMENET_PYTHON)")
}

// superviseHomeNet runs HomeNet while the client runs. HomeNet reads its own .env (run.py); this process passes nothing
// secret, never reads the file, and sends the child's output to HomeNet's own log folder. The child is in a job object,
// so it cannot outlive the tray.
func (h *assistantHost) superviseHomeNet(ctx context.Context, sample func() map[string]any, logf func(string, ...any)) {
	dir := h.homenetDir()
	if _, err := os.Stat(filepath.Join(dir, "run.py")); err != nil {
		logf("homenet: %s has no run.py; not starting it", dir)
		return
	}
	job, _ := procjob.New() // nil on failure: the supervisor still stops the child on exit
	sup := &homenet.Supervisor{
		Running: func() bool { return sample()["state"] == "running" },
		Alive: func(c context.Context) bool {
			d := net.Dialer{Timeout: 800 * time.Millisecond}
			conn, err := d.DialContext(c, "tcp", "127.0.0.1:8081")
			if err != nil {
				return false
			}
			conn.Close()
			return true
		},
		Log:   logf,
		Tick:  time.Second,
		Grace: time.Second, // HomeNet copes with forwards that are a moment late; being up with the client matters more
		Start: func() (homenet.Proc, error) {
			py, err := findPython()
			if err != nil {
				return nil, err
			}
			logDir := filepath.Join(dir, ".runtime", "router-api-logs")
			_ = os.MkdirAll(logDir, 0o700)
			out, err := os.OpenFile(filepath.Join(logDir, "stdout.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				return nil, err
			}
			errf, err := os.OpenFile(filepath.Join(logDir, "stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				out.Close()
				return nil, err
			}
			cmd := exec.Command(py, "-u", "run.py")
			cmd.Dir = dir
			cmd.Stdout, cmd.Stderr = out, errf
			cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
			if err := cmd.Start(); err != nil {
				out.Close()
				errf.Close()
				return nil, err
			}
			if job != nil {
				_ = job.Add(cmd.Process.Pid)
			}
			return &childProc{cmd: cmd, files: []*os.File{out, errf}}, nil
		},
	}
	h.homenetSup = sup
	sup.Run(ctx)
	if job != nil {
		job.Close()
	}
}
