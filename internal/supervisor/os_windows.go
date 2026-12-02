//go:build windows

package supervisor

import (
	"errors"
	"io"
	"os"
	"syscall"
	"unsafe"
)

func installSignal(func()) func() { return func() {} } // Windows uses the channel

func signalRestart(int) error { return errors.New("no restart signal on Windows") }

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procCreateNamedPipe  = kernel32.NewProc("CreateNamedPipeW")
	procConnectNamedPipe = kernel32.NewProc("ConnectNamedPipe")
)

const errorPipeConnected = 535

// listenPipe serves a named pipe: one duplex byte-mode instance per client (the asking side opens it read-write). ponytail: synchronous
// handles, so stop takes effect at the next connection — the supervisor only stops it at exit.
func listenPipe(name string) (func() (io.ReadWriteCloser, error), func(), error) {
	n, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, nil, err
	}
	create := func() (syscall.Handle, error) {
		h, _, e := procCreateNamedPipe.Call(uintptr(unsafe.Pointer(n)), 0x3 /* PIPE_ACCESS_DUPLEX, as Node serves a pipe */, 0, /* byte, wait */
			255 /* unlimited instances */, 512, 512, 0, 0)
		if syscall.Handle(h) == syscall.InvalidHandle {
			return 0, e
		}
		return syscall.Handle(h), nil
	}
	first, err := create() // fail now, not on the first accept, when the name cannot be served
	if err != nil {
		return nil, nil, err
	}
	accept := func() (io.ReadWriteCloser, error) {
		h := first
		if h == 0 {
			if h, err = create(); err != nil {
				return nil, err
			}
		}
		first = 0
		if r, _, e := procConnectNamedPipe.Call(uintptr(h), 0); r == 0 && e != syscall.Errno(errorPipeConnected) {
			syscall.CloseHandle(h)
			return nil, e
		}
		return os.NewFile(uintptr(h), name), nil
	}
	return accept, func() {}, nil
}

var quitSignals = []os.Signal{os.Interrupt}

// forward ends a child: Windows has no SIGTERM, and Node maps it to TerminateProcess too.
func forward(p *os.Process, _ os.Signal) { _ = p.Kill() }

func ignoreSigpipe() {}

var termSignal os.Signal = os.Kill
