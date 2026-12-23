package app

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/term"

	"ayugram-server/recorder"
)

// hiddenUI asks on the terminal and hides all typing until show is called.
// Linux shows a character when it arrives, and that can be before its question:
// somebody pastes the API id and the API hash together. So the program itself
// shows the answers that are not secret, after it knows which question they
// belong to.
func hiddenUI(ctx context.Context, ui recorder.Terminal) (hidden recorder.Terminal, show func(), err error) {
	fd := int(os.Stdin.Fd())
	before, err := term.GetState(fd)
	if err != nil {
		return ui, nil, err
	}
	var state syscall.Termios
	control := func(request uintptr) error {
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), request, uintptr(unsafe.Pointer(&state))); e != 0 {
			return e
		}
		return nil
	}
	if err := control(syscall.TCGETS); err != nil {
		return ui, nil, err
	}
	// Ctrl+C and the output stay as they are.
	state.Lflag &^= syscall.ECHO | syscall.ICANON
	state.Cc[syscall.VMIN], state.Cc[syscall.VTIME] = 1, 0
	if err := control(syscall.TCSETS); err != nil {
		return ui, nil, err
	}
	restore := func() { term.Restore(fd, before) }
	stop := context.AfterFunc(ctx, restore) // a second Ctrl+C ends the program at once

	screen := term.NewTerminal(struct {
		io.Reader
		io.Writer
	}{os.Stdin, os.Stdout}, "")
	if width, height, err := term.GetSize(int(os.Stdout.Fd())); err == nil && width > 0 {
		screen.SetSize(width, height)
	}
	ui.Ask = func(ctx context.Context, question string, secret bool) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		type answer struct {
			text string
			err  error
		}
		done := make(chan answer, 1)
		go func() {
			var a answer
			if secret {
				a.text, a.err = screen.ReadPassword(question + ": ")
			} else {
				screen.SetPrompt(question + ": ")
				a.text, a.err = screen.ReadLine()
			}
			done <- a
		}()
		select {
		case a := <-done:
			if errors.Is(a.err, io.EOF) {
				return "", errors.New("the input ended, nothing more was done")
			}
			return a.text, a.err
		case <-ctx.Done(): // the program ends now, and the reading with it
			return "", ctx.Err()
		}
	}
	return ui, func() { stop(); restore() }, nil
}
