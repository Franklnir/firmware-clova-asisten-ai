package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestTripleClickDetector(t *testing.T) {
	det := NewTripleClickDetector()
	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	// 1. Unrelated buttons (volume up/down/mute) must never trigger
	for i := 0; i < 5; i++ {
		if det.RecordEvent(evKey, 109, 1, base.Add(time.Duration(i)*200*time.Millisecond)) {
			t.Fatal("volume up should not trigger reset")
		}
	}

	// 2. Key release (value=0) must not count
	if det.RecordEvent(evKey, keyTalkClova, 0, base.Add(1*time.Second)) {
		t.Fatal("key release should not trigger")
	}

	// 3. Three slow clicks (>1.8s apart) must NOT trigger
	t0 := base.Add(5 * time.Second)
	if det.RecordEvent(evKey, keyTalkClova, 1, t0) {
		t.Fatal("click 1 should not trigger")
	}
	if det.RecordEvent(evKey, keyTalkClova, 1, t0.Add(1200*time.Millisecond)) {
		t.Fatal("click 2 should not trigger")
	}
	if det.RecordEvent(evKey, keyTalkClova, 1, t0.Add(2500*time.Millisecond)) {
		t.Fatal("slow click 3 outside 1.8s window should not trigger")
	}

	// 4. Three rapid clicks on Clova Talk button (code 114) within 1.8s MUST trigger
	t1 := base.Add(20 * time.Second)
	if det.RecordEvent(evKey, keyTalkClova, 1, t1) {
		t.Fatal("rapid click 1 should not trigger")
	}
	// Bounce within 80ms should be ignored
	if det.RecordEvent(evKey, keyTalkClova, 1, t1.Add(30*time.Millisecond)) {
		t.Fatal("bounce should be ignored")
	}
	if det.RecordEvent(evKey, keyTalkClova, 1, t1.Add(350*time.Millisecond)) {
		t.Fatal("rapid click 2 should not trigger")
	}
	if !det.RecordEvent(evKey, keyTalkClova, 1, t1.Add(750*time.Millisecond)) {
		t.Fatal("rapid click 3 within 1.8s MUST trigger Wi-Fi reset")
	}

	// 5. Cooldown prevents duplicate triggers immediately after
	if det.RecordEvent(evKey, keyPowerLinux, 1, t1.Add(1*time.Second)) {
		t.Fatal("cooldown should block immediate re-trigger")
	}
}

func TestParseOneLineMQTTURLAndConfigFallback(t *testing.T) {
	valid := "wss://xiaozhiscig.biz.id/mqtt?token=clv_live_1234567890abcdef1234567890"
	cfg, err := ParseOneLineMQTTURL(valid)
	if err != nil {
		t.Fatalf("expected valid mqtt url, got err: %v", err)
	}
	if cfg.BrokerURL != "wss://xiaozhiscig.biz.id/ws/device/clova" || cfg.Token != "clv_live_1234567890abcdef1234567890" {
		t.Fatalf("unexpected parsed cfg: %+v", cfg)
	}

	// Reject plain http or invalid token prefix
	if _, err := ParseOneLineMQTTURL("http://xiaozhiscig.biz.id/mqtt?token=clv_live_1234567890abcdef"); err == nil {
		t.Fatal("expected error for http scheme")
	}
	if _, err := ParseOneLineMQTTURL("wss://xiaozhiscig.biz.id/mqtt?token=short"); err == nil {
		t.Fatal("expected error for invalid token")
	}

	// Load from config.json cloud_token fallback (portal 192.168.4.1 compatibility)
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.json")
	_ = os.WriteFile(cfgFile, []byte(`{"cloud_token":"`+valid+`"}`), 0o644)
	loaded := LoadOneLineMQTTConfig(filepath.Join(dir, "missing"), cfgFile)
	if loaded == nil || loaded.Token != cfg.Token {
		t.Fatalf("expected fallback load from config.json, got %+v", loaded)
	}
}

func TestValidateOTARequest(t *testing.T) {
	goodSHA := "1dfce008ed29eec0353f90b1f346503219a45ab1205613e9dbd332ebb8602671"
	path, sha, err := ValidateOTARequest("clova-xiaozhi-rs", "https://xiaozhiscig.biz.id/fw/clova.bin", goodSHA)
	if err != nil || path != "/usr/local/bin/clova-xiaozhi-rs" || sha != goodSHA {
		t.Fatalf("expected valid OTA, got path=%s sha=%s err=%v", path, sha, err)
	}
	if _, _, err := ValidateOTARequest("clova-xiaozhi-rs", "http://evil.local/bin", goodSHA); err == nil {
		t.Fatal("expected error for non-https OTA")
	}
	if _, _, err := ValidateOTARequest("unknown-bin", "https://xiaozhiscig.biz.id/fw/x", goodSHA); err == nil {
		t.Fatal("expected error for unsupported component")
	}
	if _, _, err := ValidateOTARequest("clova-agent", "https://xiaozhiscig.biz.id/fw/a", "not-a-sha"); err == nil {
		t.Fatal("expected error for invalid sha256")
	}
}

