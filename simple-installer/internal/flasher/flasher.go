package flasher

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"time"

	"clova-simple-flasher/internal/amlusb"
	"clova-simple-flasher/internal/pkgbin"
	"golang.org/x/crypto/ssh"
)

const (
	ClovaRAMIP   = "192.168.77.1"
	HostRAMIP    = "192.168.77.2"
	ClovaHostMAC = "02:43:4c:56:00:02"
)

// StatusSnapshot is polled by the local web UI to render the 1-click progress bar.
type StatusSnapshot struct {
	State       string `json:"state"` // idle, running, done, error
	Step        int    `json:"step"`  // 0..4
	Percent     int    `json:"percent"`
	Message     string `json:"message"`
	Error       string `json:"error,omitempty"`
	USBMode     string `json:"usb_mode"` // none, needs_driver, uboot, ram_linux
	USBMessage  string `json:"usb_message"`
	FirmwareVer string `json:"firmware_ver,omitempty"`
	OS          string `json:"os"`
}

// Engine coordinates USB detection and the 1-click flashing pipeline.
type Engine struct {
	mu       sync.RWMutex
	snapshot StatusSnapshot
}

func NewEngine() *Engine {
	return &Engine{
		snapshot: StatusSnapshot{
			State:   "idle",
			Message: "Colokkan kabel USB Clova ON+, lalu klik Mulai Flash.",
			OS:      runtime.GOOS,
		},
	}
}

func (e *Engine) Snapshot() StatusSnapshot {
	e.mu.RLock()
	snap := e.snapshot
	e.mu.RUnlock()

	snap.OS = runtime.GOOS
	// CRITICAL: Never send USB ReqIdentify (0x20) when state is "running" OR "done"!
	// Polling ReqIdentify while Clova is rebooting traps Amlogic U-Boot in USB Burn Mode (solid white LED).
	if snap.State == "idle" || snap.State == "error" {
		mode, msg := DetectUSB()
		snap.USBMode = mode
		snap.USBMessage = msg
	}
	return snap
}

// ResetToIdle returns the engine to idle state so the user can flash another device.
func (e *Engine) ResetToIdle() {
	e.mu.Lock()
	if e.snapshot.State != "running" {
		e.snapshot = StatusSnapshot{
			State:   "idle",
			Message: "Colokkan kabel USB Clova ON+, lalu klik Mulai Flash.",
			OS:      runtime.GOOS,
		}
	}
	e.mu.Unlock()
}

func (e *Engine) update(step, pct int, msg string) {
	e.mu.Lock()
	e.snapshot.Step = step
	e.snapshot.Percent = pct
	e.snapshot.Message = msg
	e.mu.Unlock()
}

func (e *Engine) fail(err error) {
	e.mu.Lock()
	e.snapshot.State = "error"
	e.snapshot.Error = err.Error()
	e.snapshot.Message = "Proses flash gagal."
	e.mu.Unlock()
}

// DetectUSB checks if Clova ON+ is connected in RAM Linux (192.168.77.1:22) or U-Boot (1B8E:C003).
func DetectUSB() (string, string) {
	if isRAMSSHReady(600 * time.Millisecond) {
		return "ram_linux", "Clova RAM Linux aktif (192.168.77.1) — Siap langsung flash!"
	}
	probe := amlusb.Probe()
	if probe.WinUSBReady {
		return "uboot", "Clova ON+ U-Boot terdeteksi (1B8E:C003) — Siap flash!"
	}
	if probe.NeedsDriver {
		if probe.ErrMessage != "" {
			return "needs_driver", probe.ErrMessage
		}
		return "needs_driver", "Clova ON+ terdeteksi, tetapi driver/izin USB belum siap."
	}
	return "none", "Menunggu kabel USB Clova ON+ dicolokkan..."
}

