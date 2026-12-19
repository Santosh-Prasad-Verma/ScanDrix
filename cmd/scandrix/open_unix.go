//go:build unix

package main

import (
	"os"
	"syscall"
)

// openReadOnlyNoFollow opens absPath read-only without traversing a trailing symlink.
func openReadOnlyNoFollow(absPath string) (*os.File, error) {
	return os.OpenFile(absPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}
