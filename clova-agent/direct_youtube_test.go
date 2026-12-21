package main

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestAudioModeToggle(t *testing.T) {
	p := newClovaAudioPlayer()
	if got := p.GetMode(); got != "server" && got != "clova" {
		t.Fatalf("unexpected default mode: %q", got)
	}
	if _, err := p.SetMode("invalid"); err == nil {
		t.Fatal("expected error for invalid audio mode")
	}
	m, err := p.SetMode("clova")
	if err != nil || m != "clova" || p.GetMode() != "clova" {
		t.Fatalf("SetMode(clova) failed: m=%q err=%v", m, err)
	}
	m, err = p.SetMode("server")
	if err != nil || m != "server" || p.GetMode() != "server" {
		t.Fatalf("SetMode(server) failed: m=%q err=%v", m, err)
	}
}

func TestDirectYouTubeResolveAndDecodeWebMOpus(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	track, err := resolveYouTubeDirectOpus(ctx, "ykVw5QYNRgo")
	if err != nil {
		t.Fatalf("resolveYouTubeDirectOpus failed: %v", err)
	}
	t.Logf("Resolved direct YouTube: itag=%d sr=%d ch=%d len=%d", track.Itag, track.SampleRate, track.Channels, track.ContentLength)

	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: buildClovaTLSConfig()},
		Timeout:   15 * time.Second,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, track.URL, nil)
	if err != nil {
		t.Fatalf("new request failed: %v", err)
	}
	req.Header.Set("User-Agent", track.UserAgent)
	// Full GET without Range to verify no PO Token HTTP 403 on googlevideo

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET direct YouTube failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("unexpected HTTP status: %d", resp.StatusCode)
	}

	dec, err := newWebMOpusDecoder(resp.Body, track.SampleRate, track.Channels)
	if err != nil {
		t.Fatalf("newWebMOpusDecoder failed: %v", err)
	}

	totalBytes := 0
	nonZeroSamples := 0
	framesDecoded := 0
	for framesDecoded < 15 {
		pcm, err := dec.NextPCMFrame()
		if err != nil {
			t.Fatalf("NextPCMFrame failed at frame %d: %v", framesDecoded, err)
		}
		framesDecoded++
		totalBytes += len(pcm)
		for i := 0; i+1 < len(pcm); i += 2 {
			s := int16(binary.LittleEndian.Uint16(pcm[i : i+2]))
			if s != 0 {
				nonZeroSamples++
			}
		}
	}
	if totalBytes < 10000 || nonZeroSamples == 0 {
		t.Fatalf("decoded PCM looks empty: frames=%d bytes=%d nonZero=%d", framesDecoded, totalBytes, nonZeroSamples)
	}
	t.Logf("Decoded %d real WebM/Opus frames -> %d bytes S16_LE PCM (%d non-zero samples)", framesDecoded, totalBytes, nonZeroSamples)
}

func TestRemoteYTProfilesFetch304InvalidAndCooldown(t *testing.T) {
	origURL := remoteYTProfilesURL
	origCache := ytProfilesCachePath
	defer func() {
		remoteYTProfilesURL = origURL
		ytProfilesCachePath = origCache
		ytRemoteStore.mu.Lock()
		ytRemoteStore.profiles = nil
		ytRemoteStore.etag = ""
		ytRemoteStore.fetchedAt = time.Time{}
		ytRemoteStore.last403Refresh = time.Time{}
		ytRemoteStore.mu.Unlock()
	}()

	tmpCache := filepath.Join(t.TempDir(), "yt_profiles.json")
	ytProfilesCachePath = tmpCache
	ytRemoteStore.mu.Lock()
	ytRemoteStore.profiles = nil
	ytRemoteStore.etag = ""
	ytRemoteStore.last403Refresh = time.Time{}
	ytRemoteStore.mu.Unlock()

	hits := 0
	serveInvalid := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if serveInvalid {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"profiles": []}`))
			return
		}
		if r.Header.Get("If-None-Match") == `"etag-v1"` {
			w.Header().Set("ETag", `"etag-v1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-v1"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"schema": 1,
			"etag": "etag-v1",
			"profiles": [{
				"name": "REMOTE_VISION",
				"client_id": "101",
				"version": "1.05",
				"user_agent": "TestVisionUA/1.0",
				"client_obj": {"clientName": "VISIONOS", "clientVersion": "1.05", "hl": "en"}
			}]
		}`))
	}))
	defer srv.Close()
	remoteYTProfilesURL = srv.URL

	// 1. Initial fetch -> 200 OK, updates store & writes cache
	updated, err := refreshRemoteYTProfiles(context.Background(), false)
	if err != nil || !updated {
		t.Fatalf("expected initial remote sync updated=true, got updated=%v err=%v", updated, err)
	}
	profs := getActiveYTProfiles()
	if len(profs) != 1 || profs[0].Name != "REMOTE_VISION" {
		t.Fatalf("unexpected active profiles: %+v", profs)
	}

	// 2. Second fetch sends If-None-Match -> 304 Not Modified
	updated, err = refreshRemoteYTProfiles(context.Background(), false)
	if err != nil || updated {
		t.Fatalf("expected 304 updated=false err=nil, got updated=%v err=%v", updated, err)
	}

	// 3. Invalid JSON from server must NOT wipe existing valid profiles
	serveInvalid = true
	if updated, err = refreshRemoteYTProfiles(context.Background(), false); err == nil || updated {
		t.Fatalf("expected validation error on invalid remote payload, got updated=%v err=%v", updated, err)
	}
	profs = getActiveYTProfiles()
	if len(profs) != 1 || profs[0].Name != "REMOTE_VISION" {
		t.Fatalf("valid profiles were corrupted after invalid fetch: %+v", profs)
	}

	// 4. forceOn403 cooldown blocks rapid repeated calls
	serveInvalid = false
	hitsBefore := hits
	_, _ = refreshRemoteYTProfiles(context.Background(), true)
	hitsAfterFirst := hits
	_, _ = refreshRemoteYTProfiles(context.Background(), true)
	if hits != hitsAfterFirst || hitsAfterFirst != hitsBefore+1 {
		t.Fatalf("expected 403 cooldown to allow 1 call only: before=%d after1=%d after2=%d", hitsBefore, hitsAfterFirst, hits)
	}
}
