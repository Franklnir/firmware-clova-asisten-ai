package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mp3 "github.com/hajimehoshi/go-mp3"
)

const defaultAudioModeFile = "/etc/xiaozhi/audio_mode"

//go:embed xiaozhi-song-finished.mp3
var songFinishedMP3 []byte

// ClovaAudioPlayer streams YouTube audio either:
//   - "server" (default): via the configured server's /api/audio/stream/{video_id}?fmt=mp3 (pure-Go MP3 decode)
//   - "clova"  (direct):  resolves YouTube WebM/Opus directly from Clova's home Wi-Fi via InnerTube + pure-Go Opus decode,
//                         with automatic seamless fallback to "server" if YouTube rejects direct playback.
// Outputs cleanly to ALSA plughw:0,0 while cooperating with clova-xiaozhi-rs TTS playback.
type ClovaAudioPlayer struct {
	mu       sync.Mutex
	cancel   context.CancelFunc
	seq      uint64
	state    string // "idle", "playing", "paused"
	title    string
	videoID  string
	mode     string // "server" or "clova"
	paused   atomic.Bool
	ducked   atomic.Bool
	speaking atomic.Bool
	volPct   atomic.Int32
	muted    atomic.Bool
	onStatus func(status, videoID, title, detail string)
}

var globalAudioPlayer = newClovaAudioPlayer()

func newClovaAudioPlayer() *ClovaAudioPlayer {
	p := &ClovaAudioPlayer{
		state: "idle",
		mode:  readSavedAudioMode(),
	}
	p.volPct.Store(70)
	return p
}

func readSavedAudioMode() string {
	raw, err := os.ReadFile(defaultAudioModeFile)
	if err != nil {
		return "server"
	}
	m := strings.ToLower(strings.TrimSpace(string(raw)))
	if m == "clova" {
		return "clova"
	}
	return "server"
}

func (p *ClovaAudioPlayer) GetMode() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mode == "clova" {
		return "clova"
	}
	return "server"
}

func (p *ClovaAudioPlayer) SetMode(mode string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m != "server" && m != "clova" {
		return "", fmt.Errorf("audio_mode harus 'server' atau 'clova'")
	}
	p.mu.Lock()
	if (p.state == "playing" || p.state == "paused") && p.mode != m {
		p.mu.Unlock()
		return "", fmt.Errorf("Harap stop lagu terlebih dahulu sebelum mengubah mode pemutaran")
	}
	p.mode = m
	p.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(defaultAudioModeFile), 0o755); err == nil {
		_ = os.WriteFile(defaultAudioModeFile, []byte(m+"\n"), 0o644)
	}
	notifyTelemetryNow()
	return m, nil
}

func (p *ClovaAudioPlayer) SetStatusCallback(cb func(status, videoID, title, detail string)) {
	p.mu.Lock()
	p.onStatus = cb
	p.mu.Unlock()
}

func (p *ClovaAudioPlayer) SetLiveAudioState(vol int, muted bool, ducked bool, speaking bool) {
	if vol >= 0 && vol <= 100 {
		p.volPct.Store(int32(vol))
	}
	p.muted.Store(muted)
	p.ducked.Store(ducked)
	p.speaking.Store(speaking)
}

func (p *ClovaAudioPlayer) Snapshot() (state, title, videoID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state == "" {
		return "idle", "", ""
	}
	return p.state, p.title, p.videoID
}

func (p *ClovaAudioPlayer) emitStatus(status, videoID, title, detail string) {
	p.mu.Lock()
	cb := p.onStatus
	p.mu.Unlock()
	if cb != nil {
		cb(status, videoID, title, detail)
	}
	notifyTelemetryNow()
}

func (p *ClovaAudioPlayer) Stop() bool {
	p.mu.Lock()
	wasActive := p.state != "idle"
	cancel := p.cancel
	vid := p.videoID
	ttl := p.title
	p.cancel = nil
	p.state = "idle"
	p.title = ""
	p.videoID = ""
	p.paused.Store(false)
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if wasActive {
		p.emitStatus("stopped", vid, ttl, "pemutaran dihentikan")
	}
	return wasActive
}

func (p *ClovaAudioPlayer) Pause() bool {
	p.mu.Lock()
	if p.state != "playing" {
		p.mu.Unlock()
		return false
	}
	p.state = "paused"
	p.paused.Store(true)
	vid := p.videoID
	ttl := p.title
	p.mu.Unlock()
	p.emitStatus("paused", vid, ttl, "dijeda")
	return true
}

