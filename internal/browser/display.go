package browser

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// display is a private Xvfb server. Chromium runs headed on it, because sites
// such as The New York Times block headless browsers. Xvfb chooses a free
// display number and reports it on the pipe behind fd 3.
type display struct {
	cmd      *exec.Cmd
	exited   chan struct{}
	stderr   tail
	stopOnce sync.Once
}

func startDisplay(binary string, width, height int) (*display, string, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, "", err
	}
	d := &display{exited: make(chan struct{})}
	d.cmd = exec.Command(binary,
		"-displayfd", "3", // w is fd 3 in the child
		"-screen", "0", fmt.Sprintf("%dx%dx24", width, height),
		"-nolisten", "tcp",
	)
	d.cmd.ExtraFiles = []*os.File{w}
	d.cmd.Stderr = &d.stderr
	d.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	d.cmd.WaitDelay = 2 * time.Second
	if err := d.cmd.Start(); err != nil {
		r.Close()
		w.Close()
		return nil, "", err
	}
	w.Close()
	go func() {
		d.cmd.Wait()
		close(d.exited)
	}()
	r.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := bufio.NewReader(r).ReadString('\n')
	r.Close()
	if err != nil {
		d.stop()
		return nil, "", fmt.Errorf("Xvfb did not start: %w\n%s", err, d.stderr.String())
	}
	return d, ":" + strings.TrimSpace(line), nil
}

// stop ends Xvfb, first politely so it removes its display socket.
func (d *display) stop() {
	if d == nil {
		return
	}
	d.stopOnce.Do(func() {
		select {
		case <-d.exited:
			return
		default:
		}
		syscall.Kill(-d.cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-d.exited:
		case <-time.After(time.Second):
			syscall.Kill(-d.cmd.Process.Pid, syscall.SIGKILL)
			<-d.exited
		}
	})
}