func isRAMSSHReady(timeout time.Duration) bool {
	c, err := net.DialTimeout("tcp", ClovaRAMIP+":22", timeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// Start launches the 1-click flashing sequence asynchronously.
func (e *Engine) Start(binPath string) error {
	e.mu.Lock()
	if e.snapshot.State == "running" {
		e.mu.Unlock()
		return errors.New("proses flash sedang berjalan")
	}
	e.snapshot = StatusSnapshot{
		State:   "running",
		Step:    1,
		Percent: 2,
		Message: "Memverifikasi integritas file firmware (.bin)...",
		OS:      runtime.GOOS,
	}
	e.mu.Unlock()

	go e.run(binPath)
	return nil
}

func (e *Engine) run(binPath string) {
	// Step 1: Decrypt & verify .bin strictly in memory
	bundle, err := pkgbin.Unpack(binPath)
	if err != nil {
		e.fail(err)
		return
	}
	e.mu.Lock()
	e.snapshot.FirmwareVer = bundle.Header.Version
	e.mu.Unlock()
	e.update(1, 10, fmt.Sprintf("Firmware v%s terverifikasi (AES-GCM + SHA-256 valid).", bundle.Header.Version))

	// Step 2: Boot RAM Linux via Amlogic U-Boot USB (skip if already in RAM Linux)
	if !isRAMSSHReady(1 * time.Second) {
		e.update(2, 12, "Menghubungkan ke Clova ON+ U-Boot USB (1B8E:C003)...")
		dev, err := amlusb.Open()
		if err != nil {
			e.fail(err)
			return
		}
		err = dev.BootRAMLinux(bundle.DTB, bundle.Kernel, bundle.Initrd, func(stage string, pct int) {
			overall := 12 + (pct*26)/100 // 12%..38%
			e.update(2, overall, stage)
		})
		dev.Close()
		if err != nil {
			e.fail(fmt.Errorf("gagal boot RAM Linux: %w", err))
			return
		}
	} else {
		e.update(2, 38, "Clova sudah dalam mode RAM Linux, melanjutkan...")
	}

	// Step 3: Wait for USB RNDIS & auto-configure 192.168.77.2/30
	e.update(3, 40, "Menunggu koneksi USB RNDIS dari Clova ON+...")
	if err := e.waitAndConfigureRNDIS(); err != nil {
		e.fail(err)
		return
	}
	e.update(3, 50, "Koneksi USB RNDIS (192.168.77.1) tersambung!")

	// Step 4: Flash hardened rootfs directly from memory into NAND ubi0_0 + verify before reboot
	if err := e.flashRootfsOverSSH(bundle.Rootfs); err != nil {
		e.fail(err)
		return
	}

	e.mu.Lock()
	e.snapshot.State = "done"
	e.snapshot.Step = 4
	e.snapshot.Percent = 100
	e.snapshot.Message = fmt.Sprintf("Flash Firmware v%s selesai & terverifikasi! Clova ON+ sedang booting otomatis (~30 detik).", bundle.Header.Version)
	e.mu.Unlock()
}

func (e *Engine) waitAndConfigureRNDIS() error {
	deadline := time.Now().Add(45 * time.Second)
	ipConfigured := false
	for time.Now().Before(deadline) {
		if isRAMSSHReady(1200 * time.Millisecond) {
			return nil
		}
		if !ipConfigured {
			if name, ok := findClovaRNDISInterface(); ok {
				e.update(3, 44, fmt.Sprintf("Mengatur IP USB RNDIS (%s -> %s)...", name, HostRAMIP))
				_ = ConfigureInterfaceIP(name)
				ipConfigured = true
			}
		}
		time.Sleep(1 * time.Second)
	}
	return errors.New("timeout menunggu koneksi USB RNDIS (192.168.77.1:22). Pastikan kabel USB terpasang kuat dan jalankan dengan hak Administrator/sudo")
}

func findClovaRNDISInterface() (string, bool) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", false
	}
	for _, iface := range ifaces {
		mac := strings.ToLower(iface.HardwareAddr.String())
		if mac == ClovaHostMAC {
			return iface.Name, true
		}
	}
	return "", false
}

