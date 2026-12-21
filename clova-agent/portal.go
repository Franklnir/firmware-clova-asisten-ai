package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultWpaConf       = "/etc/xiaozhi/wpa_clova.conf"
	defaultScanCacheFile = "/tmp/wifi_scan_cache.txt"
	defaultConnectState  = "/tmp/wifi_connect_status.json"
	defaultLastWifiErr   = "/etc/xiaozhi/last_wifi_error.txt"
	defaultCloudURL      = "https://xiaozhiscig.biz.id"
	defaultOTAURL        = "https://api.tenclass.net/xiaozhi/ota/"
)

type WifiNetwork struct {
	SSID   string `json:"ssid"`
	RSSI   int    `json:"rssi"`
	Secure bool   `json:"secure"`
}

func isOfflineOrHotspot(ifaceName string) bool {
	iface, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return true
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return true
	}
	hasAP := false
	hasSTA := false
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil {
			ip := ipNet.IP.String()
			if ip == "192.168.4.1" {
				hasAP = true
			} else if !strings.HasPrefix(ip, "127.") && !strings.HasPrefix(ip, "169.254.") {
				hasSTA = true
			}
		}
	}
	if hasAP {
		return true
	}
	return !hasSTA
}

func readDeviceID(ifaceName string) string {
	for _, p := range []string{"/etc/xiaozhi/device_id", "/etc/xiaozhi/client-id"} {
		if raw, err := os.ReadFile(p); err == nil {
			s := strings.TrimSpace(string(raw))
			if s != "" {
				return s
			}
		}
	}
	_, mac, _, _ := readWlanInfo(ifaceName)
	if mac == "" {
		mac = readFallbackMAC(ifaceName)
	}
	if mac != "" {
		return mac
	}
	return "CLOVA-UNKNOWN"
}

func loadCloudSettings(cfgFile, mqttFile string) (cloudURL, otaURL, mqttURL string) {
	cloudURL = defaultCloudURL
	otaURL = defaultOTAURL
	if raw, err := os.ReadFile(cfgFile); err == nil {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			if v, ok := m["cloud_server_url"].(string); ok && strings.TrimSpace(v) != "" {
				cloudURL = strings.TrimSpace(v)
			}
			if v, ok := m["ota_url"].(string); ok && strings.TrimSpace(v) != "" {
				otaURL = strings.TrimSpace(v)
			}
			if v, ok := m["mqtt_url"].(string); ok && strings.TrimSpace(v) != "" {
				mqttURL = strings.TrimSpace(v)
			} else if v, ok := m["cloud_token"].(string); ok && strings.HasPrefix(strings.TrimSpace(v), "ws") {
				mqttURL = strings.TrimSpace(v)
			}
		}
	}
	if raw, err := os.ReadFile(mqttFile); err == nil {
		if s := strings.TrimSpace(string(raw)); s != "" {
			mqttURL = s
		}
	}
	return cloudURL, otaURL, mqttURL
}

func parseIwScanOutput(raw string) []WifiNetwork {
	bySSID := map[string]WifiNetwork{}
	var curSSID string
	curRSSI := -90
	curSecure := false
	flush := func() {
		s := strings.TrimSpace(curSSID)
		if s == "" || strings.HasPrefix(s, `\x00`) {
			return
		}
		if prev, ok := bySSID[s]; !ok || curRSSI > prev.RSSI {
			bySSID[s] = WifiNetwork{SSID: s, RSSI: curRSSI, Secure: curSecure}
		}
	}
	for _, line := range strings.Split(raw, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "BSS ") {
			flush()
			curSSID = ""
			curRSSI = -90
			curSecure = false
			continue
		}
		if strings.HasPrefix(l, "SSID:") {
			curSSID = strings.TrimSpace(strings.TrimPrefix(l, "SSID:"))
		} else if strings.HasPrefix(l, "signal:") {
			fields := strings.Fields(strings.TrimPrefix(l, "signal:"))
			if len(fields) > 0 {
				if f, err := strconv.ParseFloat(fields[0], 64); err == nil {
					curRSSI = int(f)
				}
			}
		} else if strings.Contains(l, "RSN:") || strings.Contains(l, "WPA:") || strings.Contains(l, "Privacy") {
			curSecure = true
		}
	}
	flush()
	return sortNetworks(bySSID)
}

