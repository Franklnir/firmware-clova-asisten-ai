//go:build !linux

package main

import "os"

func restartSelfAfterOTA(targetPath string) {
	os.Exit(0)
}
