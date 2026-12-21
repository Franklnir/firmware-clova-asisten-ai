package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tphakala/go-opus/opus"
)

type ytDirectTrack struct {
	URL           string
	UserAgent     string
	SampleRate    int
	Channels      int
	Itag          int
	ContentLength int64
}

type ytInnerTubeProfile struct {
	Name       string
	ClientName string
	ClientID   string
	Version    string
	UserAgent  string
	ClientObj  map[string]any
}

var ytVisitorDataRe = regexp.MustCompile(`"(Cg[A-Za-z0-9_%-]{15,})"`)

var ytVisitorCache struct {
	mu        sync.Mutex
	value     string
	fetchedAt time.Time
}

func fetchYouTubeVisitorData(ctx context.Context, client *http.Client) string {
	ytVisitorCache.mu.Lock()
	if ytVisitorCache.value != "" && time.Since(ytVisitorCache.fetchedAt) < 30*time.Minute {
		v := ytVisitorCache.value
		ytVisitorCache.mu.Unlock()
		return v
	}
	ytVisitorCache.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.youtube.com/sw.js_data", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 15_7_3) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Safari/605.1.15")
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return ""
	}
	m := ytVisitorDataRe.FindSubmatch(raw)
	if len(m) < 2 {
		return ""
	}
	vd := string(m[1])
	ytVisitorCache.mu.Lock()
	ytVisitorCache.value = vd
	ytVisitorCache.fetchedAt = time.Now()
	ytVisitorCache.mu.Unlock()
	return vd
}

var ytInnerTubeProfiles = []ytInnerTubeProfile{
	{
		Name:       "VISIONOS",
		ClientName: "VISIONOS",
		ClientID:   "101",
		Version:    "1.02",
		UserAgent:  "Mozilla/5.0 (Macintosh; Intel Mac OS X 15_7_3) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Safari/605.1.15",
		ClientObj: map[string]any{
			"clientName":    "VISIONOS",
			"clientVersion": "1.02",
			"deviceMake":    "Apple",
			"deviceModel":   "RealityDevice17,1",
			"userAgent":     "Mozilla/5.0 (Macintosh; Intel Mac OS X 15_7_3) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Safari/605.1.15",
			"osName":        "visionOS",
			"osVersion":     "26.5.23O471",
			"hl":            "en",
		},
	},
	{
		Name:       "ANDROID",
		ClientName: "ANDROID",
		ClientID:   "3",
		Version:    "20.10.38",
		UserAgent:  "com.google.android.youtube/20.10.38 (Linux; U; Android 11) gzip",
		ClientObj: map[string]any{
			"clientName":        "ANDROID",
			"clientVersion":     "20.10.38",
			"androidSdkVersion": 30,
			"osName":            "Android",
			"osVersion":         "11",
			"hl":                "en",
			"gl":                "US",
		},
	},
	{
		Name:       "IOS",
		ClientName: "IOS",
		ClientID:   "5",
		Version:    "20.10.4",
		UserAgent:  "com.google.ios.youtube/20.10.4 (iPhone16,2; U; CPU iOS 18_3_2 like Mac OS X;)",
		ClientObj: map[string]any{
			"clientName":    "IOS",
			"clientVersion": "20.10.4",
			"deviceMake":    "Apple",
			"deviceModel":   "iPhone16,2",
			"osName":        "iPhone",
			"osVersion":     "18.3.2.22D82",
			"hl":            "en",
			"gl":            "US",
		},
	},
}

const (
	defaultYTProfilesRemoteURL = "https://xiaozhiscig.biz.id/api/clova/yt-profiles"
	defaultYTProfilesCachePath = "/etc/xiaozhi/yt_profiles.json"
	ytProfiles403Cooldown      = 5 * time.Minute
)

var (
	remoteYTProfilesURL = defaultYTProfilesRemoteURL
	ytProfilesCachePath = defaultYTProfilesCachePath
)

