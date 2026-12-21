package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

//go:embed ca_bundle.pem
var embeddedCABundle []byte

func buildClovaTLSConfig() *tls.Config {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	pool.AppendCertsFromPEM(embeddedCABundle)
	return &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}
}

func maybeSyncClock() {
	if time.Now().Year() >= 2025 {
		return
	}
	for _, srv := range []string{"time.cloudflare.com", "time.google.com", "pool.ntp.org"} {
		if err := exec.Command("ntpdate", "-u", "-t", "3", srv).Run(); err == nil {
			log.Printf("[WSS] Clock synced via %s -> %s", srv, time.Now().UTC().Format(time.RFC3339))
			return
		}
	}
}

const (
	defaultEQFile     = "/etc/xiaozhi/eq.json"
	defaultVolumeFile = "/etc/xiaozhi/volume"
	defaultAgentLog   = "/tmp/clova-agent.log"
	defaultXiaozhiLog = "/tmp/xiaozhi.log"
)

type clovaCommand struct {
	Type      string `json:"type"`
	Action    string `json:"action"`
	RequestID string `json:"request_id"`
	Volume    *int   `json:"volume,omitempty"`
	EQ        []int  `json:"eq,omitempty"`
	EQEnabled *bool  `json:"eq_enabled,omitempty"`
	EQPreset  string `json:"eq_preset,omitempty"`
	LED       string `json:"led,omitempty"`
	Muted     *bool  `json:"muted,omitempty"`
	Enabled   *bool  `json:"enabled,omitempty"`
	Lines     int    `json:"lines,omitempty"`
	Component string `json:"component,omitempty"`
	URL       string `json:"url,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	StreamURL string `json:"stream_url,omitempty"`
	VideoID   string `json:"video_id,omitempty"`
	Title     string `json:"title,omitempty"`
	Mode      string `json:"mode,omitempty"`
}

// commandHooks allows unit tests to stub hardware/system side effects safely.
type commandHooks struct {
	setVolume    func(vol int) error
	saveEQ       func(eq []int) error
	setLED       func(color string) error
	setMute      func(muted bool, ifaceName string) error
	setBluetooth func(enabled bool) error
	listen       func() error
	abort        func() error
	playTest       func() error
	testMic        func() (string, error)
	restartXiaozhi func() error
	reboot         func()
	readLogs       func(lines int) []string
	resetWifi      func(reason, reqID string)
	runOTA         func(component, downloadURL, sha256, reqID string) error
}

func defaultCommandHooks() commandHooks {
	return commandHooks{
		setVolume:      applySystemVolume,
		saveEQ:         saveSystemEQ,
		setLED:         applySystemLED,
		setMute:        applySystemMute,
		setBluetooth:   applySystemBluetooth,
		listen:         triggerRustListen,
		abort:          triggerRustAbort,
		playTest:       playTestChime,
		testMic:        runMicTest,
		restartXiaozhi: triggerRustRestart,
		reboot: func() {
			_ = exec.Command("sync").Run()
			if err := exec.Command("reboot").Start(); err != nil {
				log.Printf("[SYS] reboot failed: %v", err)
			}
		},
		readLogs:  readRecentLogs,
		resetWifi: triggerWifiReset,
		runOTA: func(component, downloadURL, sha256, reqID string) error {
			if err := PerformSafeOTA(component, downloadURL, sha256, reqID); err != nil {
				return err
			}
			// Trigger clean respawn: clova-xiaozhi-rs via restart/killall, clova-agent via in-place syscall.Exec
			if component == "clova-xiaozhi-rs" {
				go func() {
					time.Sleep(600 * time.Millisecond)
					_ = triggerRustRestart()
				}()
			} else if component == "clova-agent" {
				go func() {
					time.Sleep(800 * time.Millisecond)
					restartSelfAfterOTA("/usr/local/bin/clova-agent")
				}()
			}
			return nil
		},
	}
}

func applySystemVolume(vol int) error {
	if vol < 0 || vol > 100 {
		return fmt.Errorf("volume out of range: %d", vol)
	}
	// 1. Apply live directly to clova-xiaozhi-rs (:8080/api/action) so active TTS/speaker changes IMMEDIATELY
	rustOK := false
	if _, err := postRustAction(map[string]any{"action": "volume", "value": vol}); err == nil {
		rustOK = true
	}

	// 2. Always persist to /etc/xiaozhi/volume (used by offline prompts & boot)
	_ = os.MkdirAll(filepath.Dir(defaultVolumeFile), 0o755)
	writeErr := os.WriteFile(defaultVolumeFile, []byte(fmt.Sprintf("%d\n", vol)), 0o644)

	// 3. Apply to ALSA Softmaster & standard fallbacks
	volArg := fmt.Sprintf("%d%%", vol)
	applied := false
	for _, ctrl := range []string{"Softmaster", "Master", "PCM", "DAC", "Speaker", "Headphone"} {
		if err := exec.Command("amixer", "sset", ctrl, volArg).Run(); err == nil {
			applied = true
			break
		}
	}
	if !rustOK && !applied && writeErr != nil {
		return fmt.Errorf("volume apply failed: %w", writeErr)
	}
	return nil
}

func applySystemLED(color string) error {
	c := strings.ToLower(strings.TrimSpace(color))
	switch c {
	case "green", "blue", "purple", "magenta", "yellow", "red", "cyan", "white", "off":
	default:
		return fmt.Errorf("unsupported led color: %s", color)
	}
	if c == "purple" {
		c = "magenta"
	}
	_ = os.WriteFile("/tmp/clova_led_state", []byte(c+"\n"), 0o644)
	if _, err := postRustAction(map[string]any{"action": "led", "color": c}); err == nil {
		return nil
	}
	if err := exec.Command("/usr/local/bin/clova-led", c).Run(); err != nil {
		return fmt.Errorf("led command failed: %w", err)
	}
	return nil
}

func applySystemMute(muted bool, ifaceName string) error {
	btnActionMu.Lock()
	micMuted = muted
	btnActionMu.Unlock()
	if _, err := postRustAction(map[string]any{"action": "mic_mute", "value": muted}); err == nil {
		return nil
	}
	state := "unmute"
	led := "green"
	if muted {
		state = "mute"
		led = "red"
	}
	for _, ctrl := range []string{"Capture", "Mic", "Softmaster", "Master"} {
		if err := exec.Command("amixer", "sset", ctrl, state).Run(); err == nil {
			break
		}
	}
	_ = os.WriteFile("/tmp/clova_led_state", []byte(led+"\n"), 0o644)
	_ = exec.Command("/usr/local/bin/clova-led", led).Run()
	return nil
}

func applySystemBluetooth(enabled bool) error {
	_, err := postRustAction(map[string]any{"action": "bluetooth", "value": enabled})
	return err
}

func triggerRustListen() error {
	_, err := postRustAction(map[string]any{"action": "listen"})
	return err
}

func triggerRustAbort() error {
	_, err := postRustAction(map[string]any{"action": "abort"})
	return err
}

func triggerRustRestart() error {
	if _, err := postRustAction(map[string]any{"action": "restart"}); err == nil {
		return nil
	}
	return exec.Command("killall", "clova-xiaozhi-rs").Run()
}

// restorePersistedAudioOnBoot waits briefly for clova-xiaozhi-rs (:8080) after boot and re-applies
// saved non-flat 5-band EQ from /etc/xiaozhi/eq.json if the DSP engine booted flat.
func restorePersistedAudioOnBoot() {
	savedEQ := readSavedEQ()
	if len(savedEQ) != 5 {
		return
	}
	nonFlat := false
	for _, b := range savedEQ {
		if b != 0 {
			nonFlat = true
			break
		}
	}
	if !nonFlat {
		return
	}
	for i := 0; i < 10; i++ {
		time.Sleep(2 * time.Second)
		rst, err := fetchRustStatus()
		if err != nil || rst == nil {
			continue
		}
		cur := rst.eqInts()
		allZero := len(cur) == 5 && cur[0] == 0 && cur[1] == 0 && cur[2] == 0 && cur[3] == 0 && cur[4] == 0
		if allZero {
			if _, err := postRustEQ(true, "custom", savedEQ); err == nil {
				log.Printf("[BOOT] Restored persisted 5-band EQ %v to clova-xiaozhi-rs", savedEQ)
				notifyTelemetryNow()
			}
		}
		return
	}
}

func playTestChime() error {
	vol := readVolumePercent()
	_ = exec.Command("amixer", "-q", "sset", "Softmaster", fmt.Sprintf("%d%%", vol)).Run()
	for _, wav := range []string{"/usr/local/share/xiaozhi-wifi-ready.wav", "/usr/local/share/xiaozhi-offline-setup.wav"} {
		if _, err := os.Stat(wav); err == nil {
			go func(w string) {
				if err := exec.Command("/usr/bin/aplay", "-q", "-D", "plughw:0,0", w).Run(); err != nil {
					_ = exec.Command("/usr/bin/aplay", "-q", "-D", "plug:softvol", w).Run()
				}
			}(wav)
			return nil
		}
	}
	return fmt.Errorf("test audio file not found")
}

func runMicTest() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "arecord", "-q", "-t", "raw", "-f", "S16_LE", "-r", "16000", "-c", "1", "-d", "1")
	data, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("mic capture failed: %w", err)
	}
	samples := len(data) / 2
	if samples < 1600 {
		return "", fmt.Errorf("mic sample too short (%d bytes)", len(data))
	}
	var sumSq float64
	var peak int
	for i := 0; i < samples; i++ {
		s := int(int16(binary.LittleEndian.Uint16(data[i*2 : i*2+2])))
		if s < 0 {
			s = -s
		}
		if s > peak {
			peak = s
		}
		f := float64(s) / 32768.0
		sumSq += f * f
	}
	rms := math.Sqrt(sumSq / float64(samples))
	rmsDB := -96.0
	if rms > 1e-6 {
		rmsDB = 20.0 * math.Log10(rms)
	}
	peakPct := (peak * 100) / 32767
	return fmt.Sprintf("mic ok: peak=%d%% rms=%.1fdB", peakPct, rmsDB), nil
}

func saveSystemEQ(eq []int) error {
	if len(eq) != 5 {
		return fmt.Errorf("eq must have 5 bands")
	}
	for _, b := range eq {
		if b < -12 || b > 12 {
			return fmt.Errorf("eq band out of range: %d", b)
		}
	}
	// Apply live to clova-xiaozhi-rs 5-band DSP engine!
	_, _ = postRustEQ(true, "custom", eq)
	if err := os.MkdirAll(filepath.Dir(defaultEQFile), 0o755); err != nil {
		return err
	}
	raw, _ := json.Marshal(map[string]any{
		"eq":         eq,
		"updated_at": time.Now().UTC().Format(time.RFC3339),
	})
	return os.WriteFile(defaultEQFile, raw, 0o644)
}

func readRecentLogs(limit int) []string {
	if limit <= 0 {
		limit = 30
	}
	if limit > 100 {
		limit = 100
	}
	for _, p := range []string{"/tmp/xiaozhi-live.log", defaultAgentLog, defaultXiaozhiLog} {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		var all []string
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line != "" {
				all = append(all, line)
			}
		}
		_ = f.Close()
		if len(all) > 0 {
			if len(all) > limit {
				return all[len(all)-limit:]
			}
			return all
		}
	}
	if out, err := exec.Command("dmesg").Output(); err == nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) > limit {
			lines = lines[len(lines)-limit:]
		}
		return lines
	}
	return []string{"[clova-agent] no local log file found"}
}

func buildDialURL(cfg *ClovaMQTTConfig, mac string) (string, error) {
	u, err := url.Parse(cfg.BrokerURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("token", cfg.Token)
	if mac != "" {
		q.Set("mac", mac)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func handleClovaCommand(cmd clovaCommand, ifaceName string, hooks commandHooks, send func(any) error) {
	reqID := strings.TrimSpace(cmd.RequestID)
	if reqID == "" {
		reqID = newRequestID()
	}
	action := strings.ToLower(strings.TrimSpace(cmd.Action))

	sendAck := func(status, detail string) {
		_ = send(map[string]any{
			"type":       "ack",
			"request_id": reqID,
			"action":     action,
			"status":     status,
			"detail":     detail,
		})
	}

	switch action {
	case "reset_wifi":
		sendAck("ok", "entering hotspot Clova-Xiaozhi-Setup")
		go func() {
			time.Sleep(500 * time.Millisecond)
			hooks.resetWifi("remote_cmd", reqID)
		}()

	case "set_volume":
		if cmd.Volume == nil || *cmd.Volume < 0 || *cmd.Volume > 100 {
			sendAck("error", "volume must be 0..100")
			return
		}
		if err := hooks.setVolume(*cmd.Volume); err != nil {
			sendAck("error", err.Error())
			return
		}
		actual := *cmd.Volume
		if rst, err := fetchRustStatus(); err == nil && rst != nil && rst.Volume >= 0 && rst.Volume <= 100 {
			actual = rst.Volume
		} else if v := readVolumePercent(); v >= 0 && v <= 100 {
			actual = v
		}
		sendAck("ok", fmt.Sprintf("volume=%d%% (terverifikasi)", actual))
		tel := collectTelemetry(ifaceName, agentVersion)
		tel.Volume = actual
		tel.Transport = "mqtt-wss"
		tel.RequestID = reqID
		_ = send(map[string]any{"type": "telemetry", "request_id": reqID, "telemetry": tel})

	case "set_eq":
		if len(cmd.EQ) != 5 {
			sendAck("error", "eq requires 5 bands")
			return
		}
		if err := hooks.saveEQ(cmd.EQ); err != nil {
			sendAck("error", err.Error())
			return
		}
		sendAck("ok", fmt.Sprintf("eq=%v (DSP aktif)", cmd.EQ))
		tel := collectTelemetry(ifaceName, agentVersion)
		tel.EQ = cmd.EQ
		tel.Transport = "mqtt-wss"
		tel.RequestID = reqID
		_ = send(map[string]any{"type": "telemetry", "request_id": reqID, "telemetry": tel})

	case "set_led":
		if hooks.setLED == nil {
			sendAck("error", "led hook unavailable")
			return
		}
		if err := hooks.setLED(cmd.LED); err != nil {
			sendAck("error", err.Error())
			return
		}
		actualLed := readHardwareLEDState()
		if actualLed == "" {
			actualLed = cmd.LED
		}
		sendAck("ok", fmt.Sprintf("led=%s", actualLed))
		tel := collectTelemetry(ifaceName, agentVersion)
		tel.LEDState = actualLed
		tel.Transport = "mqtt-wss"
		tel.RequestID = reqID
		_ = send(map[string]any{"type": "telemetry", "request_id": reqID, "telemetry": tel})

	case "set_mute":
		if cmd.Muted == nil {
			sendAck("error", "muted boolean required")
			return
		}
		if hooks.setMute == nil {
			sendAck("error", "mute hook unavailable")
			return
		}
		if err := hooks.setMute(*cmd.Muted, ifaceName); err != nil {
			sendAck("error", err.Error())
			return
		}
		label := "unmuted"
		if *cmd.Muted {
			label = "muted"
		}
		sendAck("ok", label)
		tel := collectTelemetry(ifaceName, agentVersion)
		tel.Muted = *cmd.Muted
		tel.Transport = "mqtt-wss"
		tel.RequestID = reqID
		_ = send(map[string]any{"type": "telemetry", "request_id": reqID, "telemetry": tel})

	case "set_bluetooth":
		if cmd.Enabled == nil {
			sendAck("error", "enabled boolean required")
			return
		}
		if hooks.setBluetooth == nil {
			sendAck("error", "bluetooth hook unavailable")
			return
		}
		if err := hooks.setBluetooth(*cmd.Enabled); err != nil {
			sendAck("error", err.Error())
			return
		}
		label := "bluetooth=off"
		if *cmd.Enabled {
			label = "bluetooth=on"
		}
		sendAck("ok", label)
		tel := collectTelemetry(ifaceName, agentVersion)
		tel.BluetoothActive = *cmd.Enabled
		tel.Transport = "mqtt-wss"
		tel.RequestID = reqID
		_ = send(map[string]any{"type": "telemetry", "request_id": reqID, "telemetry": tel})

	case "listen":
		if hooks.listen == nil {
			sendAck("error", "listen hook unavailable")
			return
		}
		if err := hooks.listen(); err != nil {
			sendAck("error", err.Error())
			return
		}
		sendAck("ok", "listening dipicu")
		notifyTelemetryNow()

	case "abort":
		if hooks.abort == nil {
			sendAck("error", "abort hook unavailable")
			return
		}
		if err := hooks.abort(); err != nil {
			sendAck("error", err.Error())
			return
		}
		sendAck("ok", "TTS dihentikan")
		notifyTelemetryNow()

	case "play_test":
		if hooks.playTest == nil {
			sendAck("error", "play_test hook unavailable")
			return
		}
		if err := hooks.playTest(); err != nil {
			sendAck("error", err.Error())
			return
		}
		sendAck("ok", fmt.Sprintf("playing test chime at %d%%", readVolumePercent()))

	case "test_mic":
		if hooks.testMic == nil {
			sendAck("error", "test_mic hook unavailable")
			return
		}
		detail, err := hooks.testMic()
		if err != nil {
			sendAck("error", err.Error())
			return
		}
		sendAck("ok", detail)

	case "set_audio_mode":
		m, err := globalAudioPlayer.SetMode(cmd.Mode)
		if err != nil {
			sendAck("error", err.Error())
			return
		}
		label := "Via Server"
		if m == "clova" {
			label = "Via Clova (Direct)"
		}
		sendAck("ok", fmt.Sprintf("audio_mode=%s (%s)", m, label))
		tel := collectTelemetry(ifaceName, agentVersion)
		tel.AudioMode = m
		tel.Transport = "mqtt-wss"
		tel.RequestID = reqID
		_ = send(map[string]any{"type": "telemetry", "request_id": reqID, "telemetry": tel})

	case "play", "audio_play":
		if strings.TrimSpace(cmd.StreamURL) == "" && strings.TrimSpace(cmd.VideoID) == "" {
			sendAck("error", "stream_url or video_id is required")
			return
		}
		if err := globalAudioPlayer.PlayWithMode(cmd.StreamURL, cmd.VideoID, cmd.Title, cmd.Mode); err != nil {
			sendAck("error", err.Error())
			return
		}
		activeMode := cmd.Mode
		if activeMode == "" {
			activeMode = globalAudioPlayer.GetMode()
		}
		sendAck("ok", fmt.Sprintf("memutar YouTube (%s): %s", activeMode, cmd.Title))

	case "audio_pause", "pause":
		if globalAudioPlayer.Pause() {
			sendAck("ok", "musik dijeda")
		} else {
			sendAck("ok", "tidak ada musik yang sedang diputar")
		}

	case "audio_resume", "resume":
		if globalAudioPlayer.Resume() {
			sendAck("ok", "musik dilanjutkan")
		} else {
			sendAck("ok", "tidak ada musik yang dijeda")
		}

	case "audio_stop", "stop":
		globalAudioPlayer.Stop()
		sendAck("ok", "musik dihentikan")

	case "restart_xiaozhi":
		if hooks.restartXiaozhi == nil {
			sendAck("error", "restart_xiaozhi hook unavailable")
			return
		}
		if err := hooks.restartXiaozhi(); err != nil {
			sendAck("error", err.Error())
			return
		}
		sendAck("ok", "layanan clova-xiaozhi-rs direstart (~2 detik)")

	case "reboot":
		sendAck("ok", "rebooting Clova ON+")
		if hooks.reboot != nil {
			go func() {
				time.Sleep(500 * time.Millisecond)
				hooks.reboot()
			}()
		}

	case "req_log":
		lines := hooks.readLogs(cmd.Lines)
		for _, ln := range lines {
			_ = send(map[string]any{
				"type":       "log",
				"source":     "device",
				"level":      "info",
				"message":    ln,
				"request_id": reqID,
			})
		}
		sendAck("ok", fmt.Sprintf("sent %d log lines", len(lines)))

	case "ota":
		if _, _, err := ValidateOTARequest(cmd.Component, cmd.URL, cmd.SHA256); err != nil {
			sendAck("error", err.Error())
			return
		}
		sendAck("downloading", fmt.Sprintf("mengunduh OTA %s...", cmd.Component))
		_ = send(map[string]any{
			"type":       "log",
			"source":     "control",
			"level":      "sync",
			"message":    fmt.Sprintf("OTA %s: mengunduh & memverifikasi SHA-256 + ELF...", cmd.Component),
			"request_id": reqID,
		})
		go func() {
			if err := hooks.runOTA(cmd.Component, cmd.URL, cmd.SHA256, reqID); err != nil {
				sendAck("error", err.Error())
				return
			}
			_ = send(map[string]any{
				"type":       "log",
				"source":     "control",
				"level":      "ack",
				"message":    fmt.Sprintf("OTA %s: verifikasi OK, backup .bak tersimpan, me-restart proses...", cmd.Component),
				"request_id": reqID,
			})
			sendAck("ok", fmt.Sprintf("OTA %s diterapkan, restarting...", cmd.Component))
		}()

	default:
		sendAck("error", fmt.Sprintf("unsupported action: %s", action))
	}
}

// runWSSSession connects once to the authenticated WSS endpoint and serves telemetry + commands until closed.
func runWSSSession(ctx context.Context, cfg *ClovaMQTTConfig, ifaceName string, hooks commandHooks, telemetryInterval time.Duration) error {
	_, mac, _, _ := readWlanInfo(ifaceName)
	if mac == "" {
		mac = readFallbackMAC(ifaceName)
	}
	dialURL, err := buildDialURL(cfg, mac)
	if err != nil {
		return err
	}

	reqID := newRequestID()
	hdr := http.Header{}
	hdr.Set("X-Request-ID", reqID)
	hdr.Set("X-Clova-Agent-Version", agentVersion)
	if mac != "" {
		hdr.Set("X-Clova-MAC", mac)
	}

	maybeSyncClock()
	dialer := websocket.Dialer{
		HandshakeTimeout: 15 * time.Second,
		TLSClientConfig:  buildClovaTLSConfig(),
	}
	conn, resp, err := dialer.DialContext(ctx, dialURL, hdr)
	if err != nil {
		if resp != nil {
			return fmt.Errorf("wss dial HTTP %d: %w", resp.StatusCode, err)
		}
		return fmt.Errorf("wss dial: %w", err)
	}
	defer conn.Close()

	log.Printf("[%s] [WSS] Connected to %s (mac=%s)", reqID, cfg.BrokerURL, mac)

	var writeMu sync.Mutex
	sendJSON := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteJSON(v)
	}
	sendPing := func() error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteMessage(websocket.PingMessage, []byte("ping"))
	}

	_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))
		return nil
	})

	// Send initial telemetry immediately so dashboard shows online right away
	pushTelemetry := func() error {
		tel := collectTelemetry(ifaceName, agentVersion)
		tel.Transport = "mqtt-wss"
		return sendJSON(map[string]any{
			"type":       "telemetry",
			"request_id": tel.RequestID,
			"mac":        mac,
			"telemetry":  tel,
		})
	}
	if err := pushTelemetry(); err != nil {
		return fmt.Errorf("initial telemetry: %w", err)
	}

	if telemetryInterval <= 0 {
		telemetryInterval = 15 * time.Second
	}

	done := make(chan struct{})
	defer close(done)

	// Report live YouTube audio status (playing/paused/finished/stopped/error) back to gateway-go
	globalAudioPlayer.SetStatusCallback(func(status, videoID, title, detail string) {
		_ = sendJSON(map[string]any{
			"type":     "audio_status",
			"mac":      mac,
			"status":   status,
			"video_id": videoID,
			"title":    title,
			"detail":   detail,
		})
	})
	defer globalAudioPlayer.SetStatusCallback(nil)

	// Background telemetry, instant state-change sync (via live :8080 loopback + sysfs LED), one-way log tail, & ping loop
	go func() {
		telTicker := time.NewTicker(telemetryInterval)
		syncTicker := time.NewTicker(400 * time.Millisecond)
		pingTicker := time.NewTicker(25 * time.Second)
		defer telTicker.Stop()
		defer syncTicker.Stop()
		defer pingTicker.Stop()

		type liveSnap struct {
			vol        int
			led        string
			state      string
			muted      bool
			bt         bool
			eqKey      string
			eq         []int
			musicState string
			musicTitle string
		}
		readLiveSnap := func() liveSnap {
			mState, mTitle, _ := globalAudioPlayer.Snapshot()
			s := liveSnap{
				vol:        readVolumePercent(),
				led:        readHardwareLEDState(),
				state:      readActivityState(),
				muted:      micMuted,
				eq:         readSavedEQ(),
				musicState: mState,
				musicTitle: mTitle,
			}
			if rst, err := fetchRustStatus(); err == nil && rst != nil {
				if rst.Volume >= 0 && rst.Volume <= 100 {
					s.vol = rst.Volume
				}
				s.muted = rst.MicMuted
				s.bt = rst.BluetoothActive
				s.state = normalizeRustState(rst.State, rst.MicMuted, rst.BluetoothActive)
				if req := rst.eqInts(); len(req) == 5 {
					s.eq = req
				}
			}
			// Keep YouTube audio player synced in real time with live volume, mute, ducking & TTS speaking state
			globalAudioPlayer.SetLiveAudioState(s.vol, s.muted, s.state == "listening" || s.state == "speaking", s.state == "speaking")
			if len(s.eq) == 5 {
				s.eqKey = fmt.Sprintf("%d,%d,%d,%d,%d", s.eq[0], s.eq[1], s.eq[2], s.eq[3], s.eq[4])
			}
			return s
		}
		pushQuickState := func(s liveSnap) error {
			tel := map[string]any{
				"volume":           s.vol,
				"led_state":        s.led,
				"state":            s.state,
				"muted":            s.muted,
				"bluetooth_active": s.bt,
				"music_state":      s.musicState,
				"music_title":      s.musicTitle,
				"transport":        "mqtt-wss",
			}
			if len(s.eq) == 5 {
				tel["eq"] = s.eq
			}
			return sendJSON(map[string]any{
				"type":      "telemetry",
				"mac":       mac,
				"telemetry": tel,
			})
		}

		last := readLiveSnap()

		for {
			select {
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-done:
				return
			case <-telemetryNotifyCh:
				last = readLiveSnap()
				if err := pushQuickState(last); err != nil {
					_ = conn.Close()
					return
				}
			case <-syncTicker.C:
				cur := readLiveSnap()
				if cur.vol != last.vol || cur.led != last.led || cur.state != last.state || cur.muted != last.muted || cur.bt != last.bt || cur.eqKey != last.eqKey || cur.musicState != last.musicState || cur.musicTitle != last.musicTitle {
					last = cur
					if err := pushQuickState(cur); err != nil {
						_ = conn.Close()
						return
					}
				}
			case <-telTicker.C:
				if err := pushTelemetry(); err != nil {
					log.Printf("[WSS] telemetry write error: %v", err)
					_ = conn.Close()
					return
				}
				last = readLiveSnap()
			case <-pingTicker.C:
				if err := sendPing(); err != nil {
					log.Printf("[WSS] ping error: %v", err)
					_ = conn.Close()
					return
				}
			}
		}
	}()

	// One-way device log tailer (Clova -> Server -> Web), delta-only from EOF so RAM & bandwidth stay tiny.
	go startLogTailer(done, sendJSON)

	// Reader loop for incoming remote commands
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))

		var cmd clovaCommand
		if err := json.Unmarshal(raw, &cmd); err != nil {
			continue
		}
		if cmd.Type == "clova_cmd" || cmd.Type == "audio_command" || cmd.Action != "" {
			go handleClovaCommand(cmd, ifaceName, hooks, sendJSON)
		}
	}
}

// startLogTailer streams new log lines appended locally on Clova one-way to the server.
// Lightweight: starts at EOF, checks every 2s, caps 5 lines/tick and 300 chars/line.
func startLogTailer(done <-chan struct{}, send func(any) error) {
	paths := []string{"/tmp/xiaozhi-live.log", defaultAgentLog}
	offsets := make(map[string]int64, len(paths))
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil {
			offsets[p] = fi.Size()
		}
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			sent := 0
			for _, p := range paths {
				if sent >= 5 {
					break
				}
				fi, err := os.Stat(p)
				if err != nil {
					continue
				}
				off := offsets[p]
				if fi.Size() < off {
					off = 0
				}
				if fi.Size() == off {
					continue
				}
				f, err := os.Open(p)
				if err != nil {
					continue
				}
				_, _ = f.Seek(off, io.SeekStart)
				buf, _ := io.ReadAll(io.LimitReader(f, 4096))
				_ = f.Close()
				offsets[p] = off + int64(len(buf))
				for _, ln := range strings.Split(string(buf), "\n") {
					ln = strings.TrimSpace(ln)
					if ln == "" {
						continue
					}
					if len(ln) > 300 {
						ln = ln[:300]
					}
					_ = send(map[string]any{
						"type":    "log",
						"source":  "device",
						"level":   "info",
						"message": ln,
					})
					sent++
					if sent >= 5 {
						break
					}
				}
			}
		}
	}
}

// StartWSSLoop keeps the Clova agent connected to the configured 1-line WSS MQTT endpoint with backoff.
func StartWSSLoop(ctx context.Context, ifaceName string) {
	hooks := defaultCommandHooks()
	go func() {
		backoff := 2 * time.Second
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			cfg := LoadOneLineMQTTConfig(defaultMQTTFile, defaultConfig)
			if cfg == nil {
				time.Sleep(5 * time.Second)
				continue
			}

			started := time.Now()
			err := runWSSSession(ctx, cfg, ifaceName, hooks, 15*time.Second)
			if err != nil {
				log.Printf("[WSS] Disconnected (%v), reconnecting in %v", err, backoff)
			}
			if time.Since(started) > 30*time.Second {
				backoff = 2 * time.Second
			} else {
				backoff *= 2
				if backoff > 30*time.Second {
					backoff = 30 * time.Second
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		}
	}()
}
