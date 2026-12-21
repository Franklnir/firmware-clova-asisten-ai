//go:build linux

package amlusb

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const (
	// Linux 64-bit usbdevfs ioctl numbers
	usbdevfsControl        = 0xC0185500
	usbdevfsBulk           = 0xC0185502
	usbdevfsClaimInterface = 0x8004550F
	usbdevfsReleaseIface   = 0x80045510
)

type usbdevfsCtrlTransfer struct {
	bRequestType uint8
	bRequest     uint8
	wValue       uint16
	wIndex       uint16
	wLength      uint16
	timeout      uint32
	_pad         uint32
	data         uintptr
}

type usbdevfsBulkTransfer struct {
	ep      uint32
	length  uint32
	timeout uint32
	_pad    uint32
	data    uintptr
}

type Device struct {
	fd       int
	Path     string
	Identify string
}

func findLinuxDeviceNodes() ([]string, error) {
	entries, err := os.ReadDir("/sys/bus/usb/devices")
	if err != nil {
		return nil, err
	}
	var nodes []string
	for _, ent := range entries {
		base := filepath.Join("/sys/bus/usb/devices", ent.Name())
		vidRaw, err1 := os.ReadFile(filepath.Join(base, "idVendor"))
		pidRaw, err2 := os.ReadFile(filepath.Join(base, "idProduct"))
		if err1 != nil || err2 != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(string(vidRaw)), "1b8e") &&
			strings.EqualFold(strings.TrimSpace(string(pidRaw)), "c003") {
			busRaw, err3 := os.ReadFile(filepath.Join(base, "busnum"))
			devRaw, err4 := os.ReadFile(filepath.Join(base, "devnum"))
			if err3 != nil || err4 != nil {
				continue
			}
			bus, _ := strconv.Atoi(strings.TrimSpace(string(busRaw)))
			dev, _ := strconv.Atoi(strings.TrimSpace(string(devRaw)))
			if bus > 0 && dev > 0 {
				nodes = append(nodes, fmt.Sprintf("/dev/bus/usb/%03d/%03d", bus, dev))
			}
		}
	}
	return nodes, nil
}

func Probe() ProbeResult {
	nodes, err := findLinuxDeviceNodes()
	if err != nil {
		return ProbeResult{ErrMessage: err.Error()}
	}
	if len(nodes) == 0 {
		return ProbeResult{}
	}
	for _, p := range nodes {
		dev, err := openNode(p)
		if err != nil {
			if errors.Is(err, syscall.EACCES) || errors.Is(err, os.ErrPermission) {
				return ProbeResult{
					FoundPath:   p,
					NeedsDriver: true,
					ErrMessage:  "Clova ON+ (1B8E:C003) terdeteksi, jalankan dengan sudo: sudo ./ClovaFlasher-Linux-x64",
				}
			}
			continue
		}
		idBytes, err := dev.ControlIn(0xC0, ReqIdentify, 0, 0, 8)
		dev.Close()
		if err == nil {
			idHex := hex.EncodeToString(idBytes)
			if strings.HasPrefix(idHex, "00070010") {
				return ProbeResult{
					FoundPath:   p,
					WinUSBReady: true,
					IdentifyHex: idHex,
				}
			}
		}
	}
	return ProbeResult{
		FoundPath:   nodes[0],
		NeedsDriver: true,
		ErrMessage:  "Clova ON+ terdeteksi di Linux, jalankan installer dengan sudo agar akses USB diizinkan.",
	}
}

func Open() (*Device, error) {
	nodes, err := findLinuxDeviceNodes()
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, errors.New("Clova ON+ U-Boot (1B8E:C003) tidak terdeteksi")
	}
	var lastErr error
	for _, p := range nodes {
		dev, err := openNode(p)
		if err != nil {
			lastErr = err
			continue
		}
		idBytes, err := dev.ControlIn(0xC0, ReqIdentify, 0, 0, 8)
		if err != nil {
			dev.Close()
			lastErr = err
			continue
		}
		idHex := hex.EncodeToString(idBytes)
		if strings.HasPrefix(idHex, "00070010") {
			dev.Identify = idHex
			return dev, nil
		}
		dev.Close()
	}
	if lastErr != nil {
		return nil, fmt.Errorf("gagal membuka USB 1B8E:C003 (jalankan dengan sudo): %w", lastErr)
	}
	return nil, errors.New("perangkat 1B8E:C003 tidak merespons Identify U-Boot")
}

func openNode(path string) (*Device, error) {
	fd, err := syscall.Open(path, syscall.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	var iface uint32 = 0
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), usbdevfsClaimInterface, uintptr(unsafe.Pointer(&iface)))
	if errno != 0 {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("claim usb interface: %w", errno)
	}
	return &Device{fd: fd, Path: path}, nil
}

func (d *Device) Close() {
	if d == nil || d.fd <= 0 {
		return
	}
	var iface uint32 = 0
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(d.fd), usbdevfsReleaseIface, uintptr(unsafe.Pointer(&iface)))
	_ = syscall.Close(d.fd)
	d.fd = -1
}

func (d *Device) ControlOut(reqType, req byte, value, index uint16, data []byte) error {
	var ptr uintptr
	if len(data) > 0 {
		ptr = uintptr(unsafe.Pointer(&data[0]))
	}
	ct := usbdevfsCtrlTransfer{
		bRequestType: reqType,
		bRequest:     req,
		wValue:       value,
		wIndex:       index,
		wLength:      uint16(len(data)),
		timeout:      5000,
		data:         ptr,
	}
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(d.fd), usbdevfsControl, uintptr(unsafe.Pointer(&ct)))
	if errno != 0 {
		return fmt.Errorf("USBDEVFS_CONTROL OUT: %w", errno)
	}
	return nil
}

func (d *Device) ControlIn(reqType, req byte, value, index, length uint16) ([]byte, error) {
	buf := make([]byte, length)
	var ptr uintptr
	if length > 0 {
		ptr = uintptr(unsafe.Pointer(&buf[0]))
	}
	ct := usbdevfsCtrlTransfer{
		bRequestType: reqType,
		bRequest:     req,
		wValue:       value,
		wIndex:       index,
		wLength:      length,
		timeout:      5000,
		data:         ptr,
	}
	r, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(d.fd), usbdevfsControl, uintptr(unsafe.Pointer(&ct)))
	if errno != 0 {
		return nil, fmt.Errorf("USBDEVFS_CONTROL IN: %w", errno)
	}
	return buf[:r], nil
}

func (d *Device) WritePipe(pipeID byte, data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	bt := usbdevfsBulkTransfer{
		ep:      uint32(pipeID),
		length:  uint32(len(data)),
		timeout: 5000,
		data:    uintptr(unsafe.Pointer(&data[0])),
	}
	r, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(d.fd), usbdevfsBulk, uintptr(unsafe.Pointer(&bt)))
	if errno != 0 {
		return 0, fmt.Errorf("USBDEVFS_BULK: %w", errno)
	}
	return int(r), nil
}