func (e *Engine) flashRootfsOverSSH(rootfsGz []byte) error {
	cfg := &ssh.ClientConfig{
		User:            "root",
		Auth:            []ssh.AuthMethod{ssh.Password("")},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}

	var client *ssh.Client
	var err error
	for attempt := 0; attempt < 10; attempt++ {
		client, err = ssh.Dial("tcp", ClovaRAMIP+":22", cfg)
		if err == nil {
			break
		}
		time.Sleep(1 * time.Second)
	}
	if err != nil {
		return fmt.Errorf("gagal membuka sesi installer USB (192.168.77.1): %w", err)
	}
	defer client.Close()

	// Stage 4a: Cleanly detach/re-attach mtd system & wipe old rootfs
	e.update(4, 52, "Menyiapkan & membersihkan partisi NAND (ubi0_0)...")
	prepScript := `set -e
insmod /lib/modules/nand.ko 2>/dev/null || true
insmod /lib/modules/meson_nand.ko 2>/dev/null || true
insmod /lib/modules/ubi.ko 2>/dev/null || true
insmod /lib/modules/ubifs.ko 2>/dev/null || true
sleep 1
MTD_IDX=$(grep '"system"' /proc/mtd | cut -d: -f1 | sed 's/mtd//' | head -n 1)
if [ -z "$MTD_IDX" ]; then
  echo "ERROR: partisi system tidak ditemukan di /proc/mtd"
  exit 1
fi
umount /mnt/sys 2>/dev/null || true
ubidetach -m "$MTD_IDX" 2>/dev/null || true
ubiattach -m "$MTD_IDX"
mkdir -p /mnt/sys
mount -t ubifs /dev/ubi0_0 /mnt/sys
rm -rf /mnt/sys/*
`
	if out, err := runSSHCmd(client, prepScript); err != nil {
		return fmt.Errorf("gagal menyiapkan NAND: %w (%s)", err, strings.TrimSpace(out))
	}

	// Stage 4b: Stream tar -xpf - into /mnt/sys and wait for clean exit 0
	e.update(4, 56, "Menulis firmware ke memori NAND Clova ON+...")
	sess, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("gagal membuat sesi penulisan NAND: %w", err)
	}
	defer sess.Close()

	stdin, err := sess.StdinPipe()
	if err != nil {
		return err
	}
	var outBuf bytes.Buffer
	sess.Stdout = &outBuf
	sess.Stderr = &outBuf

	if err := sess.Start("set -e; tar -xpf - -C /mnt/sys"); err != nil {
		return fmt.Errorf("gagal memulai ekstraksi NAND: %w", err)
	}

	rawReader := &countingReader{r: bytes.NewReader(rootfsGz)}
	gz, err := gzip.NewReader(rawReader)
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("gagal membuka stream gzip rootfs: %w", err)
	}

	totalGz := int64(len(rootfsGz))
	buf := make([]byte, 256*1024)
	lastPct := -1
	for {
		n, rerr := gz.Read(buf)
		if n > 0 {
			if _, werr := stdin.Write(buf[:n]); werr != nil {
				_ = gz.Close()
				_ = stdin.Close()
				return fmt.Errorf("gagal mengirim data ke NAND: %w (%s)", werr, strings.TrimSpace(outBuf.String()))
			}
			pct := int((rawReader.n * 100) / totalGz)
			if pct > 100 {
				pct = 100
			}
			if pct != lastPct {
				lastPct = pct
				overall := 56 + (pct*36)/100 // 56%..92%
				e.update(4, overall, fmt.Sprintf("Menulis firmware ke NAND: %d%% (%.1f / %.1f MB)",
					pct, float64(rawReader.n)/1048576, float64(totalGz)/1048576))
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = gz.Close()
			_ = stdin.Close()
			return fmt.Errorf("gagal membaca stream rootfs: %w", rerr)
		}
	}
	_ = gz.Close()
	_ = stdin.Close()

	if err := sess.Wait(); err != nil {
		return fmt.Errorf("ekstraksi tar ke NAND gagal: %w (%s)", err, strings.TrimSpace(outBuf.String()))
	}

	// Stage 4c: Verify critical boot & runtime files on NAND, sync, umount, ubidetach, reboot
	e.update(4, 94, "Memverifikasi file sistem di NAND & menyinkronkan...")
	finalizeScript := `set -e
mkdir -p /mnt/sys/etc/xiaozhi /mnt/sys/tmp /mnt/sys/proc /mnt/sys/sys /mnt/sys/dev /mnt/sys/run /mnt/sys/bkupgrade
[ -e /mnt/sys/sbin/init ] || { echo "MISSING /sbin/init"; exit 1; }
[ -x /mnt/sys/etc/init.d/rcS ] || { echo "MISSING /etc/init.d/rcS"; exit 1; }
[ -x /mnt/sys/etc/init.d/S99xiaozhi ] || { echo "MISSING /etc/init.d/S99xiaozhi"; exit 1; }
[ -x /mnt/sys/usr/local/bin/clova-agent ] || { echo "MISSING /usr/local/bin/clova-agent"; exit 1; }
[ -x /mnt/sys/usr/local/bin/clova-xiaozhi-rs ] || { echo "MISSING /usr/local/bin/clova-xiaozhi-rs"; exit 1; }
sync
umount /mnt/sys
MTD_IDX=$(grep '"system"' /proc/mtd | cut -d: -f1 | sed 's/mtd//' | head -n 1)
ubidetach -m "$MTD_IDX" 2>/dev/null || true
echo "VERIFY_AND_FLASH_OK"
(sleep 1; reboot -f) >/dev/null 2>&1 &
`
	out, err := runSSHCmd(client, finalizeScript)
	if err != nil && !strings.Contains(out, "VERIFY_AND_FLASH_OK") {
		return fmt.Errorf("verifikasi/sync NAND gagal: %w (%s)", err, strings.TrimSpace(out))
	}
	return nil
}

func runSSHCmd(client *ssh.Client, script string) (string, error) {
	sess, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()
	out, err := sess.CombinedOutput(script)
	return string(out), err
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