func (p *ClovaAudioPlayer) Resume() bool {
	p.mu.Lock()
	if p.state != "paused" {
		p.mu.Unlock()
		return false
	}
	p.state = "playing"
	p.paused.Store(false)
	vid := p.videoID
	ttl := p.title
	p.mu.Unlock()
	p.emitStatus("playing", vid, ttl, "dilanjutkan")
	return true
}

func (p *ClovaAudioPlayer) Play(streamURL, videoID, title string) error {
	return p.PlayWithMode(streamURL, videoID, title, "")
}

func (p *ClovaAudioPlayer) PlayWithMode(streamURL, videoID, title, requestedMode string) error {
	u := strings.TrimSpace(streamURL)
	mode := strings.ToLower(strings.TrimSpace(requestedMode))
	if mode != "clova" && mode != "server" {
		mode = p.GetMode()
	}
	if mode == "server" && !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return fmt.Errorf("invalid stream_url")
	}
	if mode == "clova" && strings.TrimSpace(videoID) == "" && u == "" {
		return fmt.Errorf("video_id atau stream_url diperlukan")
	}
	if title == "" {
		title = "YouTube " + videoID
	}

	// Ensure fmt=mp3 on server fallback URL so gateway-go streams MP3 for pure-Go decoding
	if u != "" && !strings.Contains(u, "fmt=") {
		if strings.Contains(u, "?") {
			u += "&fmt=mp3"
		} else {
			u += "?fmt=mp3"
		}
	}

	// Cancel any previous playback first
	p.mu.Lock()
	if p.cancel != nil {
		p.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.seq++
	mySeq := p.seq
	p.cancel = cancel
	p.state = "playing"
	p.title = title
	p.videoID = videoID
	p.paused.Store(false)
	p.mu.Unlock()

	modeLabel := "via Server"
	if mode == "clova" {
		modeLabel = "via Clova"
	}
	p.emitStatus("playing", videoID, title, fmt.Sprintf("memutar %s (%s)", title, modeLabel))
	go p.streamLoop(ctx, mySeq, u, videoID, title, mode)
	return nil
}

// isVoiceSpeakingLive checks both the cached atomic flag and clova-xiaozhi-rs :8080 live state
// because clova-xiaozhi-rs holds ALSA plughw:0,0 exclusively while speaking TTS.
func (p *ClovaAudioPlayer) isVoiceSpeakingLive() bool {
	if rst, err := fetchRustStatus(); err == nil && rst != nil {
		st := normalizeRustState(rst.State, rst.MicMuted, rst.BluetoothActive)
		sp := st == "speaking"
		p.speaking.Store(sp)
		return sp
	}
	return p.speaking.Load()
}

// waitForSpeakerFree waits until clova-xiaozhi-rs finishes TTS and releases ALSA plughw:0,0.
func (p *ClovaAudioPlayer) waitForSpeakerFree(ctx context.Context, maxWait time.Duration) bool {
	deadline := time.Now().Add(maxWait)
	waited := false
	for p.isVoiceSpeakingLive() {
		waited = true
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(150 * time.Millisecond):
		}
	}
	if waited {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(300 * time.Millisecond):
		}
	}
	return true
}

type aplaySink struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *bytes.Buffer
	dev    string
	done   chan error
}

func (s *aplaySink) close(kill bool) {
	if s == nil {
		return
	}
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	if kill && s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	if s.done != nil {
		select {
		case <-s.done:
		case <-time.After(1500 * time.Millisecond):
			if s.cmd != nil && s.cmd.Process != nil {
				_ = s.cmd.Process.Kill()
			}
		}
	}
}

func (s *aplaySink) errText() string {
	if s == nil || s.stderr == nil {
		return ""
	}
	msg := strings.TrimSpace(s.stderr.String())
	if len(msg) > 160 {
		msg = msg[:160]
	}
	return msg
}

