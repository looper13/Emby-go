//go:build windows

package bif

import "golang.org/x/sys/windows"

// replaceFile publishes a completed temporary file while replacing an existing
// destination through the Windows atomic MoveFileEx operation.
func replaceFile(source, destination string) error {
	sourcePath, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	destinationPath, err := windows.UTF16PtrFromString(destination)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(sourcePath, destinationPath, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}
