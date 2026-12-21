package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

type Telemetry struct {
	LANIP          string `json:"lan_ip,omitempty"`
	SSID           string `json:"ssid,omitempty"`
	Hostname       string `json:"hostname,omitempty"`
	FWVersion      string `json:"fw_version,omitempty"`
	RAMUsedMB      int    `json:"ram_used_mb,omitempty"`
	RAMTotalMB     int    `json:"ram_total_mb,omitempty"`
	StorageUsedMB  int    `json:"storage_used_mb,omitempty"`
	StorageTotalMB int    `json:"storage_total_mb,omitempty"`
	RSSI           int    `json:"rssi,omitempty"`
	UptimeSec       int64  `json:"uptime_sec,omitempty"`
	Volume          int    `json:"volume"`
	EQ              []int  `json:"eq,omitempty"`
	LEDState        string `json:"led_state,omitempty"`
	State           string `json:"state,omitempty"`
	Muted           bool   `json:"muted"`
	BluetoothActive bool   `json:"bluetooth_active"`
	MusicState      string `json:"music_state,omitempty"`
	MusicTitle      string `json:"music_title,omitempty"`
	AudioMode       string `json:"audio_mode,omitempty"`
	Transport       string `json:"transport,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "req-clv-" + hex.EncodeToString(b[:])
}

func readRAMMB() (usedMB, totalMB int) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	var totalKB, availKB, freeKB int64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		v, _ := strconv.ParseInt(fields[1], 10, 64)
		switch fields[0] {
		case "MemTotal:":
			totalKB = v
		case "MemAvailable:":
			availKB = v
		case "MemFree:":
			freeKB = v
		}
	}
	if totalKB <= 0 {
		return 0, 0
	}
	if availKB <= 0 {
		availKB = freeKB
	}
	usedKB := totalKB - availKB
	if usedKB < 0 {
		usedKB = 0
	}
	return int(usedKB / 1024), int(totalKB / 1024)
}

func readUptimeSec() int64 {
	raw, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return 0
	}
	parts := strings.Split(fields[0], ".")
	sec, _ := strconv.ParseInt(parts[0], 10, 64)
	return sec
}

func readStorageMB() (usedMB, totalMB int) {
	out, err := exec.Command("df", "-m", "/").Output()
	if err != nil {
		return 0, 0
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return 0, 0
	}
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 4 {
		return 0, 0
	}
	tot, _ := strconv.Atoi(fields[1])
	used, _ := strconv.Atoi(fields[2])
	return used, tot
}

func readWlanInfo(ifaceName string) (ipAddr, macAddr, ssid string, rssi int) {
	if iface, err := net.InterfaceByName(ifaceName); err == nil {
		macAddr = strings.ToUpper(iface.HardwareAddr.String())
		if addrs, err := iface.Addrs(); err == nil {
			for _, a := range addrs {
				if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil {
					ipStr := ipNet.IP.String()
					if ipStr != "192.168.4.1" {
						ipAddr = ipStr
						break
					}
				}
			}
		}
	}
	if out, err := exec.Command("wpa_cli", "-i", ifaceName, "status").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "ssid=") {
				ssid = strings.TrimSpace(strings.TrimPrefix(line, "ssid="))
			}
		}
	}
	if out, err := exec.Command("wpa_cli", "-i", ifaceName, "signal_poll").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "RSSI=") {
				rssi, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "RSSI=")))
			}
		}
	}
	return ipAddr, macAddr, ssid, rssi
}

func readFallbackMAC(ifaceName string) string {
	for _, p := range []string{
		"/sys/class/net/" + ifaceName + "/address",
		"/sys/class/net/wlan0/address",
		"/sys/class/net/eth0/address",
	} {
		if raw, err := os.ReadFile(p); err == nil {
			s := strings.ToUpper(strings.TrimSpace(string(raw)))
			if len(s) == 17 {
				return s
			}
		}
	}
	return ""
}

func readVolumePercent() int {
	if raw, err := os.ReadFile(defaultVolumeFile); err == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && v >= 0 && v <= 100 {
			return v
		}
	}
	for _, ctrl := range []string{"Softmaster", "Master", "PCM", "DAC", "Speaker", "Headphone"} {
		out, err := exec.Command("amixer", "sget", ctrl).Output()
		if err != nil {
			continue
		}
		text := string(out)
		if idx := strings.Index(text, "["); idx >= 0 {
			rest := text[idx+1:]
			if end := strings.Index(rest, "%]"); end > 0 && end <= 3 {
				if v, err := strconv.Atoi(rest[:end]); err == nil && v >= 0 && v <= 100 {
					return v
				}
			}
		}
	}
	return 50
}

func readSavedEQ() []int {
	raw, err := os.ReadFile(defaultEQFile)
	if err != nil {
		return nil
	}
	var payload struct {
		EQ []int `json:"eq"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil && len(payload.EQ) == 5 {
		return payload.EQ
	}
	return nil
}

