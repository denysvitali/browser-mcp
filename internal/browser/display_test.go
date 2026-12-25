package browser

import (
	"encoding/binary"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDisplayNeedsCookie(t *testing.T) {
	t.Parallel()
	d := newManager(t, nil).display
	raw, err := os.ReadFile(d.auth)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(d.auth); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("auth file: %v, %v", st.Mode(), err)
	}
	for cookie, want := range map[string]byte{"": 0, strings.Repeat("x", 16): 0, string(raw[len(raw)-16:]): 1} {
		if got := connectX(t, d.name, cookie); got != want {
			t.Errorf("cookie of %d bytes: status %d, want %d", len(cookie), got, want)
		}
	}
}

// connectX does the X11 handshake and returns its status: 0 refused, 1 accepted.
func connectX(t *testing.T, display, cookie string) byte {
	t.Helper()
	c, err := net.Dial("unix", "/tmp/.X11-unix/X"+strings.TrimPrefix(display, ":"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	protocol := authProtocol
	if cookie == "" {
		protocol = ""
	}
	msg := []byte{'l', 0, 11, 0, 0, 0} // little-endian, version 11.0
	msg = binary.LittleEndian.AppendUint16(msg, uint16(len(protocol)))
	msg = binary.LittleEndian.AppendUint16(msg, uint16(len(cookie)))
	msg = append(msg, 0, 0)
	for _, s := range []string{protocol, cookie} {
		msg = append(msg, s...)
		msg = append(msg, make([]byte, -len(s)&3)...)
	}
	if _, err := c.Write(msg); err != nil {
		t.Fatal(err)
	}
	status := make([]byte, 1)
	if _, err := io.ReadFull(c, status); err != nil {
		t.Fatal(err)
	}
	return status[0]
}

func TestDisplayOutlivesChromiumAndIsReplaced(t *testing.T) {
	t.Parallel()
	m := newManager(t, nil)
	first := m.display
	crash := func(pid int) {
		t.Helper()
		s := newSession(t, m)
		if pid == 0 {
			pid = s.proc.cmd.Process.Pid
		}
		syscall.Kill(-pid, syscall.SIGKILL)
		select {
		case <-s.Done():
		case <-time.After(30 * time.Second):
			t.Fatal("session survived the crash")
		}
	}
	crash(0)
	newSession(t, m)
	if m.display != first {
		t.Error("a Chromium crash replaced the display")
	}
	crash(first.cmd.Process.Pid)
	newSession(t, m)
	if m.display == first || !m.display.running() {
		t.Error("the dead display was not replaced")
	}
	last := m.display
	m.Close()
	if last.running() {
		t.Error("the display outlived the manager")
	}
}
