package main

import (
	"encoding/binary"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

const (
	evKey           = 1
	keyVolDownClova = 107 // /adc_keys/button-voldown in clova-128m-final.dtb
	keyVolUpClova   = 109 // /adc_keys/button-volup in clova-128m-final.dtb
	keyMuteClova    = 112 // /adc_keys/button-mute in clova-128m-final.dtb
	keyTalkClova    = 114 // /adc_keys/button-talk (tengah/pause) in clova-128m-final.dtb
	keyPowerLinux   = 116 // standard Linux KEY_POWER
	tripleClickNeed = 3
	tripleWindow    = 1800 * time.Millisecond
	debounceWindow  = 80 * time.Millisecond
	cooldownWindow  = 8 * time.Second
	powerHoldDelay  = 3 * time.Second
)

// inputEvent64 matches Linux struct input_event on 64-bit arm64 (24 bytes).
type inputEvent64 struct {
	Sec   int64
	Usec  int64
	Type  uint16
	Code  uint16
	Value int32
}

// TripleClickDetector detects 3 rapid presses of Talk (114), Mute (112), or Power (116) within tripleWindow.
type TripleClickDetector struct {
	mu           sync.Mutex
	presses      []time.Time
	lastPress    time.Time
	lastTrigger  time.Time
	window       time.Duration
	debounce     time.Duration
	cooldown     time.Duration
	allowedCodes map[uint16]bool
}

func NewTripleClickDetector() *TripleClickDetector {
	return &TripleClickDetector{
		window:   tripleWindow,
		debounce: debounceWindow,
		cooldown: cooldownWindow,
		allowedCodes: map[uint16]bool{
			keyTalkClova:  true,
			keyMuteClova:  true,
			keyPowerLinux: true,
		},
	}
}

// RecordEvent processes a single EV_KEY event and returns true when 3 rapid presses are detected.
func (d *TripleClickDetector) RecordEvent(evType, code uint16, value int32, now time.Time) bool {
	if evType != evKey || value != 1 {
		return false
	}
	if !d.allowedCodes[code] {
		return false
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if !d.lastTrigger.IsZero() && now.Sub(d.lastTrigger) < d.cooldown {
		return false
	}
	if !d.lastPress.IsZero() && now.Sub(d.lastPress) < d.debounce {
		return false
	}
	d.lastPress = now

	cutoff := now.Add(-d.window)
	kept := d.presses[:0]
	for _, ts := range d.presses {
		if !ts.Before(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	d.presses = kept

	if len(d.presses) >= tripleClickNeed {
		d.presses = nil
		d.lastTrigger = now
		return true
	}
	return false
}

var (
	btnActionMu       sync.Mutex
	micMuted          bool
	telemetryNotifyCh = make(chan struct{}, 1)
)

func notifyTelemetryNow() {
	select {
	case telemetryNotifyCh <- struct{}{}:
	default:
	}
}

func stepSystemVolume(delta int) {
	// When clova-xiaozhi-rs is running, it handles Vol+/Vol- natively; don't fight it — just push live telemetry right away.
	if isRustClientAlive() {
		go func() {
			time.Sleep(150 * time.Millisecond)
			notifyTelemetryNow()
		}()
		return
	}
	btnActionMu.Lock()
	defer btnActionMu.Unlock()
	cur := readVolumePercent()
	next := cur + delta
	if next < 0 {
		next = 0
	}
	if next > 100 {
		next = 100
	}
	if err := applySystemVolume(next); err != nil {
		log.Printf("[BTN] Volume %+d%% failed: %v", delta, err)
	} else {
		log.Printf("[BTN] Volume adjusted %d%% -> %d%% (offline mode)", cur, next)
		notifyTelemetryNow()
	}
}

func toggleSystemMute(ifaceName string) {
	// When clova-xiaozhi-rs is running, it handles hardware mute natively; push live state right after.
	if isRustClientAlive() {
		go func() {
			time.Sleep(150 * time.Millisecond)
			notifyTelemetryNow()
		}()
		return
	}
	btnActionMu.Lock()
	micMuted = !micMuted
	muted := micMuted
	btnActionMu.Unlock()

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
	if isOfflineOrHotspot(ifaceName) {
		go func() {
			time.Sleep(600 * time.Millisecond)
			_ = exec.Command("/usr/local/bin/clova-led", "magenta").Run()
		}()
	}
	log.Printf("[BTN] Mute toggled -> %s", state)
	notifyTelemetryNow()
}

func safePowerOff() {
	log.Printf("[BTN] Power button held >= %v -> shutting down safely", powerHoldDelay)
	_ = exec.Command("/usr/local/bin/clova-led", "red").Run()
	time.Sleep(400 * time.Millisecond)
	_ = exec.Command("poweroff").Run()
}

// StartButtonWatcher monitors all /dev/input/event* devices in every mode (offline, setup portal, online).
func StartButtonWatcher(ifaceName string, onTripleClick func(code uint16)) {
	detector := NewTripleClickDetector()
	var watchedMu sync.Mutex
	watched := make(map[string]bool)

	watchOne := func(devPath string) {
		defer func() {
			watchedMu.Lock()
			delete(watched, devPath)
			watchedMu.Unlock()
		}()

		f, err := os.Open(devPath)
		if err != nil {
			return
		}
		defer f.Close()
		log.Printf("[BTN] Watching %s (Vol+=%d Vol-=%d Mute=%d Talk=%d Power=%d; active in ALL modes)",
			devPath, keyVolUpClova, keyVolDownClova, keyMuteClova, keyTalkClova, keyPowerLinux)

		var powerTimer *time.Timer
		var powerMu sync.Mutex

		var buf [24]byte
		for {
			if _, err := io.ReadFull(f, buf[:]); err != nil {
				return
			}
			ev := inputEvent64{
				Sec:   int64(binary.LittleEndian.Uint64(buf[0:8])),
				Usec:  int64(binary.LittleEndian.Uint64(buf[8:16])),
				Type:  binary.LittleEndian.Uint16(buf[16:18]),
				Code:  binary.LittleEndian.Uint16(buf[18:20]),
				Value: int32(binary.LittleEndian.Uint32(buf[20:24])),
			}
			if ev.Type != evKey {
				continue
			}

			// Handle Power button long-press (>= 3s) release cancellation
			if ev.Code == keyPowerLinux {
				powerMu.Lock()
				if ev.Value == 1 {
					if powerTimer != nil {
						powerTimer.Stop()
					}
					powerTimer = time.AfterFunc(powerHoldDelay, safePowerOff)
				} else if ev.Value == 0 {
					if powerTimer != nil {
						powerTimer.Stop()
						powerTimer = nil
					}
				}
				powerMu.Unlock()
			}

			// Allow press (1) and hold-repeat (2) for Vol+ / Vol- in ANY mode
			if ev.Value == 1 || ev.Value == 2 {
				if ev.Code == keyVolUpClova {
					go stepSystemVolume(+5)
					continue
				}
				if ev.Code == keyVolDownClova {
					go stepSystemVolume(-5)
					continue
				}
			}

			if ev.Value != 1 {
				continue
			}
			log.Printf("[BTN] event dev=%s code=%d val=%d", devPath, ev.Code, ev.Value)

			// 3x rapid press on Talk (114), Mute (112), or Power (116) triggers Wi-Fi reset
			if detector.RecordEvent(ev.Type, ev.Code, ev.Value, time.Now()) {
				log.Printf("[BTN] 3x quick press detected on %s (code=%d) -> triggering Wi-Fi reset!", devPath, ev.Code)
				go onTripleClick(ev.Code)
				continue
			}

			if ev.Code == keyMuteClova {
				go toggleSystemMute(ifaceName)
			}
		}
	}

	go func() {
		for {
			matches, _ := filepath.Glob("/dev/input/event*")
			for _, m := range matches {
				watchedMu.Lock()
				already := watched[m]
				if !already {
					watched[m] = true
				}
				watchedMu.Unlock()
				if !already {
					go watchOne(m)
				}
			}
			time.Sleep(5 * time.Second)
		}
	}()
}
