package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var (
	rustAPIBaseURL = "http://127.0.0.1:8080"
	rustHTTPClient = &http.Client{
		Timeout: 1500 * time.Millisecond,
		Transport: &http.Transport{
			MaxIdleConns:        4,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     60 * time.Second,
		},
	}
	rustStatusClient = &http.Client{
		Timeout: 500 * time.Millisecond,
		Transport: &http.Transport{
			MaxIdleConns:        2,
			MaxIdleConnsPerHost: 2,
			IdleConnTimeout:     60 * time.Second,
		},
	}
)

type rustEQStatus struct {
	Enabled bool      `json:"enabled"`
	Preset  string    `json:"preset"`
	Bands   []float64 `json:"bands"`
}

type rustStatus struct {
	Version         string        `json:"version"`
	DeviceName      string        `json:"device_name"`
	State           string        `json:"state"`
	Volume          int           `json:"volume"`
	MicMuted        bool          `json:"mic_muted"`
	BluetoothActive bool          `json:"bluetooth_active"`
	WifiSSID        string        `json:"wifi_ssid"`
	EQ              *rustEQStatus `json:"eq"`
}

func (s *rustStatus) eqInts() []int {
	if s == nil || s.EQ == nil || len(s.EQ.Bands) != 5 {
		return nil
	}
	out := make([]int, 5)
	for i, v := range s.EQ.Bands {
		if v >= 0 {
			out[i] = int(v + 0.5)
		} else {
			out[i] = int(v - 0.5)
		}
	}
	return out
}

func normalizeRustState(raw string, muted, bt bool) string {
	if muted {
		return "muted"
	}
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "LISTENING":
		return "listening"
	case "SPEAKING":
		return "speaking"
	case "PROCESSING", "THINKING":
		return "thinking"
	case "BLUETOOTH":
		return "bluetooth"
	case "STANDBY", "IDLE":
		if bt {
			return "bluetooth"
		}
		return "idle"
	default:
		if bt {
			return "bluetooth"
		}
		return "idle"
	}
}

func fetchRustStatus() (*rustStatus, error) {
	resp, err := rustStatusClient.Get(rustAPIBaseURL + "/api/status")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rust status HTTP %d", resp.StatusCode)
	}
	var st rustStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16384)).Decode(&st); err != nil {
		return nil, err
	}
	return &st, nil
}

func isRustClientAlive() bool {
	st, err := fetchRustStatus()
	return err == nil && st != nil
}

func postRustAction(payload map[string]any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	resp, err := rustHTTPClient.Post(rustAPIBaseURL+"/api/action", "application/json", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("rust action HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		if parsed.Error != "" {
			return "", fmt.Errorf("%s", parsed.Error)
		}
		if parsed.Message != "" {
			return parsed.Message, nil
		}
	}
	return "ok", nil
}

func postRustEQ(enabled bool, preset string, bands []int) (string, error) {
	if strings.TrimSpace(preset) == "" {
		preset = "custom"
	}
	raw, err := json.Marshal(map[string]any{
		"enabled": enabled,
		"preset":  preset,
		"bands":   bands,
	})
	if err != nil {
		return "", err
	}
	resp, err := rustHTTPClient.Post(rustAPIBaseURL+"/api/eq", "application/json", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("rust eq HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil && parsed.Message != "" {
		return parsed.Message, nil
	}
	return fmt.Sprintf("eq=%v", bands), nil
}

func readSysfsBright(path string) (bool, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return false, false
	}
	return v > 0, true
}

func rgbToColorName(r, g, b bool) string {
	switch {
	case !r && !g && !b:
		return "off"
	case r && !g && !b:
		return "red"
	case !r && g && !b:
		return "green"
	case !r && !g && b:
		return "blue"
	case r && g && !b:
		return "yellow"
	case !r && g && b:
		return "cyan"
	case r && !g && b:
		return "magenta"
	default:
		return "white"
	}
}

