package pkgbin

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPackUnpackAndTamperDetection(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "test-clova.bin")

	dtb := []byte("fake-dtb-data-0123456789")
	kernel := bytes.Repeat([]byte("K"), 4096)
	initrd := bytes.Repeat([]byte("I"), 2048)
	rootfs := bytes.Repeat([]byte("R"), 8192)

	hdr, err := Pack(binPath, "1.6.1", true, dtb, kernel, initrd, rootfs)
	if err != nil {
		t.Fatalf("Pack failed: %v", err)
	}
	if hdr.Version != "1.6.1" || !hdr.SSHDisabled {
		t.Fatalf("unexpected header: %+v", hdr)
	}

	inspected, sz, err := InspectHeader(binPath)
	if err != nil {
		t.Fatalf("InspectHeader failed: %v", err)
	}
	if inspected.Version != "1.6.1" || sz <= 0 {
		t.Fatalf("unexpected inspected header: %+v size=%d", inspected, sz)
	}

	bundle, err := Unpack(binPath)
	if err != nil {
		t.Fatalf("Unpack failed: %v", err)
	}
	if !bytes.Equal(bundle.DTB, dtb) || !bytes.Equal(bundle.Kernel, kernel) || !bytes.Equal(bundle.Initrd, initrd) || !bytes.Equal(bundle.Rootfs, rootfs) {
		t.Fatalf("unpacked content mismatch")
	}

	// Tamper 1 byte in ciphertext -> must fail GCM authentication
	raw, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-10] ^= 0xFF
	tamperedPath := filepath.Join(dir, "tampered.bin")
	if err := os.WriteFile(tamperedPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Unpack(tamperedPath); err == nil {
		t.Fatalf("expected Unpack to reject tampered ciphertext")
	}
}