func readActivityState() string {
	if micMuted {
		return "muted"
	}
	if raw, err := os.ReadFile("/tmp/clova_state"); err == nil {
		s := strings.ToLower(strings.TrimSpace(string(raw)))
		if s != "" {
			return s
		}
	}
	if data, err := os.ReadFile("/tmp/xiaozhi-live.log"); err == nil && len(data) > 0 {
		start := len(data) - 1024
		if start < 0 {
			start = 0
		}
		tail := strings.ToLower(string(data[start:]))
		lines := strings.Split(tail, "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			ln := lines[i]
			if strings.Contains(ln, "speaking") || strings.Contains(ln, "tts") || strings.Contains(ln, "playing") {
				return "speaking"
			}
			if strings.Contains(ln, "listening") || strings.Contains(ln, "wake") || strings.Contains(ln, "recording") {
				return "listening"
			}
			if strings.Contains(ln, "thinking") || strings.Contains(ln, "stt") {
				return "thinking"
			}
			if strings.Contains(ln, "idle") || strings.Contains(ln, "standby") {
				return "idle"
			}
		}
	}
	return "idle"
}

func readLEDState() string {
	return readHardwareLEDState()
}

func collectTelemetry(ifaceName, fwVersion string) Telemetry {
	ip, _, ssid, rssi := readWlanInfo(ifaceName)
	ramUsed, ramTot := readRAMMB()
	stUsed, stTot := readStorageMB()
	host, _ := os.Hostname()
	if host == "" {
		host = "clova.local"
	}
	vol := readVolumePercent()
	eq := readSavedEQ()
	state := readActivityState()
	muted := micMuted
	bt := false
	if rst, err := fetchRustStatus(); err == nil && rst != nil {
		if rst.Volume >= 0 && rst.Volume <= 100 {
			vol = rst.Volume
		}
		muted = rst.MicMuted
		bt = rst.BluetoothActive
		state = normalizeRustState(rst.State, rst.MicMuted, rst.BluetoothActive)
		if req := rst.eqInts(); len(req) == 5 {
			eq = req
		}
		if ssid == "" && rst.WifiSSID != "" {
			ssid = rst.WifiSSID
		}
	}
	mState, mTitle, _ := globalAudioPlayer.Snapshot()
	return Telemetry{
		LANIP:           ip,
		SSID:            ssid,
		Hostname:        host,
		FWVersion:       fwVersion,
		RAMUsedMB:       ramUsed,
		RAMTotalMB:      ramTot,
		StorageUsedMB:   stUsed,
		StorageTotalMB:  stTot,
		RSSI:            rssi,
		UptimeSec:       readUptimeSec(),
		Volume:          vol,
		EQ:              eq,
		LEDState:        readHardwareLEDState(),
		State:           state,
		Muted:           muted,
		BluetoothActive: bt,
		MusicState:      mState,
		MusicTitle:      mTitle,
		AudioMode:       globalAudioPlayer.GetMode(),
		Transport:       "agent",
		RequestID:       newRequestID(),
	}
}