// openAplaySink opens ALSA playback on Clova's real speaker DAC (plughw:0,0, same as clova-xiaozhi-rs).
// Never uses plughw:0,2 (microphone), plughw:0,1 (silent port), or default (mic hw:0,3).
func (p *ClovaAudioPlayer) openAplaySink(ctx context.Context, sampleRate, channels int) (*aplaySink, error) {
	if sampleRate <= 0 {
		sampleRate = 24000
	}
	if channels <= 0 || channels > 2 {
		channels = 2
	}
	devices := []string{"plughw:0,0", "plug:softvol"}
	probeBytes := make([]byte, (sampleRate/50)*channels*2) // ~20ms silence probe
	var lastErr string

	for attempt := 0; attempt < 15; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		p.waitForSpeakerFree(ctx, 12*time.Second)

		for _, dev := range devices {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var stderrBuf bytes.Buffer
			cmd := exec.CommandContext(ctx, "/usr/bin/aplay", "-q", "-D", dev, "-t", "raw", "-f", "S16_LE", "-r", strconv.Itoa(sampleRate), "-c", strconv.Itoa(channels))
			cmd.Stderr = &stderrBuf
			inPipe, pipeErr := cmd.StdinPipe()
			if pipeErr != nil {
				lastErr = pipeErr.Error()
				continue
			}
			if startErr := cmd.Start(); startErr != nil {
				_ = inPipe.Close()
				lastErr = startErr.Error()
				continue
			}
			doneCh := make(chan error, 1)
			go func() {
				doneCh <- cmd.Wait()
			}()

			_, wErr := inPipe.Write(probeBytes)
			if wErr == nil {
				select {
				case waitErr := <-doneCh:
					_ = inPipe.Close()
					em := strings.TrimSpace(stderrBuf.String())
					if em == "" && waitErr != nil {
						em = waitErr.Error()
					}
					lastErr = fmt.Sprintf("%s: %s", dev, em)
					continue
				case <-time.After(60 * time.Millisecond):
					log.Printf("[AUDIO] ALSA sink ready on %s (%d Hz, %d ch)", dev, sampleRate, channels)
					return &aplaySink{
						cmd:    cmd,
						stdin:  inPipe,
						stderr: &stderrBuf,
						dev:    dev,
						done:   doneCh,
					}, nil
				}
			}
			_ = inPipe.Close()
			select {
			case <-doneCh:
			case <-time.After(200 * time.Millisecond):
			}
			em := strings.TrimSpace(stderrBuf.String())
			if em == "" {
				em = wErr.Error()
			}
			lastErr = fmt.Sprintf("%s: %s", dev, em)
		}

		log.Printf("[AUDIO] ALSA open attempt %d/15 busy (%s), retrying...", attempt+1, lastErr)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(350 * time.Millisecond):
		}
	}
	if lastErr == "" {
		lastErr = "perangkat speaker ALSA sibuk"
	}
	return nil, fmt.Errorf("%s", lastErr)
}

func (p *ClovaAudioPlayer) streamLoop(ctx context.Context, mySeq uint64, streamURL, videoID, title, mode string) {
	defer func() {
		p.mu.Lock()
		if p.seq == mySeq {
			p.cancel = nil
			p.state = "idle"
			p.title = ""
			p.videoID = ""
			p.paused.Store(false)
		}
		p.mu.Unlock()
		notifyTelemetryNow()
	}()

	if mode == "clova" && strings.TrimSpace(videoID) != "" {
		ok, err := p.streamDirectYouTube(ctx, videoID, title)
		if ok || ctx.Err() != nil {
			return
		}
		// STRICT DIRECT MODE: NEVER silently fall back to VPS server stream.
		log.Printf("[AUDIO] Direct YouTube gagal (%v) ? mode Direct ketat (tidak fallback ke server)", err)
		p.emitStatus("error", videoID, title, fmt.Sprintf("Pemutaran langsung (Direct) ditolak YouTube (%v). Silakan ubah mode pemutaran YouTube ke Via Server jika ingin memutar lagu ini.", err))
		return
	}

	p.streamServerMP3(ctx, streamURL, videoID, title)
}

