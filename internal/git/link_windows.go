//go:build windows

package git

// linkDir makes a directory JUNCTION: a symlink needs SeCreateSymbolicLinkPrivilege (Developer Mode or
// an elevated shell), a junction needs nothing, and both sides are always local absolute paths.
func linkDir(target, link string) error {
	_, err := runLocal(0, nil, "cmd", "/c", "mklink", "/J", link, target)
	return err
}