type ytRemoteProfilesPayload struct {
	Schema    int                  `json:"schema"`
	UpdatedAt string               `json:"updated_at"`
	ETag      string               `json:"etag"`
	Profiles  []ytRemoteProfileDTO `json:"profiles"`
}

type ytRemoteProfileDTO struct {
	Name      string         `json:"name"`
	ClientID  string         `json:"client_id"`
	Version   string         `json:"version"`
	UserAgent string         `json:"user_agent"`
	ClientObj map[string]any `json:"client_obj"`
}

var ytRemoteStore struct {
	mu             sync.RWMutex
	profiles       []ytInnerTubeProfile
	etag           string
	fetchedAt      time.Time
	last403Refresh time.Time
}

func validateRemoteProfiles(dtos []ytRemoteProfileDTO) ([]ytInnerTubeProfile, error) {
	if len(dtos) == 0 || len(dtos) > 10 {
		return nil, fmt.Errorf("jumlah profil tidak valid (%d)", len(dtos))
	}
	out := make([]ytInnerTubeProfile, 0, len(dtos))
	for _, d := range dtos {
		name := strings.TrimSpace(d.Name)
		cid := strings.TrimSpace(d.ClientID)
		ver := strings.TrimSpace(d.Version)
		ua := strings.TrimSpace(d.UserAgent)
		if name == "" || cid == "" || ver == "" || ua == "" || len(d.ClientObj) == 0 {
			return nil, fmt.Errorf("profil %q tidak lengkap", name)
		}
		cn, _ := d.ClientObj["clientName"].(string)
		cv, _ := d.ClientObj["clientVersion"].(string)
		if strings.TrimSpace(cn) == "" || strings.TrimSpace(cv) == "" {
			return nil, fmt.Errorf("profil %q missing clientName/clientVersion", name)
		}
		out = append(out, ytInnerTubeProfile{
			Name:       name,
			ClientName: strings.TrimSpace(cn),
			ClientID:   cid,
			Version:    ver,
			UserAgent:  ua,
			ClientObj:  d.ClientObj,
		})
	}
	return out, nil
}

func loadCachedYTProfiles() {
	raw, err := os.ReadFile(ytProfilesCachePath)
	if err != nil || len(raw) == 0 {
		return
	}
	var payload ytRemoteProfilesPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return
	}
	valid, err := validateRemoteProfiles(payload.Profiles)
	if err != nil {
		return
	}
	ytRemoteStore.mu.Lock()
	ytRemoteStore.profiles = valid
	if strings.TrimSpace(payload.ETag) != "" {
		ytRemoteStore.etag = strings.TrimSpace(payload.ETag)
	}
	ytRemoteStore.mu.Unlock()
	log.Printf("[YT-CONFIG] Loaded %d cached InnerTube profiles from %s", len(valid), ytProfilesCachePath)
}

func refreshRemoteYTProfiles(ctx context.Context, forceOn403 bool) (bool, error) {
	ytRemoteStore.mu.Lock()
	if forceOn403 && !ytRemoteStore.last403Refresh.IsZero() && time.Since(ytRemoteStore.last403Refresh) < ytProfiles403Cooldown {
		ytRemoteStore.mu.Unlock()
		return false, nil
	}
	if forceOn403 {
		ytRemoteStore.last403Refresh = time.Now()
	}
	curETag := ytRemoteStore.etag
	url := strings.TrimSpace(remoteYTProfilesURL)
	ytRemoteStore.mu.Unlock()

	if url == "" {
		return false, nil
	}
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:       buildClovaTLSConfig(),
			ResponseHeaderTimeout: 8 * time.Second,
		},
		Timeout: 10 * time.Second,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "clova-agent/"+agentVersion)
	if curETag != "" {
		req.Header.Set("If-None-Match", curETag)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		ytRemoteStore.mu.Lock()
		ytRemoteStore.fetchedAt = time.Now()
		ytRemoteStore.mu.Unlock()
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("remote yt-profiles HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
	if err != nil {
		return false, err
	}
	var payload ytRemoteProfilesPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false, fmt.Errorf("invalid remote yt-profiles JSON: %w", err)
	}
	valid, err := validateRemoteProfiles(payload.Profiles)
	if err != nil {
		return false, err
	}
	newETag := strings.TrimSpace(resp.Header.Get("ETag"))
	if newETag == "" {
		newETag = strings.TrimSpace(payload.ETag)
	}
	payload.ETag = newETag

	ytRemoteStore.mu.Lock()
	ytRemoteStore.profiles = valid
	ytRemoteStore.etag = newETag
	ytRemoteStore.fetchedAt = time.Now()
	ytRemoteStore.mu.Unlock()

	// Persist to local cache atomically (best-effort)
	if ytProfilesCachePath != "" {
		if dir := filepath.Dir(ytProfilesCachePath); dir != "" {
			_ = os.MkdirAll(dir, 0o755)
		}
		if encoded, mErr := json.MarshalIndent(payload, "", "  "); mErr == nil {
			tmpPath := ytProfilesCachePath + ".tmp"
			if wErr := os.WriteFile(tmpPath, encoded, 0o644); wErr == nil {
				_ = os.Rename(tmpPath, ytProfilesCachePath)
			}
		}
	}
	log.Printf("[YT-CONFIG] Synced %d remote InnerTube profiles (etag=%s)", len(valid), newETag)
	return true, nil
}

