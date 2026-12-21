//go:build darwin

package amlusb

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

var (
	libOnce sync.Once
	libErr  error

	libusbInit                  func(ctx *uintptr) int32
	libusbExit                  func(ctx uintptr)
	libusbOpenDeviceWithVidPid  func(ctx uintptr, vid, pid uint16) uintptr
	libusbClaimInterface        func(handle uintptr, iface int32) int32
	libusbReleaseInterface      func(handle uintptr, iface int32) int32
	libusbClose                 func(handle uintptr)
	libusbControlTransfer       func(handle uintptr, reqType, req uint8, val, idx uint16, data uintptr, length uint16, timeout uint32) int32
	libusbBulkTransfer          func(handle uintptr, ep uint8, data uintptr, length int32, transferred *int32, timeout uint32) int32
)

func loadLibUSB() error {
	libOnce.Do(func() {
		exe, _ := os.Executable()
		exeDir := filepath.Dir(exe)
		candidates := []string{
			filepath.Join(exeDir, "libusb-1.0.dylib"),
			"/opt/homebrew/lib/libusb-1.0.dylib",
			"/usr/local/lib/libusb-1.0.dylib",
			"libusb-1.0.dylib",
		}
		var handle uintptr
		var lastErr error
		for _, c := range candidates {
			h, err := purego.Dlopen(c, purego.RTLD_NOW|purego.RTLD_GLOBAL)
			if err == nil && h != 0 {
				handle = h
				break
			}
			lastErr = err
		}
		if handle == 0 {
			libErr = fmt.Errorf("libusb-1.0.dylib tidak ditemukan (jalankan di Terminal: brew install libusb): %v", lastErr)
			return
		}
		purego.RegisterLibFunc(&libusbInit, handle, "libusb_init")
		purego.RegisterLibFunc(&libusbExit, handle, "libusb_exit")
		purego.RegisterLibFunc(&libusbOpenDeviceWithVidPid, handle, "libusb_open_device_with_vid_pid")
		purego.RegisterLibFunc(&libusbClaimInterface, handle, "libusb_claim_interface")
		purego.RegisterLibFunc(&libusbReleaseInterface, handle, "libusb_release_interface")
		purego.RegisterLibFunc(&libusbClose, handle, "libusb_close")
		purego.RegisterLibFunc(&libusbControlTransfer, handle, "libusb_control_transfer")
		purego.RegisterLibFunc(&libusbBulkTransfer, handle, "libusb_bulk_transfer")
	})
	return libErr
}

type Device struct {
	ctx      uintptr
	handle   uintptr
	Path     string
	Identify string
}

func Probe() ProbeResult {
	if err := loadLibUSB(); err != nil {
		return ProbeResult{
			NeedsDriver: true,
			ErrMessage:  "macOS butuh libusb: buka Terminal lalu jalankan 'brew install libusb', kemudian klik Muat Ulang.",
		}
	}
	dev, err := Open()
	if err != nil {
		return ProbeResult{}
	}
	idHex := dev.Identify
	dev.Close()
	return ProbeResult{
		FoundPath:   "libusb:1b8e:c003",
		WinUSBReady: true,
		IdentifyHex: idHex,
	}
}

func Open() (*Device, error) {
	if err := loadLibUSB(); err != nil {
		return nil, err
	}
	var ctx uintptr
	if rc := libusbInit(&ctx); rc != 0 {
		return nil, fmt.Errorf("libusb_init gagal: %d", rc)
	}
	handle := libusbOpenDeviceWithVidPid(ctx, VendorID, ProductID)
	if handle == 0 {
		libusbExit(ctx)
		return nil, errors.New("Clova ON+ U-Boot (1B8E:C003) tidak terdeteksi")
	}
	_ = libusbClaimInterface(handle, 0)
	dev := &Device{ctx: ctx, handle: handle, Path: "libusb:1b8e:c003"}
	idBytes, err := dev.ControlIn(0xC0, ReqIdentify, 0, 0, 8)
	if err != nil {
		dev.Close()
		return nil, fmt.Errorf("gagal membaca Identify U-Boot: %w", err)
	}
	idHex := hex.EncodeToString(idBytes)
	if !strings.HasPrefix(idHex, "00070010") {
		dev.Close()
		return nil, fmt.Errorf("respons Identify tidak cocok: %s", idHex)
	}
	dev.Identify = idHex
	return dev, nil
}

func (d *Device) Close() {
	if d == nil {
		return
	}
	if d.handle != 0 {
		_ = libusbReleaseInterface(d.handle, 0)
		libusbClose(d.handle)
		d.handle = 0
	}
	if d.ctx != 0 {
		libusbExit(d.ctx)
		d.ctx = 0
	}
}

func (d *Device) ControlOut(reqType, req byte, value, index uint16, data []byte) error {
	var ptr uintptr
	if len(data) > 0 {
		ptr = uintptr(unsafe.Pointer(&data[0]))
	}
	rc := libusbControlTransfer(d.handle, reqType, req, value, index, ptr, uint16(len(data)), 5000)
	if rc < 0 {
		return fmt.Errorf("libusb_control_transfer OUT error: %d", rc)
	}
	return nil
}

func (d *Device) ControlIn(reqType, req byte, value, index, length uint16) ([]byte, error) {
	buf := make([]byte, length)
	var ptr uintptr
	if length > 0 {
		ptr = uintptr(unsafe.Pointer(&buf[0]))
	}
	rc := libusbControlTransfer(d.handle, reqType, req, value, index, ptr, length, 5000)
	if rc < 0 {
		return nil, fmt.Errorf("libusb_control_transfer IN error: %d", rc)
	}
	return buf[:rc], nil
}

func (d *Device) WritePipe(pipeID byte, data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	var xfer int32
	rc := libusbBulkTransfer(d.handle, pipeID, uintptr(unsafe.Pointer(&data[0])), int32(len(data)), &xfer, 5000)
	if rc != 0 {
		return int(xfer), fmt.Errorf("libusb_bulk_transfer error: %d", rc)
	}
	return int(xfer), nil
}
