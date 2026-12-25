package browser

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// display is a private Xvfb server. Chromium runs headed on it, because sites
// such as The New York Times block headless browsers. It outlives Chromium
// crashes, and only clients that can read the auth file may connect.
type display struct {
	name   string // for DISPLAY
	auth   string // for XAUTHORITY
	cmd    *exec.Cmd
	exited chan struct{}
	stderr tail
}

func startDisplay(binary, auth string, width, height int) (*display, error) {
	if err := os.WriteFile(auth, xauthority(rand.Text()[:16]), 0o600); err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	d := &display{auth: auth, exited: make(chan struct{})}
	d.cmd = exec.Command(binary,
		"-displayfd", "3", // picks a free display and writes its number to w
		"-screen", "0", fmt.Sprintf("%dx%dx24", width, height),
		"-auth", auth,
		"-nolisten", "tcp",
		"-noreset", // stay up when Chromium, the only client, goes away
	)
	d.cmd.ExtraFiles = []*os.File{w}
	d.cmd.Stderr = &d.stderr
	d.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	d.cmd.WaitDelay = 2 * time.Second
	err = d.cmd.Start()
	w.Close()
	if err != nil {
		return nil, err
	}
	go func() {
		d.cmd.Wait()
		close(d.exited)
	}()
	r.SetReadDeadline(time.Now().Add(10 * time.Second))
	number, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		d.stop()
		return nil, fmt.Errorf("no display number: %w\n%s", err, d.stderr.String())
	}
	d.name = ":" + strings.TrimSpace(number)
	return d, nil
}

func (d *display) running() bool {
	select {
	case <-d.exited:
		return false
	default:
		return true
	}
}

// stop ends Xvfb, first politely so it removes its socket and lock file.
func (d *display) stop() {
	if !d.running() {
		return
	}
	syscall.Kill(-d.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-d.exited:
	case <-time.After(time.Second):
		syscall.Kill(-d.cmd.Process.Pid, syscall.SIGKILL)
		<-d.exited
	}
}

const authProtocol = "MIT-MAGIC-COOKIE-1"

// xauthority encodes an Xauthority file with one cookie that is valid for any
// display, because the number is not known before Xvfb starts.
func xauthority(cookie string) []byte {
	b := []byte{0xff, 0xff}                                        // FamilyWild
	for _, field := range []string{"", "", authProtocol, cookie} { // address, display number, protocol, secret
		b = binary.BigEndian.AppendUint16(b, uint16(len(field)))
		b = append(b, field...)
	}
	return b
}