func initRemoteYTProfilesAsync() {
	loadCachedYTProfiles()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if _, err := refreshRemoteYTProfiles(ctx, false); err != nil {
			log.Printf("[YT-CONFIG] Initial remote profile sync skipped (%v) ? using cached/builtin profiles", err)
		}
	}()
}

func getActiveYTProfiles() []ytInnerTubeProfile {
	ytRemoteStore.mu.RLock()
	if len(ytRemoteStore.profiles) > 0 {
		out := make([]ytInnerTubeProfile, len(ytRemoteStore.profiles))
		copy(out, ytRemoteStore.profiles)
		ytRemoteStore.mu.RUnlock()
		return out
	}
	ytRemoteStore.mu.RUnlock()
	out := make([]ytInnerTubeProfile, len(ytInnerTubeProfiles))
	copy(out, ytInnerTubeProfiles)
	return out
}

func resolveYouTubeDirectWithProfiles(ctx context.Context, client *http.Client, vid, visitorData string, profiles []ytInnerTubeProfile) (*ytDirectTrack, error) {
	var lastErr error
	for _, prof := range profiles {
		clientMap := make(map[string]any, len(prof.ClientObj)+1)
		for k, v := range prof.ClientObj {
			clientMap[k] = v
		}
		if visitorData != "" {
			clientMap["visitorData"] = visitorData
		}
		bodyObj := map[string]any{
			"videoId":        vid,
			"context":        map[string]any{"client": clientMap},
			"contentCheckOk": true,
			"racyCheckOk":    true,
		}
		rawBody, _ := json.Marshal(bodyObj)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://www.youtube.com/youtubei/v1/player?prettyPrint=false", bytes.NewReader(rawBody))
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", prof.UserAgent)
		req.Header.Set("X-YouTube-Client-Name", prof.ClientID)
		req.Header.Set("X-YouTube-Client-Version", prof.Version)
		if visitorData != "" {
			req.Header.Set("X-Goog-Visitor-Id", visitorData)
		}

		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("innertube %s HTTP %d", prof.Name, resp.StatusCode)
			continue
		}

		var parsed struct {
			PlayabilityStatus struct {
				Status string `json:"status"`
				Reason string `json:"reason"`
			} `json:"playabilityStatus"`
			StreamingData struct {
				AdaptiveFormats []struct {
					Itag            int    `json:"itag"`
					URL             string `json:"url"`
					MimeType        string `json:"mimeType"`
					Bitrate         int    `json:"bitrate"`
					AudioSampleRate string `json:"audioSampleRate"`
					AudioChannels   int    `json:"audioChannels"`
					ContentLength   string `json:"contentLength"`
				} `json:"adaptiveFormats"`
			} `json:"streamingData"`
		}
		if err := json.Unmarshal(data, &parsed); err != nil {
			lastErr = err
			continue
		}
		if !strings.EqualFold(parsed.PlayabilityStatus.Status, "OK") {
			lastErr = fmt.Errorf("%s: %s (%s)", prof.Name, parsed.PlayabilityStatus.Status, parsed.PlayabilityStatus.Reason)
			continue
		}

		bestIdx := -1
		bestScore := -1
		for i, f := range parsed.StreamingData.AdaptiveFormats {
			if strings.TrimSpace(f.URL) == "" {
				continue
			}
			mt := strings.ToLower(f.MimeType)
			if !strings.Contains(mt, "audio/webm") || !strings.Contains(mt, "opus") {
				continue
			}
			score := f.Bitrate
			switch f.Itag {
			case 251:
				score += 1_000_000
			case 250:
				score += 800_000
			case 249:
				score += 600_000
			}
			if score > bestScore {
				bestScore = score
				bestIdx = i
			}
		}
		if bestIdx < 0 {
			lastErr = fmt.Errorf("%s: tidak ada format audio/webm opus langsung", prof.Name)
			continue
		}
		picked := parsed.StreamingData.AdaptiveFormats[bestIdx]
		sr, _ := strconv.Atoi(picked.AudioSampleRate)
		if sr <= 0 {
			sr = 48000
		}
		ch := picked.AudioChannels
		if ch <= 0 || ch > 2 {
			ch = 2
		}
		clen, _ := strconv.ParseInt(picked.ContentLength, 10, 64)

		// Probe resolved URL to ensure googlevideo does not reject with HTTP 403 (PO Token gate)
		probeReq, pErr := http.NewRequestWithContext(ctx, http.MethodGet, picked.URL, nil)
		if pErr == nil {
			probeReq.Header.Set("User-Agent", prof.UserAgent)
			if clen > 1048576 {
				probeReq.Header.Set("Range", "bytes=1048576-1048639")
			}
			probeResp, doErr := client.Do(probeReq)
			if doErr != nil {
				lastErr = fmt.Errorf("%s probe gagal: %w", prof.Name, doErr)
				continue
			}
			_ = probeResp.Body.Close()
			if probeResp.StatusCode != http.StatusOK && probeResp.StatusCode != http.StatusPartialContent {
				lastErr = fmt.Errorf("YouTube direct HTTP %d (%s)", probeResp.StatusCode, prof.Name)
				continue
			}
		}
		return &ytDirectTrack{
			URL:           picked.URL,
			UserAgent:     prof.UserAgent,
			SampleRate:    sr,
			Channels:      ch,
			Itag:          picked.Itag,
			ContentLength: clen,
		}, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("gagal resolve YouTube direct")
	}
	return nil, lastErr
}

