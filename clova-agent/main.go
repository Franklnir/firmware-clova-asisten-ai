package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	agentVersion     = "1.6.4"
	defaultResetBin  = "/usr/local/bin/clova-reset-wifi"
	defaultForceFile = "/etc/xiaozhi/force_hotspot"
	defaultConfig    = "/etc/xiaozhi/config.json"
	defaultMQTTFile  = "/etc/xiaozhi/mqtt_url"
)

type ClovaMQTTConfig struct {
	BrokerURL string
	Token     string
}

// ParseOneLineMQTTURL parses a 1-line link like wss://xiaozhiscig.biz.id/ws/device/clova?token=clv_live_...
func ParseOneLineMQTTURL(raw string) (*ClovaMQTTConfig, error) {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "\"'`")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, " ", "")
	if s == "" {
		return nil, fmt.Errorf("empty mqtt url")
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("invalid mqtt url: %w", err)
	}
	if u.Scheme != "wss" && u.Scheme != "ws" {
		return nil, fmt.Errorf("mqtt url must use wss:// or ws://")
	}
	tok := strings.TrimSpace(u.Query().Get("token"))
	if !strings.HasPrefix(tok, "clv_live_") || len(tok) < 20 {
		return nil, fmt.Errorf("invalid clova mqtt token")
	}
	path := u.Path
	// Backward compatibility: rewrite legacy /mqtt path to Nginx-proxied /ws/device/clova
	if path == "" || path == "/" || path == "/mqtt" {
		path = "/ws/device/clova"
	}
	return &ClovaMQTTConfig{
		BrokerURL: fmt.Sprintf("%s://%s%s", u.Scheme, u.Host, path),
		Token:     tok,
	}, nil
}

// LoadOneLineMQTTConfig reads 1-line MQTT link from /etc/xiaozhi/mqtt_url or /etc/xiaozhi/config.json (cloud_token).
func LoadOneLineMQTTConfig(mqttFile, cfgFile string) *ClovaMQTTConfig {
	if raw, err := os.ReadFile(mqttFile); err == nil {
		if cfg, err := ParseOneLineMQTTURL(string(raw)); err == nil {
			return cfg
		}
	}
	if raw, err := os.ReadFile(cfgFile); err == nil {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			for _, key := range []string{"mqtt_url", "cloud_token"} {
				if v, ok := m[key].(string); ok {
					if cfg, err := ParseOneLineMQTTURL(v); err == nil {
						return cfg
					}
				}
			}
		}
	}
	return nil
}

var resetMu sync.Mutex
var lastResetAt time.Time

func triggerWifiReset(reason, reqID string) {
	resetMu.Lock()
	if !lastResetAt.IsZero() && time.Since(lastResetAt) < 10*time.Second {
		resetMu.Unlock()
		return
	}
	lastResetAt = time.Now()
	resetMu.Unlock()

	if reqID == "" {
		reqID = newRequestID()
	}
	log.Printf("[%s] [RESET-WIFI] Triggered by %s -> executing %s", reqID, reason, defaultResetBin)
	cmd := exec.Command(defaultResetBin, reason, reqID)
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Printf("[%s] [RESET-WIFI] script error: %v (%s)", reqID, err, strings.TrimSpace(string(out)))
	}
}

func startForceHotspotWatcher(ifaceName string) {
	go func() {
		for {
			time.Sleep(1 * time.Second)
			if _, err := os.Stat(defaultForceFile); err == nil {
				ip, _, _, _ := readWlanInfo(ifaceName)
				// If wlan0 still has a station IP, S99xiaozhi hasn't switched to hotspot yet -> force reset now!
				if ip != "" {
					triggerWifiReset("force_hotspot_flag", newRequestID())
				}
			}
		}
	}()
}

func startLocalHealthServer(listenAddr, ifaceName string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if reqID == "" {
			reqID = newRequestID()
		}
		w.Header().Set("X-Request-ID", reqID)
		w.Header().Set("Content-Type", "application/json")
		tel := collectTelemetry(ifaceName, agentVersion)
		tel.RequestID = reqID
		mqttCfg := LoadOneLineMQTTConfig(defaultMQTTFile, defaultConfig)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":              true,
			"request_id":      reqID,
			"agent_version":   agentVersion,
			"mqtt_configured": mqttCfg != nil,
			"telemetry":       tel,
		})
	})
	mux.HandleFunc("/reset-wifi", func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if reqID == "" {
			reqID = newRequestID()
		}
		w.Header().Set("X-Request-ID", reqID)
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "request_id": reqID, "error": "POST required"})
			return
		}
		go triggerWifiReset("local_http", reqID)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "request_id": reqID, "message": "reset_wifi triggered"})
	})
	go func() {
		log.Printf("[HTTP] Local agent health endpoint listening on %s", listenAddr)
		if err := http.ListenAndServe(listenAddr, mux); err != nil {
			log.Printf("[HTTP] Local agent server error: %v", err)
		}
	}()
}

func main() {
	iface := flag.String("iface", "wlan0", "Wi-Fi interface name")
	listen := flag.String("listen", "127.0.0.1:8082", "Local health/control listen address")
	portal := flag.String("portal", ":80", "Offline-only Wi-Fi/MQTT setup portal address")
	flag.Parse()

	log.Printf("[CLOVA-AGENT] Starting v%s (iface=%s portal=%s)", agentVersion, *iface, *portal)
	initRemoteYTProfilesAsync()

	// 1. Physical button watcher (Vol+/Vol-/Mute/Power + 3x quick press -> Wi-Fi reset, active in ALL modes)
	StartButtonWatcher(*iface, func(code uint16) {
		triggerWifiReset(fmt.Sprintf("button_3x_code_%d", code), newRequestID())
	})

	// 2. Watch /etc/xiaozhi/force_hotspot so voice/dashboard reset works immediately even when STA IP is active
	startForceHotspotWatcher(*iface)

	// 3. Local health & request_id endpoint (loopback only)
	startLocalHealthServer(*listen, *iface)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 4. Offline-only setup portal on :80 (auto-stops when Wi-Fi is online to save RAM)
	StartOfflinePortalController(ctx, *iface, *portal)

	// 4b. One-time boot audio restore (re-applies persisted 5-band EQ if clova-xiaozhi-rs booted flat)
	go restorePersistedAudioOnBoot()

	// 4c. Ensure S99xiaozhi uses IDLE_STANDBY_TIMEOUT>=180s so long TTS replies are not cut off at 30s
	go ensureS99IdleTimeoutOnBoot()

	// 5. Live authenticated WSS MQTT telemetry & remote command loop
	StartWSSLoop(ctx, *iface)

	// Keep daemon alive
	select {}
}
