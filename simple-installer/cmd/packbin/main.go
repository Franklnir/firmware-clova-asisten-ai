package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"

	"clova-simple-flasher/internal/pkgbin"
)

func main() {
	dtbPath := flag.String("dtb", "", "path to DTB file")
	kernelPath := flag.String("kernel", "", "path to kernel vmlinuz")
	initrdPath := flag.String("initrd", "", "path to initrd cpio.gz")
	rootfsPath := flag.String("rootfs", "", "path to hardened rootfs tar.gz")
	version := flag.String("version", "1.6.1", "firmware version")
	sshDisabled := flag.Bool("ssh-disabled", true, "whether SSH is disabled in rootfs")
	outPath := flag.String("out", "", "output .bin file path")
	flag.Parse()

	if *dtbPath == "" || *kernelPath == "" || *initrdPath == "" || *rootfsPath == "" || *outPath == "" {
		fmt.Fprintln(os.Stderr, "usage: packbin -dtb ... -kernel ... -initrd ... -rootfs ... -version 1.6.1 -out clova-xiaozhi-v1.6.1.bin")
		os.Exit(2)
	}

	dtb, err := os.ReadFile(*dtbPath)
	must(err)
	kernel, err := os.ReadFile(*kernelPath)
	must(err)
	initrd, err := os.ReadFile(*initrdPath)
	must(err)
	rootfs, err := os.ReadFile(*rootfsPath)
	must(err)

	hdr, err := pkgbin.Pack(*outPath, *version, *sshDisabled, dtb, kernel, initrd, rootfs)
	must(err)

	// Verify immediately by unpacking in memory
	if _, err := pkgbin.Unpack(*outPath); err != nil {
		fmt.Fprintf(os.Stderr, "self-verify failed: %v\n", err)
		os.Exit(1)
	}

	raw, err := os.ReadFile(*outPath)
	must(err)
	fileHash := sha256.Sum256(raw)

	fmt.Printf("OK packed %s (version=%s, ssh_disabled=%v, size=%d bytes, sha256=%s)\n",
		*outPath, hdr.Version, hdr.SSHDisabled, len(raw), hex.EncodeToString(fileHash[:]))
}

func must(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