// resolveYouTubeDirectOpus resolves a direct YouTube WebM/Opus audio stream URL
// from Clova's own residential network via InnerTube API (zero VPS bandwidth/CPU).
// Uses Remote Config profiles and refreshes once (with 5-min cooldown) if all profiles fail.
func resolveYouTubeDirectOpus(ctx context.Context, videoID string) (*ytDirectTrack, error) {
	vid := strings.TrimSpace(videoID)
	if vid == "" {
		return nil, fmt.Errorf("video_id kosong")
	}
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:       buildClovaTLSConfig(),
			ResponseHeaderTimeout: 12 * time.Second,
		},
		Timeout: 15 * time.Second,
	}
	visitorData := fetchYouTubeVisitorData(ctx, client)

	track, err := resolveYouTubeDirectWithProfiles(ctx, client, vid, visitorData, getActiveYTProfiles())
	if err == nil {
		return track, nil
	}

	// Auto-refresh Remote Config once (cooldown-guarded) if all active profiles failed
	if updated, rErr := refreshRemoteYTProfiles(ctx, true); rErr == nil && updated {
		if retryTrack, retryErr := resolveYouTubeDirectWithProfiles(ctx, client, vid, visitorData, getActiveYTProfiles()); retryErr == nil {
			return retryTrack, nil
		} else {
			err = retryErr
		}
	}
	return nil, err
}

