//go:build windows

package ledger

import (
	"sync"
	"syscall"
	"unsafe"
)

// totalMem is physical memory in bytes (GlobalMemoryStatusEx).
var totalMem = sync.OnceValue(func() int64 {
	var m struct {
		Length, MemoryLoad                        uint32
		TotalPhys, AvailPhys, TotalPageFile       uint64
		AvailPageFile, TotalVirtual, AvailVirtual uint64
		AvailExtendedVirtual                      uint64
	}
	m.Length = uint32(unsafe.Sizeof(m))
	proc := syscall.NewLazyDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")
	if r, _, _ := proc.Call(uintptr(unsafe.Pointer(&m))); r == 0 || m.TotalPhys == 0 {
		return 1
	}
	return int64(m.TotalPhys)
})
