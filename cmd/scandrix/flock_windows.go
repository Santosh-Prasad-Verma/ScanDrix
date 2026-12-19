//go:build windows

package main

import "os"

func lockFileExclusive(_ *os.File) error {
	return nil
}

func unlockFile(_ *os.File) {}