var iwlistSSIDRe = regexp.MustCompile(`ESSID:"([^"]*)"`)
var iwlistSignalRe = regexp.MustCompile(`Signal level[=:](-?\d+)`)

func parseIwlistOutput(raw string) []WifiNetwork {
	bySSID := map[string]WifiNetwork{}
	blocks := strings.Split(raw, "Cell ")
	for _, blk := range blocks[1:] {
		m := iwlistSSIDRe.FindStringSubmatch(blk)
		if len(m) < 2 {
			continue
		}
		ssid := strings.TrimSpace(m[1])
		if ssid == "" {
			continue
		}
		rssi := -80
		if sm := iwlistSignalRe.FindStringSubmatch(blk); len(sm) >= 2 {
			if v, err := strconv.Atoi(sm[1]); err == nil {
				rssi = v
			}
		}
		secure := strings.Contains(blk, "Encryption key:on")
		if prev, ok := bySSID[ssid]; !ok || rssi > prev.RSSI {
			bySSID[ssid] = WifiNetwork{SSID: ssid, RSSI: rssi, Secure: secure}
		}
	}
	return sortNetworks(bySSID)
}

func sortNetworks(bySSID map[string]WifiNetwork) []WifiNetwork {
	out := make([]WifiNetwork, 0, len(bySSID))
	for _, n := range bySSID {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RSSI != out[j].RSSI {
			return out[i].RSSI > out[j].RSSI
		}
		return out[i].SSID < out[j].SSID
	})
	return out
}

func scanWifiNetworks(ifaceName string) ([]WifiNetwork, string) {
	// 1. Live single-radio AP-mode scan via iw ap-force
	if out, err := exec.Command("iw", "dev", ifaceName, "scan", "ap-force").CombinedOutput(); err == nil {
		if nets := parseIwScanOutput(string(out)); len(nets) > 0 {
			return nets, "iw-ap-force"
		}
	}
	// 2. Standard iwlist scan
	if out, err := exec.Command("iwlist", ifaceName, "scan").CombinedOutput(); err == nil {
		if nets := parseIwlistOutput(string(out)); len(nets) > 0 {
			return nets, "iwlist"
		}
	}
	// 3. Fallback pre-scan cache captured before hostapd started
	if raw, err := os.ReadFile(defaultScanCacheFile); err == nil {
		txt := string(raw)
		if nets := parseIwScanOutput(txt); len(nets) > 0 {
			return nets, "pre-scan-cache"
		}
		if nets := parseIwlistOutput(txt); len(nets) > 0 {
			return nets, "pre-scan-cache"
		}
	}
	return []WifiNetwork{}, "empty"
}

