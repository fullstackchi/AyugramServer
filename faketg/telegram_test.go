package faketg

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// A connection without a single byte ends tgtest. A test that needs the fake
// afterwards would only wait, so the reason must be reported.
func TestReportsItsEnd(t *testing.T) {
	reports := make(chan error, 10)
	f, stop := New(func(err error) { reports <- err })
	defer stop()
	dc := f.Options.DCList.Options[0]
	c, err := net.Dial("tcp", net.JoinHostPort(dc.IPAddress, fmt.Sprint(dc.Port)))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	select {
	case err := <-reports:
		if !strings.Contains(err.Error(), "has stopped") {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("nobody noticed that the fake has stopped")
	}
}
