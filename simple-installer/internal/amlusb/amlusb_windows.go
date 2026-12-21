//go:build windows

package amlusb

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	digcfPresent         = 0x00000002
	digcfDeviceInterface = 0x00000010
	pipeTransferTimeout  = 0x03
)

var (
	guidUSBDevice = windows.GUID{
		Data1: 0xA5DCBF10,
		Data2: 0x6530,
		Data3: 0x11D2,
		Data4: [8]byte{0x90, 0x1F, 0x00, 0xC0, 0x4F, 0xB9, 0x51, 0xED},
	}

	modSetupAPI                     = syscall.NewLazyDLL("setupapi.dll")
	procSetupDiGetClassDevsW        = modSetupAPI.NewProc("SetupDiGetClassDevsW")
	procSetupDiEnumDeviceInterfaces = modSetupAPI.NewProc("SetupDiEnumDeviceInterfaces")
	procSetupDiGetDeviceInterfaceW  = modSetupAPI.NewProc("SetupDiGetDeviceInterfaceDetailW")
	procSetupDiDestroyDeviceInfo    = modSetupAPI.NewProc("SetupDiDestroyDeviceInfoList")

	modWinUSB             = syscall.NewLazyDLL("winusb.dll")
	procWinUsbInitialize  = modWinUSB.NewProc("WinUsb_Initialize")
	procWinUsbFree        = modWinUSB.NewProc("WinUsb_Free")
	procWinUsbControlXfer = modWinUSB.NewProc("WinUsb_ControlTransfer")
	procWinUsbWritePipe   = modWinUSB.NewProc("WinUsb_WritePipe")
	procWinUsbSetPolicy   = modWinUSB.NewProc("WinUsb_SetPipePolicy")
)

type spDeviceInterfaceData struct {
	cbSize             uint32
	interfaceClassGuid windows.GUID
	flags              uint32
	reserved           uintptr
}

type Device struct {
	fileHandle windows.Handle
	winusb     uintptr
	Path       string
	Identify   string
}

func findAmlogicDevicePaths() ([]string, error) {
	devInfo, _, err := procSetupDiGetClassDevsW.Call(
		uintptr(unsafe.Pointer(&guidUSBDevice)),
		0,
		0,
		uintptr(digcfPresent|digcfDeviceInterface),
	)
	if devInfo == uintptr(windows.InvalidHandle) || devInfo == 0 {
		return nil, fmt.Errorf("SetupDiGetClassDevsW failed: %w", err)
	}
	defer procSetupDiDestroyDeviceInfo.Call(devInfo)

	var paths []string
	for idx := uint32(0); ; idx++ {
		var ifData spDeviceInterfaceData
		ifData.cbSize = uint32(unsafe.Sizeof(ifData))
		r, _, _ := procSetupDiEnumDeviceInterfaces.Call(
			devInfo,
			0,
			uintptr(unsafe.Pointer(&guidUSBDevice)),
			uintptr(idx),
			uintptr(unsafe.Pointer(&ifData)),
		)
		if r == 0 {
			break
		}

		var reqSize uint32
		procSetupDiGetDeviceInterfaceW.Call(
			devInfo,
			uintptr(unsafe.Pointer(&ifData)),
			0,
			0,
			uintptr(unsafe.Pointer(&reqSize)),
			0,
		)
		if reqSize == 0 || reqSize > 16384 {
			continue
		}

		buf := make([]byte, reqSize)
		if unsafe.Sizeof(uintptr(0)) == 8 {
			binary.LittleEndian.PutUint32(buf[0:4], 8)
		} else {
			binary.LittleEndian.PutUint32(buf[0:4], 6)
		}

		r2, _, _ := procSetupDiGetDeviceInterfaceW.Call(
			devInfo,
			uintptr(unsafe.Pointer(&ifData)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(reqSize),
			0,
			0,
		)
		if r2 == 0 {
			continue
		}

		u16 := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[4])), (reqSize-4)/2)
		devPath := windows.UTF16ToString(u16)
		low := strings.ToLower(devPath)
		if strings.Contains(low, "vid_1b8e") && strings.Contains(low, "pid_c003") {
			paths = append(paths, devPath)
		}
	}
	return paths, nil
}

