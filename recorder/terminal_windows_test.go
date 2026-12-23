package recorder_test

import (
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"unicode/utf16"
	"unsafe"
)

var (
	kernel32                          = syscall.NewLazyDLL("kernel32.dll")
	createPseudoConsole               = kernel32.NewProc("CreatePseudoConsole")
	closePseudoConsole                = kernel32.NewProc("ClosePseudoConsole")
	initializeProcThreadAttributeList = kernel32.NewProc("InitializeProcThreadAttributeList")
	setConsoleCtrlHandler             = kernel32.NewProc("SetConsoleCtrlHandler")
	updateProcThreadAttribute         = kernel32.NewProc("UpdateProcThreadAttribute")
)

// startInTerminal starts this program in a new console, as a terminal window
// does. https://learn.microsoft.com/windows/console/creating-a-pseudoconsole-session
func startInTerminal(t testing.TB, args, env []string) (in io.Writer, out io.Reader, p *os.Process, finish func()) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Programs inherit whether Ctrl+C is ignored, and some shells start us so.
	if ok, _, err := setConsoleCtrlHandler.Call(0, 0); ok == 0 {
		t.Fatal(err)
	}
	inRead, inWrite, err := os.Pipe()
	check(err)
	outRead, outWrite, err := os.Pipe()
	check(err)
	var console uintptr
	const width, height = 250, 60
	if r, _, _ := createPseudoConsole.Call(width|height<<16, inRead.Fd(), outWrite.Fd(), 0, uintptr(unsafe.Pointer(&console))); r != 0 {
		t.Fatalf("CreatePseudoConsole: %#x", r)
	}
	inRead.Close()
	outWrite.Close()

	var size uintptr
	initializeProcThreadAttributeList.Call(0, 1, 0, uintptr(unsafe.Pointer(&size)))
	list := make([]byte, size)
	if ok, _, err := initializeProcThreadAttributeList.Call(uintptr(unsafe.Pointer(&list[0])), 1, 0, uintptr(unsafe.Pointer(&size))); ok == 0 {
		t.Fatal(err)
	}
	const pseudoConsole = 0x20016
	if ok, _, err := updateProcThreadAttribute.Call(uintptr(unsafe.Pointer(&list[0])), 0, pseudoConsole, console, unsafe.Sizeof(console), 0, 0); ok == 0 {
		t.Fatal(err)
	}
	info := struct {
		syscall.StartupInfo
		list *byte
	}{list: &list[0]}
	info.Cb = uint32(unsafe.Sizeof(info))
	info.Flags = syscall.STARTF_USESTDHANDLES // empty: those of the new console, not ours

	self, err := os.Executable()
	check(err)
	line := syscall.EscapeArg(self)
	for _, a := range args {
		line += " " + syscall.EscapeArg(a)
	}
	command, err := syscall.UTF16PtrFromString(line)
	check(err)
	block := utf16.Encode([]rune(strings.Join(env, "\x00") + "\x00\x00"))
	var created syscall.ProcessInformation
	const extendedStartupInfo = 0x80000
	check(syscall.CreateProcess(nil, command, nil, nil, false, extendedStartupInfo|syscall.CREATE_UNICODE_ENVIRONMENT, &block[0], nil, &info.StartupInfo, &created))
	syscall.CloseHandle(created.Thread)
	p, err = os.FindProcess(int(created.ProcessId))
	check(err)
	syscall.CloseHandle(created.Process)
	return inWrite, outRead, p, func() { closePseudoConsole.Call(console); inWrite.Close() }
}
