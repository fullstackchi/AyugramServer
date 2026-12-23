package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"ayugram-server/recorder"
)

// terminalUI asks on the terminal.
func terminalUI() recorder.Terminal {
	return recorder.Terminal{
		Say: func(text string) { fmt.Fprintln(os.Stdout, text) },
		Ask: func(ctx context.Context, question string, secret bool) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			fd := int(os.Stdin.Fd())
			before, err := term.GetState(fd)
			if err != nil {
				return "", err
			}
			fmt.Fprint(os.Stdout, question+": ")
			type answer struct {
				text string
				err  error
			}
			done := make(chan answer, 1)
			go func() {
				if secret {
					b, err := term.ReadPassword(fd)
					fmt.Fprintln(os.Stdout)
					done <- answer{string(b), err}
					return
				}
				text, err := readLine(os.Stdin)
				done <- answer{text, err}
			}()
			select {
			case a := <-done:
				if a.err != nil {
					// On Windows, Ctrl+C also ends the reading, a moment
					// before ctx ends.
					select {
					case <-ctx.Done():
						return "", ctx.Err()
					case <-time.After(time.Second):
					}
				}
				if errors.Is(a.err, io.EOF) {
					return "", errors.New("the input ended, nothing more was done")
				}
				return a.text, a.err
			case <-ctx.Done():
				// The program ends now, so the reading goroutine does not
				// matter. But the terminal must show typed text again.
				term.Restore(fd, before)
				return "", ctx.Err()
			}
		},
	}
}

// readLine reads no byte too much, because the next question may read the
// terminal in another way.
func readLine(r io.Reader) (string, error) {
	var line strings.Builder
	b := make([]byte, 1)
	for {
		n, err := r.Read(b)
		if n > 0 {
			if b[0] == '\n' {
				return strings.TrimSuffix(line.String(), "\r"), nil
			}
			line.WriteByte(b[0])
		}
		if err != nil {
			return "", err
		}
	}
}
