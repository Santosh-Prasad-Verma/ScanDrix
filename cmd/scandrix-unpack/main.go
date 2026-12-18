package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
)

func main() {
	dest := flag.String("dest", "/workspace", "Destination directory for unprivileged extraction")
	file := flag.String("file", "", "Optional archive path (defaults to stdin)")
	flag.Parse()

	var in io.Reader = os.Stdin
	if *file != "" {
		f, err := os.Open(*file)
		if err != nil {
			fmt.Fprintf(os.Stderr, "scandrix-unpack: open failed: %v\n", err)
			os.Exit(1)
		}
		defer f.Close()
		in = f
	}

	stats, err := sandbox.ExtractTarArchive(*dest, in)
	if err != nil {
		if errors.Is(err, sandbox.ErrArchiveTooLarge) {
			fmt.Fprintf(os.Stderr, "scandrix-unpack: %v\n", err)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "scandrix-unpack: rejected unsafe archive: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("ok files=%d dirs=%d symlinks=%d bytes=%d\n", stats.Files, stats.Dirs, stats.Symlinks, stats.TotalBytes)
}