// streamDirectYouTube resolves and decodes YouTube WebM/Opus directly on Clova (zero VPS load).
// Returns (true, nil) when playback finished normally; (false, err) when fallback to server is appropriate.
func (p *ClovaAudioPlayer) streamDirectYouTube(ctx context.Context, videoID, title string) (bool, error) {
	track, err := resolveYouTubeDirectOpus(ctx, videoID)
	if err != nil {
		return false, err
	}
	log.Printf("[AUDIO] Direct YouTube resolved itag=%d sr=%d ch=%d (%s)", track.Itag, track.SampleRate, track.Channels, videoID)

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:       buildClovaTLSConfig(),
			ResponseHeaderTimeout: 20 * time.Second,
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, track.URL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", track.UserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return false, fmt.Errorf("YouTube direct HTTP %d", resp.StatusCode)
	}

	dec, err := newWebMOpusDecoder(resp.Body, track.SampleRate, track.Channels)
	if err != nil {
		return false, err
	}

	// Decode the very first Opus frame before claiming ALSA to verify the direct stream is genuinely playable
	firstFrame, err := dec.NextPCMFrame()
	if err != nil {
		return false, fmt.Errorf("gagal decode WebM/Opus awal: %w", err)
	}

	p.waitForSpeakerFree(ctx, 15*time.Second)

	sink, err := p.openAplaySink(ctx, track.SampleRate, track.Channels)
	if err != nil {
		if ctx.Err() != nil {
			return true, nil
		}
		p.emitStatus("error", videoID, title, fmt.Sprintf("speaker sibuk: %v", err))
		return true, nil
	}
	defer func() {
		if sink != nil {
			sink.close(ctx.Err() != nil)
		}
	}()

	writePCM := func(pcm []byte) bool {
		reopenRetries := 0
		for {
			if ctx.Err() != nil {
				return false
			}
			if p.paused.Load() || p.speaking.Load() {
				if p.speaking.Load() && sink != nil {
					sink.close(true)
					sink = nil
				}
				for p.paused.Load() || p.speaking.Load() {
					select {
					case <-ctx.Done():
						return false
					case <-time.After(100 * time.Millisecond):
					}
				}
			}
			if sink == nil {
				newSink, oErr := p.openAplaySink(ctx, track.SampleRate, track.Channels)
				if oErr != nil {
					if ctx.Err() != nil {
						return false
					}
					p.emitStatus("error", videoID, title, fmt.Sprintf("output audio terputus (%v)", oErr))
					return false
				}
				sink = newSink
			}
			scalePCM16LE(pcm, p.effectiveGain(sink.dev))
			if _, wErr := sink.stdin.Write(pcm); wErr != nil {
				if ctx.Err() != nil {
					return false
				}
				detail := sink.errText()
				sink.close(true)
				sink = nil
				reopenRetries++
				log.Printf("[AUDIO] direct aplay write error (retry %d/5): %v (%s)", reopenRetries, wErr, detail)
				if reopenRetries > 5 {
					p.emitStatus("error", videoID, title, "output audio terputus")
					return false
				}
				select {
				case <-ctx.Done():
					return false
				case <-time.After(350 * time.Millisecond):
				}
				continue
			}
			return true
		}
	}

	if !writePCM(firstFrame) {
		return true, nil
	}

	for {
		if ctx.Err() != nil {
			return true, nil
		}
		frame, rErr := dec.NextPCMFrame()
		if len(frame) > 0 {
			if !writePCM(frame) {
				return true, nil
			}
		}
		if rErr == io.EOF {
			if sink != nil {
				sink.close(false)
				sink = nil
			}
			p.emitStatus("finished", videoID, title, fmt.Sprintf("selesai memutar %s (via Clova)", title))
			p.onSongFinished(ctx)
			return true, nil
		}
		if rErr != nil {
			if ctx.Err() != nil {
				return true, nil
			}
			log.Printf("[AUDIO] direct WebM/Opus read error: %v", rErr)
			p.emitStatus("error", videoID, title, "stream YouTube direct terputus")
			return true, nil
		}
	}
}

