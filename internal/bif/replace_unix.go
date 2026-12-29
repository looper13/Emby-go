//go:build !windows

package bif

import "os"

// replaceFile publishes a completed temporary file with one rename on Unix.
func replaceFile(source, destination string) error {
	return os.Rename(source, destination)
}
