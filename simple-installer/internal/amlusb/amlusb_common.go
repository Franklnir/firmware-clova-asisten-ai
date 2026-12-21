package amlusb

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	VendorID  = 0x1B8E
	ProductID = 0xC003

	ReqWriteMem   = 0x01
	ReqReadMem    = 0x02
	ReqWrLargeMem = 0x11
	ReqIdentify   = 0x20
	ReqBulkCmd    = 0x34

	TrampAddr  = 0x01040400
	KernelAddr = 0x01200000
	DTBAddr    = 0x03800000
	InitrdAddr = 0x03900000

	pipeBulkOut = 0x02
	pipeBulkIn  = 0x81
)

// ProbeResult describes the current USB state of Clova ON+.
type ProbeResult struct {
	FoundPath   string
	WinUSBReady bool
	IdentifyHex string
	NeedsDriver bool
	ErrMessage  string
}

func movzLsl16(rd, imm16 uint32) uint32 {
	return (1 << 31) | (2 << 29) | (0x25 << 23) | (1 << 21) | (imm16 << 5) | rd
}

func (d *Device) ReadMem(addr uint32, length int) ([]byte, error) {
	out := make([]byte, 0, length)
	for off := 0; off < length; off += 64 {
		n := 64
		if length-off < n {
			n = length - off
		}
		a := addr + uint32(off)
		chunk, err := d.ControlIn(0xC0, ReqReadMem, uint16(a>>16), uint16(a&0xFFFF), uint16(n))
		if err != nil {
			return nil, err
		}
		out = append(out, chunk...)
	}
	return out, nil
}

func (d *Device) WriteLarge(addr uint32, data []byte, onProgress func(sent, total int)) error {
	const blockLen = 4096
	pad := (blockLen - (len(data) % blockLen)) % blockLen
	buf := data
	if pad > 0 {
		buf = make([]byte, len(data)+pad)
		copy(buf, data)
	}
	total := len(buf)
	const chunkSize = 256 * blockLen // 1 MiB

	for off := 0; off < total; off += chunkSize {
		end := off + chunkSize
		if end > total {
			end = total
		}
		chunk := buf[off:end]
		blocks := uint16(len(chunk) / blockLen)
		var ctrl [16]byte
		binary.LittleEndian.PutUint32(ctrl[0:4], addr+uint32(off))
		binary.LittleEndian.PutUint32(ctrl[4:8], uint32(len(chunk)))
		if err := d.ControlOut(0x40, ReqWrLargeMem, blockLen, blocks, ctrl[:]); err != nil {
			return fmt.Errorf("WR_LARGE_MEM @0x%08x: %w", addr+uint32(off), err)
		}
		for pos := 0; pos < len(chunk); {
			partEnd := pos + 65536
			if partEnd > len(chunk) {
				partEnd = len(chunk)
			}
			n, err := d.WritePipe(pipeBulkOut, chunk[pos:partEnd])
			if err != nil {
				return fmt.Errorf("BulkWrite @0x%08x: %w", addr+uint32(off+pos), err)
			}
			if n == 0 {
				return errors.New("BulkWrite returned 0 bytes")
			}
			pos += n
		}
		if onProgress != nil {
			onProgress(end, total)
		}
	}
	return nil
}

// BootRAMLinux uploads DTB, Kernel, Initrd, and the ARM64 trampoline, then jumps into Linux.
func (d *Device) BootRAMLinux(dtb, kernel, initrd []byte, onProgress func(stage string, pct int)) error {
	if onProgress != nil {
		onProgress("Mengirim DTB ke RAM Clova...", 5)
	}
	if err := d.WriteLarge(DTBAddr, dtb, nil); err != nil {
		return err
	}

	if err := d.WriteLarge(KernelAddr, kernel, func(sent, total int) {
		if onProgress != nil && total > 0 {
			pct := 10 + (sent*70)/total
			onProgress(fmt.Sprintf("Mengirim Kernel Linux (%.1f / %.1f MB)...", float64(sent)/1048576, float64(total)/1048576), pct)
		}
	}); err != nil {
		return err
	}

	if err := d.WriteLarge(InitrdAddr, initrd, func(sent, total int) {
		if onProgress != nil && total > 0 {
			pct := 80 + (sent*15)/total
			onProgress(fmt.Sprintf("Mengirim Initrd Installer (%.1f / %.1f MB)...", float64(sent)/1048576, float64(total)/1048576), pct)
		}
	}); err != nil {
		return err
	}

	trampWords := [9]uint32{
		0xD5034FDF,
		movzLsl16(0, 0x0380),
		0xAA1F03E1,
		0xAA1F03E2,
		0xAA1F03E3,
		movzLsl16(4, 0x0120),
		0xD5033F9F,
		0xD5033FDF,
		0xD61F0080,
	}
	tramp := make([]byte, 36)
	for i, w := range trampWords {
		binary.LittleEndian.PutUint32(tramp[i*4:], w)
	}
	if err := d.ControlOut(0x40, ReqWriteMem, uint16(TrampAddr>>16), uint16(TrampAddr&0xFFFF), tramp); err != nil {
		return fmt.Errorf("gagal menulis trampoline: %w", err)
	}
	verify, err := d.ReadMem(TrampAddr, len(tramp))
	if err != nil || string(verify) != string(tramp) {
		return errors.New("verifikasi memori trampoline gagal")
	}

	if onProgress != nil {
		onProgress("Menjalankan RAM Linux di Clova ON+...", 98)
	}
	cmd := append([]byte(fmt.Sprintf("dcache off; icache off; go 0x%08x", TrampAddr)), 0)
	_ = d.ControlOut(0x40, ReqBulkCmd, 0, 2, cmd)
	return nil
}
