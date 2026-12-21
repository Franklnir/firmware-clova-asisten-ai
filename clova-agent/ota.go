package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const maxOTABytes = 16 * 1024 * 1024 // 16 MB hard cap

var allowedOTAComponents = map[string]string{
	"clova-xiaozhi-rs": "/usr/local/bin/clova-xiaozhi-rs",
	"clova-agent":      "/usr/local/bin/clova-agent",
}

// ValidateOTARequest enforces HTTPS-only URL, whitelisted component, and 64-char hex SHA-256.
func ValidateOTARequest(component, downloadURL, expectedSHA string) (string, string, error) {
	targetPath, ok := allowedOTAComponents[strings.TrimSpace(component)]
	if !ok {
		return "", "", fmt.Errorf("unsupported component: %s", component)
	}
	u := strings.TrimSpace(downloadURL)
	if !strings.HasPrefix(u, "https://") || len(u) > 512 {
		return "", "", fmt.Errorf("ota url must start with https://")
	}
	sha := strings.ToLower(strings.TrimSpace(expectedSHA))
	if len(sha) != 64 {
		return "", "", fmt.Errorf("sha256 must be 64 hex chars")
	}
	for i := 0; i < len(sha); i++ {
		c := sha[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return "", "", fmt.Errorf("invalid hex char in sha256")
		}
	}
	return targetPath, sha, nil
}

// PerformSafeOTA streams download to tmp file, verifies exact SHA-256, backs up .bak, and swaps atomically.
func PerformSafeOTA(component, downloadURL, expectedSHA, reqID string) error {
	targetPath, wantSHA, err := ValidateOTARequest(component, downloadURL, expectedSHA)
	if err != nil {
		return err
	}

	client := &http.Client{
		Timeout: 90 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: buildClovaTLSConfig(),
		},
	}
	req, err := http.NewRequest(http.MethodGet, strings.TrimSpace(downloadURL), nil)
	if err != nil {
		return err
	}
	if reqID != "" {
		req.Header.Set("X-Request-ID", reqID)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download HTTP %d", resp.StatusCode)
	}

	tmpPath := targetPath + ".new"
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return fmt.Errorf("create tmp file: %w", err)
	}

	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(resp.Body, maxOTABytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("stream download: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close tmp file: %w", closeErr)
	}
	if written == 0 || written > maxOTABytes {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("invalid binary size: %d bytes", written)
	}

	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if gotSHA != wantSHA {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sha256 mismatch: got %s want %s", gotSHA, wantSHA)
	}

	// Verify ELF binary header (\x7fELF) before swapping so HTML/corrupt payloads can never brick the device
	if hdrFile, err := os.Open(tmpPath); err == nil {
		var magic [4]byte
		n, _ := hdrFile.Read(magic[:])
		_ = hdrFile.Close()
		if n < 4 || magic[0] != 0x7f || magic[1] != 'E' || magic[2] != 'L' || magic[3] != 'F' {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("invalid binary format: not an ELF executable")
		}
	}

	bakPath := targetPath + ".bak"
	if _, err := os.Stat(targetPath); err == nil {
		_ = os.Remove(bakPath)
		if err := os.Rename(targetPath, bakPath); err != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("backup old binary: %w", err)
		}
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		// Rollback immediately on swap error
		_ = os.Rename(bakPath, targetPath)
		_ = os.Remove(tmpPath)
		return fmt.Errorf("swap new binary: %w", err)
	}
	return nil
}