// webmOpusDecoder streams raw Opus packets out of a Matroska/WebM EBML stream
// and decodes them to interleaved S16_LE PCM bytes using pure-Go go-opus.
type webmOpusDecoder struct {
	br         *bufio.Reader
	dec        *opus.Decoder
	channels   int
	sampleRate int
	pcmInt16   []int16
	pendingPkt [][]byte
}

func newWebMOpusDecoder(r io.Reader, sampleRate, channels int) (*webmOpusDecoder, error) {
	if sampleRate <= 0 {
		sampleRate = 48000
	}
	if channels <= 0 || channels > 2 {
		channels = 2
	}
	dec, err := opus.NewDecoder(sampleRate, channels)
	if err != nil {
		return nil, err
	}
	return &webmOpusDecoder{
		br:         bufio.NewReaderSize(r, 64*1024),
		dec:        dec,
		channels:   channels,
		sampleRate: sampleRate,
		pcmInt16:   make([]int16, 5760*channels), // max 120ms Opus frame at 48kHz
	}, nil
}

// readEBMLID reads a 1..4 byte EBML element ID (keeping the leading marker bit).
func readEBMLID(r *bufio.Reader) (uint32, error) {
	b0, err := r.ReadByte()
	if err != nil {
		return 0, err
	}
	if b0 == 0 {
		return 0, fmt.Errorf("invalid EBML ID byte 0x00")
	}
	var length int
	for mask := byte(0x80); mask != 0; mask >>= 1 {
		length++
		if b0&mask != 0 {
			break
		}
	}
	if length > 4 {
		return 0, fmt.Errorf("unsupported EBML ID length %d", length)
	}
	id := uint32(b0)
	for i := 1; i < length; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		id = (id << 8) | uint32(b)
	}
	return id, nil
}

// readEBMLVint reads a 1..8 byte EBML VINT value (stripping the leading marker bit).
// Returns unknown=true when all value bits are 1 (indeterminate/streaming size).
func readEBMLVint(r *bufio.Reader) (val uint64, unknown bool, err error) {
	b0, err := r.ReadByte()
	if err != nil {
		return 0, false, err
	}
	if b0 == 0 {
		return 0, false, fmt.Errorf("invalid EBML VINT byte 0x00")
	}
	var length int
	var mask byte = 0x80
	for mask != 0 {
		length++
		if b0&mask != 0 {
			break
		}
		mask >>= 1
	}
	if length > 8 {
		return 0, false, fmt.Errorf("invalid EBML VINT length %d", length)
	}
	val = uint64(b0 & (mask - 1))
	allOnes := uint64(mask - 1)
	for i := 1; i < length; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, false, err
		}
		val = (val << 8) | uint64(b)
		allOnes = (allOnes << 8) | 0xFF
	}
	return val, val == allOnes, nil
}

func readVintFromSlice(data []byte) (val uint64, consumed int, ok bool) {
	if len(data) == 0 || data[0] == 0 {
		return 0, 0, false
	}
	b0 := data[0]
	var length int
	var mask byte = 0x80
	for mask != 0 {
		length++
		if b0&mask != 0 {
			break
		}
		mask >>= 1
	}
	if length > len(data) || length > 8 {
		return 0, 0, false
	}
	val = uint64(b0 & (mask - 1))
	for i := 1; i < length; i++ {
		val = (val << 8) | uint64(data[i])
	}
	return val, length, true
}

