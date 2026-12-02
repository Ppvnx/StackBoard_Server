//go:build !windows

package git

import "os"

func linkDir(target, link string) error { return os.Symlink(target, link) }