// readHardwareLEDState reads the actual physical RGB LED state from Linux sysfs.
func readHardwareLEDState() string {
	if r, okR := readSysfsBright("/sys/class/leds/clova:red/brightness"); okR {
		g, okG := readSysfsBright("/sys/class/leds/clova:green/brightness")
		b, okB := readSysfsBright("/sys/class/leds/clova:blue/brightness")
		if okG && okB {
			return rgbToColorName(r, g, b)
		}
	}
	if r, okR := readSysfsBright("/sys/class/leds/led0/brightness"); okR {
		g, okG := readSysfsBright("/sys/class/leds/led1/brightness")
		b, okB := readSysfsBright("/sys/class/leds/led2/brightness")
		if okG && okB {
			return rgbToColorName(r, g, b)
		}
	}
	if raw, err := os.ReadFile("/tmp/clova_led_state"); err == nil {
		s := strings.ToLower(strings.TrimSpace(string(raw)))
		if s != "" {
			return s
		}
	}
	return "green"
}

var s99IdleTimeoutRe = regexp.MustCompile(`IDLE_STANDBY_TIMEOUT=([0-9]+)`)

const (
	defaultS99InitPath    = "/etc/init.d/S99xiaozhi"
	defaultIdleTimeoutSec = 180
)

// patchS99IdleTimeout raises IDLE_STANDBY_TIMEOUT in /etc/init.d/S99xiaozhi to at least targetSec
// so clova-xiaozhi-rs does not cut off long TTS responses mid-sentence at 30 seconds.
func patchS99IdleTimeout(content string, targetSec int) (string, bool) {
	if targetSec <= 0 {
		targetSec = defaultIdleTimeoutSec
	}
	if s99IdleTimeoutRe.MatchString(content) {
		changed := false
		updated := s99IdleTimeoutRe.ReplaceAllStringFunc(content, func(m string) string {
			sub := s99IdleTimeoutRe.FindStringSubmatch(m)
			if len(sub) < 2 {
				return m
			}
			cur, err := strconv.Atoi(sub[1])
			if err != nil || cur < targetSec {
				changed = true
				return fmt.Sprintf("IDLE_STANDBY_TIMEOUT=%d", targetSec)
			}
			return m
		})
		return updated, changed
	}
	const launchNeedle = `"$CLIENT_BIN" -iface`
	if strings.Contains(content, launchNeedle) {
		updated := strings.Replace(
			content,
			launchNeedle,
			fmt.Sprintf(`env IDLE_STANDBY_TIMEOUT=%d "$CLIENT_BIN" -iface`, targetSec),
			1,
		)
		return updated, true
	}
	return content, false
}

// ensureS99IdleTimeoutOnBoot patches /etc/init.d/S99xiaozhi once if IDLE_STANDBY_TIMEOUT < 180s
// and reloads only the S99xiaozhi supervisor + clova-xiaozhi-rs without interrupting Wi-Fi or clova-agent.
func ensureS99IdleTimeoutOnBoot() {
	if runtime.GOOS != "linux" {
		return
	}
	time.Sleep(2 * time.Second)
	raw, err := os.ReadFile(defaultS99InitPath)
	if err != nil {
		return
	}
	updated, changed := patchS99IdleTimeout(string(raw), defaultIdleTimeoutSec)
	if !changed {
		return
	}
	tmpPath := defaultS99InitPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(updated), 0o755); err != nil {
		log.Printf("[INIT] Failed writing %s: %v", tmpPath, err)
		return
	}
	if err := os.Rename(tmpPath, defaultS99InitPath); err != nil {
		_ = os.Remove(tmpPath)
		log.Printf("[INIT] Failed replacing %s: %v", defaultS99InitPath, err)
		return
	}
	log.Printf("[INIT] Patched %s: IDLE_STANDBY_TIMEOUT=%ds -> reloading supervisor", defaultS99InitPath, defaultIdleTimeoutSec)

	reloadCmd := `
if [ -f /var/run/clova-xiaozhi-sup.pid ]; then
  SP=$(cat /var/run/clova-xiaozhi-sup.pid 2>/dev/null || true)
  [ -n "$SP" ] && kill "$SP" 2>/dev/null || true
fi
for p in $(ps | grep "S99xiaozhi _supervise" | grep -v grep | awk '{print $1}'); do
  kill "$p" 2>/dev/null || true
done
killall clova-xiaozhi-rs 2>/dev/null || true
sleep 1
/etc/init.d/S99xiaozhi start
`
	if out, err := exec.Command("/bin/sh", "-c", reloadCmd).CombinedOutput(); err != nil {
		log.Printf("[INIT] Supervisor reload warning: %v (%s)", err, strings.TrimSpace(string(out)))
	} else {
		log.Printf("[INIT] Supervisor reloaded with IDLE_STANDBY_TIMEOUT=%ds", defaultIdleTimeoutSec)
	}
}