func (p *ClovaAudioPlayer) streamServerMP3(ctx context.Context, streamURL, videoID, title string) {
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:       buildClovaTLSConfig(),
			ResponseHeaderTimeout: 25 * time.Second,
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		log.Printf("[AUDIO] request build error: %v", err)
		p.emitStatus("error", videoID, title, err.Error())
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		log.Printf("[AUDIO] stream connect error: %v", err)
		p.emitStatus("error", videoID, title, err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("HTTP %d dari server audio", resp.StatusCode)
		log.Printf("[AUDIO] %s (%s)", msg, streamURL)
		p.emitStatus("error", videoID, title, msg)
		return
	}

	dec, err := mp3.NewDecoder(resp.Body)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		log.Printf("[AUDIO] mp3 decoder init error: %v", err)
		p.emitStatus("error", videoID, title, "gagal decode stream MP3")
		return
	}

	sr := dec.SampleRate()
	if sr <= 0 {
		sr = 24000
	}

	p.waitForSpeakerFree(ctx, 15*time.Second)

	sink, err := p.openAplaySink(ctx, sr, 2)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		log.Printf("[AUDIO] failed to open ALSA sink: %v", err)
		p.emitStatus("error", videoID, title, fmt.Sprintf("speaker sibuk: %v", err))
		return
	}
	defer func() {
		if sink != nil {
			sink.close(ctx.Err() != nil)
		}
	}()

	buf := make([]byte, 4096)
	reopenRetries := 0
	for {
		if ctx.Err() != nil {
			return
		}
		if p.paused.Load() || p.speaking.Load() {
			if p.speaking.Load() && sink != nil {
				sink.close(true)
				sink = nil
			}
			for p.paused.Load() || p.speaking.Load() {
				select {
				case <-ctx.Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
			if sink == nil {
				newSink, oErr := p.openAplaySink(ctx, sr, 2)
				if oErr != nil {
					if ctx.Err() != nil {
						return
					}
					log.Printf("[AUDIO] failed to reopen ALSA after TTS: %v", oErr)
					p.emitStatus("error", videoID, title, fmt.Sprintf("output audio terputus (%v)", oErr))
					return
				}
				sink = newSink
			}
		}

		n, rErr := dec.Read(buf)
		if n > 0 {
			if sink == nil {
				newSink, oErr := p.openAplaySink(ctx, sr, 2)
				if oErr != nil {
					if ctx.Err() != nil {
						return
					}
					p.emitStatus("error", videoID, title, fmt.Sprintf("output audio terputus (%v)", oErr))
					return
				}
				sink = newSink
			}
			scalePCM16LE(buf[:n], p.effectiveGain(sink.dev))
			if _, wErr := sink.stdin.Write(buf[:n]); wErr != nil {
				if ctx.Err() != nil {
					return
				}
				detail := sink.errText()
				sink.close(true)
				sink = nil
				reopenRetries++
				log.Printf("[AUDIO] aplay write error (retry %d/5): %v (%s)", reopenRetries, wErr, detail)
				if reopenRetries > 5 {
					if detail != "" {
						p.emitStatus("error", videoID, title, fmt.Sprintf("output audio terputus (%s)", detail))
					} else {
						p.emitStatus("error", videoID, title, "output audio terputus")
					}
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(350 * time.Millisecond):
				}
				continue
			}
			reopenRetries = 0
		}
		if rErr == io.EOF {
			if sink != nil {
				sink.close(false)
				sink = nil
			}
			p.emitStatus("finished", videoID, title, fmt.Sprintf("selesai memutar %s", title))
			p.onSongFinished(ctx)
			return
		}
		if rErr != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("[AUDIO] decode read error: %v", rErr)
			p.emitStatus("error", videoID, title, "stream audio terputus")
			return
		}
	}
}

// onSongFinished announces "Lagu sudah selesai diputar." via embedded MP3 prompt
// and immediately triggers clova-xiaozhi-rs into LISTENING mode.
func (p *ClovaAudioPlayer) onSongFinished(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if len(songFinishedMP3) > 0 {
		if dec, err := mp3.NewDecoder(bytes.NewReader(songFinishedMP3)); err == nil {
			sr := dec.SampleRate()
			if sr <= 0 {
				sr = 24000
			}
			if sink, err := p.openAplaySink(ctx, sr, 2); err == nil {
				buf := make([]byte, 4096)
				for {
					if ctx.Err() != nil {
						break
					}
					n, rErr := dec.Read(buf)
					if n > 0 {
						scalePCM16LE(buf[:n], p.effectiveGain(sink.dev))
						if _, wErr := sink.stdin.Write(buf[:n]); wErr != nil {
							break
						}
					}
					if rErr != nil {
						break
					}
				}
				sink.close(ctx.Err() != nil)
			}
		}
	}
	if ctx.Err() != nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(150 * time.Millisecond):
	}
	if err := triggerRustListen(); err != nil {
		log.Printf("[AUDIO] Lagu selesai, gagal masuk mode listening: %v", err)
	} else {
		log.Printf("[AUDIO] Lagu selesai -> mengumumkan selesai & masuk mode LISTENING")
		notifyTelemetryNow()
	}
}

func (p *ClovaAudioPlayer) effectiveGain(dev string) float64 {
	if p.muted.Load() {
		return 0.0
	}
	if dev == "plug:softvol" {
		if p.ducked.Load() {
			return 0.20
		}
		return 1.0
	}
	vol := float64(p.volPct.Load()) / 100.0
	if vol < 0 {
		vol = 0
	}
	if vol > 1 {
		vol = 1
	}
	gain := vol * vol
	if p.ducked.Load() {
		gain *= 0.20
	}
	return gain
}

func scalePCM16LE(pcm []byte, gain float64) {
	if gain >= 0.995 {
		return
	}
	n := len(pcm) &^ 1
	if gain <= 0.0001 {
		for i := 0; i < n; i++ {
			pcm[i] = 0
		}
		return
	}
	for i := 0; i < n; i += 2 {
		s := int16(binary.LittleEndian.Uint16(pcm[i : i+2]))
		scaled := int32(float64(s) * gain)
		if scaled > 32767 {
			scaled = 32767
		} else if scaled < -32768 {
			scaled = -32768
		}
		binary.LittleEndian.PutUint16(pcm[i:i+2], uint16(int16(scaled)))
	}
}
