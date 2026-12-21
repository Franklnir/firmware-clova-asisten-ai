package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"clova-simple-flasher/internal/flasher"
	"clova-simple-flasher/internal/pkgbin"
)

//go:embed ui.html
var uiHTML []byte

func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	return filepath.Dir(exe)
}

func findFirmwareBin() (string, *pkgbin.PackageHeader, int64) {
	dirs := []string{exeDir()}
	if wd, err := os.Getwd(); err == nil && wd != dirs[0] {
		dirs = append(dirs, wd)
	}
	for _, dir := range dirs {
		matches, _ := filepath.Glob(filepath.Join(dir, "*.bin"))
		sort.Sort(sort.Reverse(sort.StringSlice(matches)))
		for _, m := range matches {
			hdr, sz, err := pkgbin.InspectHeader(m)
			if err == nil {
				return m, hdr, sz
			}
		}
	}
	return "", nil, 0
}

func findZadigPath() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	candidates := []string{
		filepath.Join(exeDir(), "drivers", "zadig-2.9.exe"),
		filepath.Join(exeDir(), "zadig-2.9.exe"),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

func main() {
	engine := flasher.NewEngine()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(uiHTML)
	})

	mux.HandleFunc("/api/firmware", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		binPath, hdr, sz := findFirmwareBin()
		zadig := findZadigPath()
		if binPath == "" || hdr == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"found":     false,
				"has_zadig": zadig != "",
				"os":        runtime.GOOS,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"found":        true,
			"path":         binPath,
			"filename":     filepath.Base(binPath),
			"version":      hdr.Version,
			"model":        hdr.Model,
			"ssh_disabled": hdr.SSHDisabled,
			"size_mb":      fmt.Sprintf("%.1f", float64(sz)/1048576.0),
			"has_zadig":    zadig != "",
			"os":           runtime.GOOS,
		})
	})

	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(engine.Snapshot())
	})

	mux.HandleFunc("/api/flash", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Path string `json:"path"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		binPath := strings.TrimSpace(req.Path)
		if binPath == "" {
			binPath, _, _ = findFirmwareBin()
		}
		if binPath == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "File firmware .bin tidak ditemukan"})
			return
		}
		if err := engine.Start(binPath); err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/reset", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		engine.ResetToIdle()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/zadig", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if p := findZadigPath(); p != "" {
			flasher.LaunchPath(p)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false})
	})

	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
		go func() {
			time.Sleep(250 * time.Millisecond)
			os.Exit(0)
		}()
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "gagal membuka port lokal: %v\n", err)
		os.Exit(1)
	}
	url := fmt.Sprintf("http://%s", ln.Addr().String())
	fmt.Printf("Clova ON+ Flasher berjalan di: %s\n", url)
	go func() {
		time.Sleep(200 * time.Millisecond)
		flasher.OpenBrowser(url)
	}()
	_ = http.Serve(ln, mux)
}
