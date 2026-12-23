package app

import (
	"fmt"
	"io"
	"os"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// A pasted secret can arrive together with the question. So the typing must be
// hidden before the question is printed. Here the question cannot be printed,
// because the screen is a full pipe.
func TestHiddenBeforeTheQuestion(t *testing.T) {
	control := func(f *os.File, request uintptr, value unsafe.Pointer) {
		t.Helper()
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), request, uintptr(value)); e != 0 {
			t.Fatal(e)
		}
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	keyboard, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	check(err)
	defer keyboard.Close()
	var number, locked uint32
	control(keyboard, syscall.TIOCSPTLCK, unsafe.Pointer(&locked))
	control(keyboard, syscall.TIOCGPTN, unsafe.Pointer(&number))
	terminal, err := os.OpenFile(fmt.Sprint("/dev/pts/", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	check(err)
	defer terminal.Close()
	screen, out, err := os.Pipe()
	check(err)
	defer screen.Close()
	check(out.SetWriteDeadline(time.Now().Add(time.Second)))
	for err == nil {
		_, err = out.Write(make([]byte, 4096))
	}
	check(out.SetWriteDeadline(time.Time{}))

	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = terminal, out
	defer func() { os.Stdin, os.Stdout = stdin, stdout }()
	answer := make(chan string, 1)
	go func() {
		ui, show, err := hiddenUI(t.Context(), terminalUI())
		if err != nil {
			t.Error(err)
			return
		}
		defer show()
		text, _ := ui.Ask(t.Context(), "Password", true)
		answer <- text
	}()
	hidden := false
	for end := time.Now().Add(10 * time.Second); !hidden && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		var state syscall.Termios
		control(keyboard, syscall.TCGETS, unsafe.Pointer(&state))
		hidden = state.Lflag&syscall.ECHO == 0
	}
	if !hidden {
		t.Error("the typing is visible until the question is printed")
	}
	go io.Copy(io.Discard, screen)
	_, err = keyboard.WriteString("secret\r")
	check(err)
	select {
	case text := <-answer:
		if text != "secret" {
			t.Errorf("the answer is %q", text)
		}
	case <-time.After(20 * time.Second):
		t.Error("no answer")
	}
	out.Close()
}
