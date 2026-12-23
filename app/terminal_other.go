//go:build !linux

package app

import (
	"context"

	"ayugram-server/recorder"
)

// hiddenUI has nothing to do here: Windows shows a character when the program
// reads it, and then the question is known.
func hiddenUI(_ context.Context, ui recorder.Terminal) (recorder.Terminal, func(), error) {
	return ui, func() {}, nil
}
