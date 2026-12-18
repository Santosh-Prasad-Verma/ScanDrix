//go:build !unix

package main

import (
	"fmt"
	"os"
)

// openReadOnlyNoFollow verifies absPath is a regular non-symlink file before returning a handle.
func openReadOnlyNoFollow(absPath string) (*os.File, error) {
	linfo, err := os.Lstat(absPath)
	if err != nil {
		return nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("non-regular file rejected: %s", absPath)
	}
	f, err := os.Open(absPath)
	if err != nil {
		return nil, err
	}
	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		_ = f.Close()
		return nil, fmt.Errorf("file changed during open: %s", absPath)
	}
	return f, nil
}
