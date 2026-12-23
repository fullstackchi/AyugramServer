package recorder_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// startInTerminal starts this program in a new pseudo-terminal.
func startInTerminal(t testing.TB, args, env []string) (in io.Writer, out io.Reader, p *os.Process, finish func()) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	control := func(request uintptr, value *uint32) {
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), request, uintptr(unsafe.Pointer(value))); e != 0 {
			t.Fatal(e)
		}
	}
	var number, locked uint32
	control(syscall.TIOCSPTLCK, &locked)
	control(syscall.TIOCGPTN, &number)
	slave, err := os.OpenFile(fmt.Sprint("/dev/pts/", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(self, args...)
	c.Env, c.Stdin, c.Stdout, c.Stderr = env, slave, slave, slave
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	return master, master, c.Process, func() {}
}

// While the disk is full, the service keeps running, and nothing is lost.
// tools/linux-check.sh provides the small disk.
func TestFullDisk(t *testing.T) {
	disk := os.Getenv("AYUGRAM_TEST_SMALL_DISK")
	if disk == "" {
		t.Skip("AYUGRAM_TEST_SMALL_DISK names no small disk")
	}
	var info syscall.Statfs_t
	if err := syscall.Statfs(disk, &info); err != nil {
		t.Fatal(err)
	}
	if size := int64(info.Blocks) * int64(info.Bsize); size > 100<<20 {
		t.Fatalf("this disk has %d bytes, and the test would fill it", size)
	}
	s := newServer(t)
	dir, err := os.MkdirTemp(disk, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	s.dir = filepath.Join(dir, "data")
	log, _, _ := s.service("run", "-min-free", "0")
	w := s.open("login")
	for _, step := range steps {
		w.answer(step.question, step.answer)
	}
	w.ends(0)
	s.records(1)

	filler := filepath.Join(dir, "filler")
	f, err := os.Create(filler)
	if err != nil {
		t.Fatal(err)
	}
	for err == nil {
		_, err = f.Write(make([]byte, 4096))
	}
	f.Close()
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	s.f.Restart()
	for id := 2; id < 50; id++ {
		s.f.Message(phone, id, strings.Repeat("a message ", 100))
	}
	s.eventually("the full disk is noticed", func() bool { return strings.Contains(log.String(), "full") })
	if err := os.Remove(filler); err != nil {
		t.Fatal(err)
	}
	s.f.Restart()
	s.eventually("online again", func() bool { return s.f.Online(1000) })
	time.Sleep(time.Second)
	for id := 2; id < 50; id++ {
		s.f.Message(phone, id, "")
	}
	s.saved(49)
}

// Ctrl+C at a question whose answer stays invisible must not leave a terminal
// without echo.
func TestEchoComesBack(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	w := s.open()
	var number uint32
	ioctl := func(f *os.File, request uintptr, value unsafe.Pointer) {
		t.Helper()
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), request, uintptr(value)); e != 0 {
			t.Fatal(e)
		}
	}
	ioctl(w.in.(*os.File), syscall.TIOCGPTN, unsafe.Pointer(&number))
	terminal, err := os.OpenFile(fmt.Sprint("/dev/pts/", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	echo := func() bool {
		var state syscall.Termios
		ioctl(terminal, syscall.TCGETS, unsafe.Pointer(&state))
		return state.Lflag&syscall.ECHO != 0
	}
	w.answer(steps[0].question, steps[0].answer)
	w.expect(steps[1].question)
	s.eventually("the answer is invisible", func() bool { return !echo() })
	w.keys(ctrlC)
	w.ends(1)
	if !echo() {
		t.Error("the terminal stays without echo")
	}
}