func TestWSSSessionTelemetryAndCommands(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	gotToken := ""
	gotReqID := ""
	receivedTelemetry := make(chan map[string]any, 4)
	receivedAcks := make(chan map[string]any, 8)
	receivedLogs := make(chan map[string]any, 8)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.URL.Query().Get("token")
		gotReqID = r.Header.Get("X-Request-ID")
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// 1. Read initial telemetry
		var first map[string]any
		if err := conn.ReadJSON(&first); err != nil {
			return
		}
		receivedTelemetry <- first

		// 2. Dispatch set_volume, set_eq, req_log, and invalid action
		_ = conn.WriteJSON(map[string]any{"type": "clova_cmd", "action": "set_volume", "volume": 65, "request_id": "req-vol-1"})
		_ = conn.WriteJSON(map[string]any{"type": "clova_cmd", "action": "set_eq", "eq": []int{2, 1, 0, -1, 3}, "request_id": "req-eq-1"})
		_ = conn.WriteJSON(map[string]any{"type": "clova_cmd", "action": "req_log", "lines": 2, "request_id": "req-log-1"})
		_ = conn.WriteJSON(map[string]any{"type": "clova_cmd", "action": "drop_db", "request_id": "req-bad-1"})

		for {
			var frame map[string]any
			if err := conn.ReadJSON(&frame); err != nil {
				return
			}
			switch frame["type"] {
			case "ack":
				receivedAcks <- frame
			case "log":
				receivedLogs <- frame
			case "telemetry":
				receivedTelemetry <- frame
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/mqtt?token=clv_live_abcdef1234567890abcdef"
	cfg, err := ParseOneLineMQTTURL(wsURL)
	if err != nil {
		t.Fatalf("parse wsURL: %v", err)
	}

	var appliedVol int
	var savedEQ []int
	hooks := commandHooks{
		setVolume: func(vol int) error { appliedVol = vol; return nil },
		saveEQ:    func(eq []int) error { savedEQ = append([]int(nil), eq...); return nil },
		readLogs:  func(lines int) []string { return []string{"line-1", "line-2"} },
		resetWifi: func(reason, reqID string) {},
		runOTA:    func(component, downloadURL, sha256, reqID string) error { return nil },
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		_ = runWSSSession(ctx, cfg, "wlan0", hooks, 10*time.Second)
	}()

	select {
	case tel := <-receivedTelemetry:
		if tel["type"] != "telemetry" {
			t.Fatalf("expected telemetry frame, got %+v", tel)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial telemetry")
	}

	acks := map[string]string{}
	deadline := time.After(3 * time.Second)
	for len(acks) < 4 {
		select {
		case a := <-receivedAcks:
			rid, _ := a["request_id"].(string)
			st, _ := a["status"].(string)
			acks[rid] = st
		case <-deadline:
			t.Fatalf("timed out waiting for 4 acks, got %+v", acks)
		}
	}

	if gotToken != "clv_live_abcdef1234567890abcdef" {
		t.Fatalf("unexpected token: %s", gotToken)
	}
	if !strings.HasPrefix(gotReqID, "req-clv-") {
		t.Fatalf("expected req-clv- X-Request-ID header, got %q", gotReqID)
	}
	if appliedVol != 65 {
		t.Fatalf("expected volume 65, got %d", appliedVol)
	}
	if len(savedEQ) != 5 || savedEQ[4] != 3 {
		t.Fatalf("unexpected saved EQ: %+v", savedEQ)
	}
	if acks["req-vol-1"] != "ok" || acks["req-eq-1"] != "ok" || acks["req-log-1"] != "ok" || acks["req-bad-1"] != "error" {
		t.Fatalf("unexpected ack statuses: %+v", acks)
	}
	if len(receivedLogs) < 2 {
		t.Fatalf("expected at least 2 log frames, got %d", len(receivedLogs))
	}
	cancel()
}

func TestOfflinePortalScanParsersAndSaveConfig(t *testing.T) {
	iwRaw := `BSS aa:bb:cc:dd:ee:01(on wlan0)
	signal: -52.00 dBm
	SSID: RumahIrsyad
	RSN:	 * Version: 1
BSS aa:bb:cc:dd:ee:02(on wlan0)
	signal: -75.00 dBm
	SSID: CafeGratis
`
	nets := parseIwScanOutput(iwRaw)
	if len(nets) != 2 || nets[0].SSID != "RumahIrsyad" || !nets[0].Secure || nets[0].RSSI != -52 {
		t.Fatalf("unexpected iw scan parse: %+v", nets)
	}
	if nets[1].SSID != "CafeGratis" || nets[1].Secure {
		t.Fatalf("unexpected open network parse: %+v", nets[1])
	}

	// Mute button 3x click must also trigger Wi-Fi reset
	det := NewTripleClickDetector()
	base := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	if det.RecordEvent(evKey, keyMuteClova, 1, base) {
		t.Fatal("click 1 mute should not trigger")
	}
	if det.RecordEvent(evKey, keyMuteClova, 1, base.Add(300*time.Millisecond)) {
		t.Fatal("click 2 mute should not trigger")
	}
	if !det.RecordEvent(evKey, keyMuteClova, 1, base.Add(650*time.Millisecond)) {
		t.Fatal("click 3 mute within 1.8s MUST trigger Wi-Fi reset")
	}

	// Save Wi-Fi + 1-line MQTT + Cloud/OTA config cleanly
	dir := t.TempDir()
	wpaFile := filepath.Join(dir, "wpa_clova.conf")
	cfgFile := filepath.Join(dir, "config.json")
	mqttFile := filepath.Join(dir, "mqtt_url")
	validMQTT := "wss://xiaozhiscig.biz.id/ws/device/clova?token=clv_live_abcdef1234567890abcdef"
	if err := savePortalConfig(wpaFile, cfgFile, mqttFile, "RumahIrsyad", "rahasia123", validMQTT, "https://xiaozhiscig.biz.id", "https://api.tenclass.net/xiaozhi/ota/"); err != nil {
		t.Fatalf("savePortalConfig failed: %v", err)
	}
	wpaBytes, _ := os.ReadFile(wpaFile)
	if !strings.Contains(string(wpaBytes), `ssid="RumahIrsyad"`) || !strings.Contains(string(wpaBytes), `psk="rahasia123"`) {
		t.Fatalf("unexpected wpa conf: %s", string(wpaBytes))
	}
	loaded := LoadOneLineMQTTConfig(mqttFile, cfgFile)
	if loaded == nil || loaded.Token != "clv_live_abcdef1234567890abcdef" {
		t.Fatalf("expected saved mqtt url to load, got %+v", loaded)
	}

	// Sanitized phone copy/paste with quotes & whitespace
	dirty := "  \"wss://xiaozhiscig.biz.id/ws/device/clova?token=clv_live_abcdef1234567890abcdef\"\n"
	if parsed, err := ParseOneLineMQTTURL(dirty); err != nil || parsed.Token != "clv_live_abcdef1234567890abcdef" {
		t.Fatalf("expected dirty mqtt url to sanitize cleanly, got %+v err=%v", parsed, err)
	}

	// Captive portal probes must trigger setup page cleanly
	h := newOfflinePortalHandler("wlan0")
	reqIOS := httptest.NewRequest(http.MethodGet, "/hotspot-detect.html", nil)
	recIOS := httptest.NewRecorder()
	h.ServeHTTP(recIOS, reqIOS)
	if recIOS.Code != http.StatusOK || !strings.Contains(recIOS.Body.String(), "Clova ON+ Setup") {
		t.Fatalf("expected 200 HTML setup page for /hotspot-detect.html, got %d", recIOS.Code)
	}
	reqAndroid := httptest.NewRequest(http.MethodGet, "/generate_204", nil)
	recAndroid := httptest.NewRecorder()
	h.ServeHTTP(recAndroid, reqAndroid)
	if recAndroid.Code != http.StatusFound || recAndroid.Header().Get("Location") != "http://192.168.4.1/" {
		t.Fatalf("expected 302 redirect for /generate_204, got %d loc=%q", recAndroid.Code, recAndroid.Header().Get("Location"))
	}
}

func TestPatchS99IdleTimeout(t *testing.T) {
	orig := `    env GOGC=50 IDLE_STANDBY_TIMEOUT=30 WAKE_WAIT_MS=8000 SILENCE_STOP_MS=1200 MIC_GAIN=2.5 \
      "$CLIENT_BIN" -iface wlan0 >> "$LOGFILE" 2>&1`
	updated, changed := patchS99IdleTimeout(orig, 180)
	if !changed {
		t.Fatalf("expected changed=true for IDLE_STANDBY_TIMEOUT=30")
	}
	if !strings.Contains(updated, "IDLE_STANDBY_TIMEOUT=180") {
		t.Fatalf("expected IDLE_STANDBY_TIMEOUT=180 in updated script, got: %s", updated)
	}
	// Idempotent on second run
	again, changedAgain := patchS99IdleTimeout(updated, 180)
	if changedAgain || again != updated {
		t.Fatalf("expected idempotent second patch, got changed=%v", changedAgain)
	}
	// Preserve higher custom timeout
	higher := `env IDLE_STANDBY_TIMEOUT=300 "$CLIENT_BIN" -iface wlan0`
	kept, changedHigher := patchS99IdleTimeout(higher, 180)
	if changedHigher || kept != higher {
		t.Fatalf("expected higher timeout 300 to be preserved, got changed=%v %s", changedHigher, kept)
	}
}
