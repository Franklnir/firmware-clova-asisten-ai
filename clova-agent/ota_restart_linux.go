//go:build linux

package main

import (
	"log"
	"os"
	"syscall"
)

// restartSelfAfterOTA replaces the current process in-place with the newly swapped binary.
// If exec fails for any reason, it rolls back to .bak and attempts to re-exec the backup.
func restartSelfAfterOTA(targetPath string) {
	if err := syscall.Exec(targetPath, os.Args, os.Environ()); err != nil {
		log.Printf("[OTA] syscall.Exec(%s) failed: %v — rolling back to .bak", targetPath, err)
		bakPath := targetPath + ".bak"
		if _, statErr := os.Stat(bakPath); statErr == nil {
			_ = os.Rename(bakPath, targetPath)
			_ = syscall.Exec(targetPath, os.Args, os.Environ())
		}
		os.Exit(1)
	}
}
