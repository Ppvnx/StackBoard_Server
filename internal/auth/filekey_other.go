//go:build !unix

package auth

import (
	"fmt"
	"os"
)

// fileKey without an inode: mtime + size.
func fileKey(st os.FileInfo) string { return fmt.Sprintf("%d:%d", st.ModTime().UnixNano(), st.Size()) }