func Probe() ProbeResult {
	paths, err := findAmlogicDevicePaths()
	if err != nil {
		return ProbeResult{ErrMessage: err.Error()}
	}
	if len(paths) == 0 {
		return ProbeResult{}
	}
	for _, p := range paths {
		dev, err := openPath(p)
		if err != nil {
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
		FoundPath:   paths[0],
		WinUSBReady: false,
		NeedsDriver: true,
		ErrMessage:  "Perangkat 1B8E:C003 terdeteksi, tetapi driver WinUSB belum terpasang (gunakan Zadig).",
	}
}

func Open() (*Device, error) {
	paths, err := findAmlogicDevicePaths()
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, errors.New("Clova ON+ U-Boot (1B8E:C003) tidak terdeteksi")
	}
	var lastErr error
	for _, p := range paths {
		dev, err := openPath(p)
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
		return nil, fmt.Errorf("gagal membuka WinUSB 1B8E:C003 (pastikan driver WinUSB terpasang via Zadig): %w", lastErr)
	}
	return nil, errors.New("perangkat 1B8E:C003 tidak merespons Identify U-Boot")
}

func openPath(devPath string) (*Device, error) {
	p16, err := windows.UTF16PtrFromString(devPath)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(
		p16,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil {
		return nil, err
	}

	var wHandle uintptr
	r, _, callErr := procWinUsbInitialize.Call(uintptr(h), uintptr(unsafe.Pointer(&wHandle)))
	if r == 0 || wHandle == 0 {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("WinUsb_Initialize: %w", callErr)
	}

	dev := &Device{
		fileHandle: h,
		winusb:     wHandle,
		Path:       devPath,
	}
	dev.setPipeTimeout(0x00, 5000)
	dev.setPipeTimeout(pipeBulkOut, 5000)
	dev.setPipeTimeout(pipeBulkIn, 5000)
	return dev, nil
}

func (d *Device) setPipeTimeout(pipeID byte, ms uint32) {
	_, _, _ = procWinUsbSetPolicy.Call(
		d.winusb,
		uintptr(pipeID),
		uintptr(pipeTransferTimeout),
		uintptr(4),
		uintptr(unsafe.Pointer(&ms)),
	)
}

func (d *Device) Close() {
	if d == nil {
		return
	}
	if d.winusb != 0 {
		procWinUsbFree.Call(d.winusb)
		d.winusb = 0
	}
	if d.fileHandle != 0 && d.fileHandle != windows.InvalidHandle {
		_ = windows.CloseHandle(d.fileHandle)
		d.fileHandle = 0
	}
}

func packSetupPacket(reqType, req byte, value, index, length uint16) uintptr {
	var b [8]byte
	b[0] = reqType
	b[1] = req
	binary.LittleEndian.PutUint16(b[2:4], value)
	binary.LittleEndian.PutUint16(b[4:6], index)
	binary.LittleEndian.PutUint16(b[6:8], length)
	return uintptr(binary.LittleEndian.Uint64(b[:]))
}

func (d *Device) ControlOut(reqType, req byte, value, index uint16, data []byte) error {
	pkt := packSetupPacket(reqType, req, value, index, uint16(len(data)))
	var bufPtr uintptr
	if len(data) > 0 {
		bufPtr = uintptr(unsafe.Pointer(&data[0]))
	}
	var xfer uint32
	r, _, err := procWinUsbControlXfer.Call(
		d.winusb,
		pkt,
		bufPtr,
		uintptr(len(data)),
		uintptr(unsafe.Pointer(&xfer)),
		0,
	)
	if r == 0 {
		return fmt.Errorf("WinUsb_ControlTransfer OUT failed: %w", err)
	}
	return nil
}

func (d *Device) ControlIn(reqType, req byte, value, index, length uint16) ([]byte, error) {
	pkt := packSetupPacket(reqType, req, value, index, length)
	buf := make([]byte, length)
	var bufPtr uintptr
	if length > 0 {
		bufPtr = uintptr(unsafe.Pointer(&buf[0]))
	}
	var xfer uint32
	r, _, err := procWinUsbControlXfer.Call(
		d.winusb,
		pkt,
		bufPtr,
		uintptr(length),
		uintptr(unsafe.Pointer(&xfer)),
		0,
	)
	if r == 0 {
		return nil, fmt.Errorf("WinUsb_ControlTransfer IN failed: %w", err)
	}
	return buf[:xfer], nil
}

func (d *Device) WritePipe(pipeID byte, data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	var xfer uint32
	r, _, err := procWinUsbWritePipe.Call(
		d.winusb,
		uintptr(pipeID),
		uintptr(unsafe.Pointer(&data[0])),
		uintptr(len(data)),
		uintptr(unsafe.Pointer(&xfer)),
		0,
	)
	if r == 0 {
		return int(xfer), fmt.Errorf("WinUsb_WritePipe failed: %w", err)
	}
	return int(xfer), nil
}