func extractFramesFromBlock(block []byte) [][]byte {
	_, n, ok := readVintFromSlice(block)
	if !ok || n+3 > len(block) {
		return nil
	}
	flags := block[n+2]
	payload := block[n+3:]
	if len(payload) == 0 {
		return nil
	}
	lacing := (flags >> 1) & 0x03
	if lacing == 0 {
		return [][]byte{payload}
	}
	if len(payload) < 2 {
		return nil
	}
	frameCount := int(payload[0]) + 1
	pos := 1
	switch lacing {
	case 2: // Fixed-size lacing
		rem := len(payload) - pos
		if frameCount <= 0 || rem%frameCount != 0 {
			return nil
		}
		fsize := rem / frameCount
		out := make([][]byte, 0, frameCount)
		for i := 0; i < frameCount; i++ {
			out = append(out, payload[pos+i*fsize:pos+(i+1)*fsize])
		}
		return out
	case 1: // Xiph lacing
		sizes := make([]int, frameCount)
		sum := 0
		for i := 0; i < frameCount-1; i++ {
			sz := 0
			for pos < len(payload) {
				b := int(payload[pos])
				pos++
				sz += b
				if b != 255 {
					break
				}
			}
			sizes[i] = sz
			sum += sz
		}
		if pos+sum > len(payload) {
			return nil
		}
		sizes[frameCount-1] = len(payload) - pos - sum
		out := make([][]byte, 0, frameCount)
		for _, sz := range sizes {
			if sz < 0 || pos+sz > len(payload) {
				return out
			}
			out = append(out, payload[pos:pos+sz])
			pos += sz
		}
		return out
	case 3: // EBML lacing
		sizes := make([]int, frameCount)
		first, c, ok := readVintFromSlice(payload[pos:])
		if !ok {
			return nil
		}
		pos += c
		sizes[0] = int(first)
		sum := sizes[0]
		prev := int64(first)
		for i := 1; i < frameCount-1; i++ {
			raw, c, ok := readVintFromSlice(payload[pos:])
			if !ok {
				return nil
			}
			pos += c
			// Signed VINT bias: 2^(7*c - 1) - 1
			bias := int64(1)<<(uint(7*c)-1) - 1
			prev += int64(raw) - bias
			if prev < 0 {
				return nil
			}
			sizes[i] = int(prev)
			sum += sizes[i]
		}
		if pos+sum > len(payload) {
			return nil
		}
		sizes[frameCount-1] = len(payload) - pos - sum
		out := make([][]byte, 0, frameCount)
		for _, sz := range sizes {
			if sz < 0 || pos+sz > len(payload) {
				return out
			}
			out = append(out, payload[pos:pos+sz])
			pos += sz
		}
		return out
	}
	return nil
}

// NextPCMFrame reads the next Opus packet from the WebM stream and decodes it
// into interleaved S16_LE PCM bytes. Returns io.EOF at end of stream.
func (d *webmOpusDecoder) NextPCMFrame() ([]byte, error) {
	for {
		if len(d.pendingPkt) > 0 {
			pkt := d.pendingPkt[0]
			d.pendingPkt = d.pendingPkt[1:]
			samplesPerCh, err := d.dec.Decode(pkt, d.pcmInt16)
			if err != nil || samplesPerCh <= 0 {
				continue
			}
			totalSamples := samplesPerCh * d.channels
			out := make([]byte, totalSamples*2)
			for i := 0; i < totalSamples; i++ {
				binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(d.pcmInt16[i]))
			}
			return out, nil
		}

		id, err := readEBMLID(d.br)
		if err != nil {
			return nil, err
		}
		size, unknown, err := readEBMLVint(d.br)
		if err != nil {
			return nil, err
		}

		switch id {
		case 0x18538067, 0x1F43B675, 0xA0:
			// Master containers: Segment, Cluster, BlockGroup -> descend into children
			continue
		case 0xA3, 0xA1:
			// SimpleBlock / Block -> read full block payload and extract Opus packet(s)
			if unknown || size == 0 || size > 1<<20 {
				continue
			}
			block := make([]byte, size)
			if _, err := io.ReadFull(d.br, block); err != nil {
				return nil, err
			}
			frames := extractFramesFromBlock(block)
			if len(frames) > 0 {
				d.pendingPkt = append(d.pendingPkt, frames...)
			}
		default:
			// Skip EBML header, Info, Tracks, Cues, Timecode, etc.
			if unknown {
				continue
			}
			if size > 0 {
				if _, err := io.CopyN(io.Discard, d.br, int64(size)); err != nil {
					return nil, err
				}
			}
		}
	}
}
