//go:build unix

package auth

import (
	"fmt"
	"os"
	"syscall"
)

func fileKey(st os.FileInfo) string {
	ino := uint64(0)
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		ino = uint64(s.Ino)
	}
	return fmt.Sprintf("%d:%d:%d", ino, st.ModTime().UnixNano(), st.Size())
}