func writeWpaConf(path, ssid, password string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	esc := func(s string) string {
		s = strings.ReplaceAll(s, `\`, `\\`)
		return strings.ReplaceAll(s, `"`, `\"`)
	}
	var b strings.Builder
	b.WriteString("ctrl_interface=/var/run/wpa_supplicant\n")
	b.WriteString("country=ID\n")
	b.WriteString("update_config=1\n\n")
	b.WriteString("network={\n")
	b.WriteString(fmt.Sprintf("    ssid=\"%s\"\n", esc(ssid)))
	if strings.TrimSpace(password) == "" {
		b.WriteString("    key_mgmt=NONE\n")
	} else {
		b.WriteString(fmt.Sprintf("    psk=\"%s\"\n", esc(password)))
		b.WriteString("    key_mgmt=WPA-PSK\n")
	}
	b.WriteString("    scan_ssid=1\n")
	b.WriteString("}\n")
	return os.WriteFile(path, []byte(b.String()), 0o600)
}

func savePortalConfig(wpaPath, cfgPath, mqttPath, ssid, password, mqttURL, cloudURL, otaURL string) error {
	if strings.TrimSpace(ssid) != "" {
		if err := writeWpaConf(wpaPath, strings.TrimSpace(ssid), password); err != nil {
			return fmt.Errorf("simpan Wi-Fi gagal: %w", err)
		}
	}
	if strings.TrimSpace(mqttURL) != "" {
		if _, err := ParseOneLineMQTTURL(mqttURL); err != nil {
			return fmt.Errorf("Link MQTT tidak valid: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(mqttPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(mqttPath, []byte(strings.TrimSpace(mqttURL)+"\n"), 0o600); err != nil {
			return fmt.Errorf("simpan mqtt_url gagal: %w", err)
		}
	}

	cfg := map[string]any{}
	if raw, err := os.ReadFile(cfgPath); err == nil {
		_ = json.Unmarshal(raw, &cfg)
	}
	if strings.TrimSpace(cloudURL) != "" {
		cfg["cloud_server_url"] = strings.TrimSpace(cloudURL)
	} else if _, ok := cfg["cloud_server_url"]; !ok {
		cfg["cloud_server_url"] = defaultCloudURL
	}
	if strings.TrimSpace(otaURL) != "" {
		cfg["ota_url"] = strings.TrimSpace(otaURL)
	} else if _, ok := cfg["ota_url"]; !ok {
		cfg["ota_url"] = defaultOTAURL
	}
	if strings.TrimSpace(mqttURL) != "" {
		cfg["mqtt_url"] = strings.TrimSpace(mqttURL)
		cfg["cloud_token"] = strings.TrimSpace(mqttURL)
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return err
	}
	out, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(cfgPath, out, 0o600); err != nil {
		return fmt.Errorf("simpan config.json gagal: %w", err)
	}
	_ = os.Remove(defaultForceFile)
	return nil
}

func newOfflinePortalHandler(ifaceName string) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if reqID == "" {
			reqID = newRequestID()
		}
		w.Header().Set("X-Request-ID", reqID)
		w.Header().Set("Content-Type", "application/json")
		ip, mac, ssid, _ := readWlanInfo(ifaceName)
		if mac == "" {
			mac = readFallbackMAC(ifaceName)
		}
		cloudURL, otaURL, mqttURL := loadCloudSettings(defaultConfig, defaultMQTTFile)
		preview := ""
		if mqttURL != "" {
			if len(mqttURL) > 56 {
				preview = mqttURL[:56] + "..."
			} else {
				preview = mqttURL
			}
		}
		connState := "idle"
		connMsg := ""
		if raw, err := os.ReadFile(defaultConnectState); err == nil {
			var st struct {
				State   string `json:"state"`
				Message string `json:"message"`
			}
			if json.Unmarshal(raw, &st) == nil {
				if st.State != "" {
					connState = st.State
				}
				connMsg = st.Message
			}
		}
		lastErr := ""
		if raw, err := os.ReadFile(defaultLastWifiErr); err == nil {
			lastErr = strings.TrimSpace(string(raw))
		}
		if ip != "" && ip != "192.168.4.1" {
			connState = "connected"
			connMsg = fmt.Sprintf("Wi-Fi tersambung! IP: %s", ip)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":               true,
			"request_id":       reqID,
			"agent_version":    agentVersion,
			"mac":              mac,
			"device_id":        readDeviceID(ifaceName),
			"ip":               ip,
			"ssid":             ssid,
			"volume":           readVolumePercent(),
			"connect_state":    connState,
			"connect_message":  connMsg,
			"last_wifi_error":  lastErr,
			"cloud_server_url": cloudURL,
			"ota_url":          otaURL,
			"mqtt_configured":  mqttURL != "",
			"mqtt_preview":     preview,
		})
	})

	mux.HandleFunc("/api/scan", func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if reqID == "" {
			reqID = newRequestID()
		}
		w.Header().Set("X-Request-ID", reqID)
		w.Header().Set("Content-Type", "application/json")
		nets, src := scanWifiNetworks(ifaceName)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":         true,
			"request_id": reqID,
			"source":     src,
			"networks":   nets,
		})
	})

	mux.HandleFunc("/api/save", func(w http.ResponseWriter, r *http.Request) {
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
		var req struct {
			SSID           string `json:"ssid"`
			Password       string `json:"password"`
			MQTTURL        string `json:"mqtt_url"`
			CloudServerURL string `json:"cloud_server_url"`
			OTAURL         string `json:"ota_url"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "request_id": reqID, "error": "JSON tidak valid"})
			return
		}
		if strings.TrimSpace(req.SSID) == "" && strings.TrimSpace(req.MQTTURL) == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "request_id": reqID, "error": "Isi minimal SSID Wi-Fi atau Link MQTT 1 baris"})
			return
		}
		if err := savePortalConfig(defaultWpaConf, defaultConfig, defaultMQTTFile, req.SSID, req.Password, req.MQTTURL, req.CloudServerURL, req.OTAURL); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "request_id": reqID, "error": err.Error()})
			return
		}
		_ = os.Remove(defaultLastWifiErr)
		stBytes, _ := json.Marshal(map[string]string{
			"state":   "connecting",
			"ssid":    strings.TrimSpace(req.SSID),
			"message": fmt.Sprintf("Menyambung ke Wi-Fi %s... (lampu kuning)", strings.TrimSpace(req.SSID)),
		})
		_ = os.WriteFile(defaultConnectState, stBytes, 0o644)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":         true,
			"request_id": reqID,
			"state":      "connecting",
			"message":    fmt.Sprintf("Tersimpan! Speaker restart sebentar lalu langsung menyambung ke Wi-Fi %s. Tunggu suara \"Wi-Fi connected\" & lampu hijau.", strings.TrimSpace(req.SSID)),
		})
		go func() {
			time.Sleep(600 * time.Millisecond)
			_ = exec.Command("sync").Run()
			_ = exec.Command("killall", "hostapd", "dnsmasq", "udhcpd").Run()
			if err := exec.Command("reboot").Start(); err != nil {
				_ = exec.Command("/etc/init.d/S99xiaozhi", "restart").Start()
			}
		}()
	})

	// Captive portal probes & main setup page (Android, iOS, Windows, macOS)
	serveSetup := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(offlineSetupHTML))
	}
	for _, probe := range []string{
		"/hotspot-detect.html",
		"/library/test/success.html",
		"/canonical.html",
		"/redirect",
		"/ncsi.txt",
		"/connecttest.txt",
		"/success.txt",
		"/check_network_status.txt",
		"/setup",
		"/index.html",
	} {
		mux.HandleFunc(probe, serveSetup)
	}
	for _, redir := range []string{"/generate_204", "/gen_204"} {
		mux.HandleFunc(redir, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, "http://192.168.4.1/", http.StatusFound)
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, "http://192.168.4.1/", http.StatusFound)
			return
		}
		serveSetup(w, r)
	})

	return mux
}

// StartOfflinePortalController serves http://192.168.4.1 (:80) ONLY while offline/hotspot and shuts it down when online.
func StartOfflinePortalController(ctx context.Context, ifaceName, portalAddr string) {
	if portalAddr == "" {
		return
	}
	go func() {
		var mu sync.Mutex
		var srv *http.Server

		stopPortal := func() {
			mu.Lock()
			s := srv
			srv = nil
			mu.Unlock()
			if s != nil {
				log.Printf("[PORTAL] Wi-Fi online -> mematikan portal setup offline (%s) untuk hemat RAM", portalAddr)
				shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_ = s.Shutdown(shCtx)
				cancel()
			}
		}

		startPortal := func() {
			mu.Lock()
			if srv != nil {
				mu.Unlock()
				return
			}
			s := &http.Server{
				Addr:              portalAddr,
				Handler:           newOfflinePortalHandler(ifaceName),
				ReadHeaderTimeout: 10 * time.Second,
			}
			srv = s
			mu.Unlock()
			log.Printf("[PORTAL] Mode offline terdeteksi -> menjalankan portal setup di %s", portalAddr)
			go func() {
				if err := s.ListenAndServe(); err != nil && err != http.ErrServerClosed {
					log.Printf("[PORTAL] Server error (%s): %v", portalAddr, err)
					mu.Lock()
					if srv == s {
						srv = nil
					}
					mu.Unlock()
				}
			}()
		}

		for {
			select {
			case <-ctx.Done():
				stopPortal()
				return
			default:
			}
			if isOfflineOrHotspot(ifaceName) {
				startPortal()
			} else {
				stopPortal()
			}
			time.Sleep(2 * time.Second)
		}
	}()
}

const offlineSetupHTML = `<!doctype html>
<html lang="id">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Setup Wi-Fi & Cloud — Clova ON+</title>
<style>
*{box-sizing:border-box;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif}
body{margin:0;background:#0f172a;color:#e2e8f0;padding:16px}
.wrap{max-width:460px;margin:0 auto}
.card{background:#1e293b;border:1px solid #334155;border-radius:14px;padding:16px;margin-bottom:14px}
h1{font-size:19px;margin:0 0 4px;color:#fff}
h2{font-size:14px;margin:0 0 10px;color:#38bdf8;text-transform:uppercase;letter-spacing:.04em}
.sub{font-size:12px;color:#94a3b8;margin:0 0 14px}
label{display:block;font-size:12px;color:#cbd5e1;margin:10px 0 4px}
input{width:100%;padding:10px 12px;border-radius:9px;border:1px solid #475569;background:#0f172a;color:#fff;font-size:14px}
input:focus{outline:none;border-color:#38bdf8}
input[readonly]{color:#94a3b8;background:#0b1220}
.btn{width:100%;padding:12px;border:0;border-radius:10px;font-weight:600;font-size:14px;cursor:pointer;margin-top:12px}
.btn-primary{background:#2563eb;color:#fff}
.btn-scan{background:#334155;color:#e2e8f0;margin-top:0;padding:9px 12px;font-size:13px}
.net-list{margin-top:10px;max-height:190px;overflow:auto;display:flex;flex-direction:column;gap:6px}
.net-item{display:flex;justify-content:space-between;align-items:center;padding:9px 11px;border-radius:8px;background:#0f172a;border:1px solid #334155;cursor:pointer;font-size:13px}
.net-item:hover{border-color:#38bdf8}
.badge{font-size:11px;padding:2px 7px;border-radius:999px;background:#1d4ed8;color:#dbeafe}
.msg{padding:10px 12px;border-radius:9px;font-size:13px;margin-top:10px;display:none}
.msg.ok{display:block;background:#064e3b;color:#a7f3d0;border:1px solid #059669}
.msg.err{display:block;background:#7f1d1d;color:#fecaca;border:1px solid #dc2626}
.hint{font-size:11px;color:#94a3b8;margin-top:4px;line-height:1.4}
.row{display:flex;gap:8px;align-items:center}
.pass-wrap{position:relative;display:flex;align-items:center}
.pass-wrap input{padding-right:42px}
.pass-wrap input.err-input{border-color:#ef4444;box-shadow:0 0 0 2px rgba(239,68,68,.25)}
.eye-btn{position:absolute;right:8px;background:transparent;border:0;color:#94a3b8;cursor:pointer;padding:4px;display:flex;align-items:center;justify-content:center}
.eye-btn:hover{color:#e2e8f0}
.btn-primary{display:flex;align-items:center;justify-content:center;gap:9px;background:#2563eb;color:#fff}
.btn-primary:disabled{opacity:.75;cursor:not-allowed}
.spinner{width:16px;height:16px;border:2.5px solid rgba(255,255,255,.35);border-top-color:#fff;border-radius:50%;animation:spin .75s linear infinite;display:inline-block}
.spinner-sm{width:13px;height:13px;border:2px solid rgba(56,189,248,.3);border-top-color:#38bdf8;border-radius:50%;animation:spin .75s linear infinite;display:inline-block;vertical-align:-2px;margin-right:7px}
@keyframes spin{to{transform:rotate(360deg)}}
.msg.loading{display:block;background:#0c4a6e;color:#e0f2fe;border:1px solid #0284c7}
</style>
</head>
<body>
<div class="wrap">
  <div class="card">
    <h1>Clova ON+ Setup (Offline)</h1>
    <p class="sub">Portal ini hanya tampil saat offline. Setelah konek Wi-Fi, semua kontrol pindah ke <b>xiaozhiscig.biz.id/clova</b>.</p>
    <h2>1. Pengaturan Wi-Fi</h2>
    <button type="button" class="btn btn-scan" id="btnScan" onclick="scanWifi()">Scan Wi-Fi Sekitar</button>
    <div id="netList" class="net-list"></div>
    <label for="ssid">Nama Wi-Fi (SSID)</label>
    <input id="ssid" placeholder="Pilih dari hasil scan atau ketik SSID">
    <label for="pass">Password Wi-Fi</label>
    <div class="pass-wrap">
      <input id="pass" type="password" placeholder="Kosongkan jika Wi-Fi terbuka">
      <button type="button" class="eye-btn" id="btnEye" onclick="togglePass()" aria-label="Tampilkan atau sembunyikan password" title="Lihat password">
        <svg id="eyeIcon" width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M1 12s4-8 11-8 11 8 11 8-4 8-11 8-11-8-11-8z"/><circle cx="12" cy="12" r="3"/></svg>
      </button>
    </div>
  </div>

  <div class="card">
    <h2>2. Link API MQTT (1 Baris)</h2>
    <label for="mqttUrl">Tempel Link MQTT dari xiaozhiscig.biz.id</label>
    <input id="mqttUrl" placeholder="wss://xiaozhiscig.biz.id/ws/device/clova?token=clv_live_...">
    <div class="hint" id="mqttHint">Buka <b>xiaozhiscig.biz.id &rarr; Device &rarr; Clova ON+ &rarr; Generate MQTT</b> lalu tempel link 1 baris di sini.</div>
  </div>

  <div class="card">
    <h2>3. Konfigurasi Cloud & Perangkat</h2>
    <label for="cloudUrl">Cloud Dashboard & MQTT (Xiaozhi SCIG)</label>
    <input id="cloudUrl" value="https://xiaozhiscig.biz.id">
    <label for="deviceId">Device ID / MAC</label>
    <input id="deviceId" readonly value="Memuat...">
    <label for="otaUrl">OTA URL (Tenclass / Xiaozhi Voice)</label>
    <input id="otaUrl" value="https://api.tenclass.net/xiaozhi/ota/">
  </div>

  <button type="button" class="btn btn-primary" id="btnSave" onclick="saveAll()">Simpan & Hubungkan Wi-Fi</button>
  <div id="msgBox" class="msg"></div>
</div>
<script>
function togglePass(){
  const inp=document.getElementById('pass');
  const icon=document.getElementById('eyeIcon');
  if(inp.type==='password'){
    inp.type='text';
    icon.innerHTML='<path d="M17.94 17.94A10.07 10.07 0 0 1 12 20c-7 0-11-8-11-8a18.45 18.45 0 0 1 5.06-5.94"/><path d="M9.9 4.24A9.12 9.12 0 0 1 12 4c7 0 11 8 11 8a18.5 18.5 0 0 1-2.16 3.19"/><line x1="1" y1="1" x2="23" y2="23"/>';
  }else{
    inp.type='password';
    icon.innerHTML='<path d="M1 12s4-8 11-8 11 8 11 8-4 8-11 8-11-8-11-8z"/><circle cx="12" cy="12" r="3"/>';
  }
}
async function loadStatus(){
  try{
    const r=await fetch('/api/status');
    const d=await r.json();
    if(d.cloud_server_url) document.getElementById('cloudUrl').value=d.cloud_server_url;
    if(d.ota_url) document.getElementById('otaUrl').value=d.ota_url;
    document.getElementById('deviceId').value=(d.device_id||d.mac||'-')+(d.mac && d.device_id && d.mac!==d.device_id ? ' ('+d.mac+')' : '');
    if(d.mqtt_configured){
      document.getElementById('mqttHint').innerHTML='Status: <b style="color:#4ade80">Link MQTT sudah tersimpan</b> ('+(d.mqtt_preview||'')+'). Kosongkan jika tidak ingin mengganti.';
    }
    const msg=document.getElementById('msgBox');
    const passInp=document.getElementById('pass');
    passInp.classList.remove('err-input');
    if(d.last_wifi_error){
      msg.className='msg err';
      msg.textContent=d.last_wifi_error;
      passInp.classList.add('err-input');
      passInp.focus();
    }else if(d.connect_state==='connecting' && d.connect_message){
      msg.className='msg loading';
      msg.innerHTML='<span class="spinner-sm"></span>'+d.connect_message;
    }else if(d.connect_state==='connected' && d.connect_message){
      msg.className='msg ok';
      msg.textContent=d.connect_message;
    }
  }catch(e){}
}
async function scanWifi(){
  const btn=document.getElementById('btnScan');
  const box=document.getElementById('netList');
  btn.disabled=true; btn.textContent='Memindai Wi-Fi...';
  box.innerHTML='';
  try{
    const r=await fetch('/api/scan');
    const d=await r.json();
    const nets=d.networks||[];
    if(!nets.length){
      box.innerHTML='<div class="hint">Tidak ada Wi-Fi terdeteksi. Kamu tetap bisa mengetik SSID secara manual di bawah.</div>';
    }else{
      nets.forEach(n=>{
        const el=document.createElement('div');
        el.className='net-item';
        el.innerHTML='<span>'+n.ssid.replace(/</g,'&lt;')+(n.secure?' &#128274;':'')+'</span><span class="badge">'+n.rssi+' dBm</span>';
        el.onclick=()=>{ document.getElementById('ssid').value=n.ssid; document.getElementById('pass').focus(); };
        box.appendChild(el);
      });
    }
  }catch(e){
    box.innerHTML='<div class="hint">Gagal scan Wi-Fi. Silakan ketik SSID manual.</div>';
  }finally{
    btn.disabled=false; btn.textContent='Scan Wi-Fi Sekitar';
  }
}
async function saveAll(){
  const btn=document.getElementById('btnSave');
  const msg=document.getElementById('msgBox');
  const passInp=document.getElementById('pass');
  passInp.classList.remove('err-input');
  const ssidVal=document.getElementById('ssid').value.trim();
  const payload={
    ssid:ssidVal,
    password:passInp.value,
    mqtt_url:document.getElementById('mqttUrl').value.trim(),
    cloud_server_url:document.getElementById('cloudUrl').value.trim(),
    ota_url:document.getElementById('otaUrl').value.trim()
  };
  btn.disabled=true;
  btn.innerHTML='<span class="spinner"></span>Menyambung &amp; Cek Internet...';
  msg.className='msg loading';
  msg.innerHTML='<span class="spinner-sm"></span>Menyimpan konfigurasi &amp; menghubungkan ke Wi-Fi <b>'+(ssidVal||'').replace(/</g,'&lt;')+'</b>...';

  try{
    const r=await fetch('/api/save',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(payload)});
    const d=await r.json();
    if(!r.ok || !d.ok){
      msg.className='msg err';
      msg.textContent=d.error||'Gagal menyimpan konfigurasi. Silakan periksa kembali.';
      btn.disabled=false;
      btn.textContent='Simpan & Hubungkan Wi-Fi';
      return;
    }

    // Keep loading animation active while verifying Wi-Fi + internet
    let tries=0;
    let lostHotspot=false;
    const resetBtn=()=>{ btn.disabled=false; btn.textContent='Simpan & Hubungkan Wi-Fi'; };
    const timer=setInterval(async ()=>{
      tries++;
      if(tries>24){
        clearInterval(timer);
        if(lostHotspot){
          msg.className='msg ok';
          msg.innerHTML='&#10003; Portal setup sudah ditutup — periksa lampu Clova (<b>hijau</b> &amp; suara <i>"Wi-Fi connected"</i> berarti berhasil tersambung ke internet).';
        }else{
          msg.className='msg err';
          msg.textContent='Koneksi timeout. Silakan periksa password Wi-Fi dan coba lagi.';
        }
        resetBtn();
        return;
      }
      try{
        const sr=await fetch('/api/status',{cache:'no-store'});
        const sd=await sr.json();
        if(sd.connect_state==='connected'){
          clearInterval(timer);
          msg.className='msg ok';
          msg.innerHTML='&#10003; '+(sd.connect_message||'Berhasil tersambung ke Wi-Fi &amp; internet!')+' Portal sedang ditutup...';
          btn.innerHTML='&#10003; Tersimpan &amp; Terhubung';
          return;
        }
        if(sd.last_wifi_error || sd.connect_state==='error'){
          clearInterval(timer);
          msg.className='msg err';
          msg.textContent=sd.last_wifi_error||sd.connect_message||'Password Wi-Fi salah! Silakan ulangi masukkan password.';
          passInp.value='';
          passInp.classList.add('err-input');
          passInp.focus();
          resetBtn();
          return;
        }
        if(sd.connect_message){
          msg.className='msg loading';
          msg.innerHTML='<span class="spinner-sm"></span>'+sd.connect_message;
        }
      }catch(err){
        lostHotspot=true;
        msg.className='msg loading';
        msg.innerHTML='<span class="spinner-sm"></span>Menguji koneksi Wi-Fi &amp; internet di Clova... (Jika berhasil, lampu berubah <b>hijau</b> &amp; portal otomatis keluar; jika gagal, hotspot akan menyala lagi untuk menampilkan error.)';
      }
    },1500);
  }catch(e){
    msg.className='msg err';
    msg.textContent='Gagal mengirim konfigurasi. Pastikan HP masih terhubung ke hotspot Clova-Xiaozhi-Setup.';
    btn.disabled=false;
    btn.textContent='Simpan & Hubungkan Wi-Fi';
  }
}
loadStatus();
scanWifi();
</script>
</body>
</html>`
