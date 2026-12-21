package pkgbin

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

const (
	MagicHeader = "CLOVABN1"
)

// PackageHeader is stored in plaintext at the start of a .bin file and bound as AES-GCM AAD.
// Any modification to the header invalidates the GCM authentication tag.
type PackageHeader struct {
	Version         string   `json:"version"`
	Model           string   `json:"model"`
	BuiltAt         string   `json:"built_at"`
	SSHDisabled     bool     `json:"ssh_disabled"`
	Parts           []string `json:"parts"`
	TotalPlainBytes int64    `json:"total_plain_bytes"`
	PayloadSHA256   string   `json:"payload_sha256"`
}

// FirmwareBundle holds the verified in-memory firmware components ready for flashing.
type FirmwareBundle struct {
	Header PackageHeader
	DTB    []byte
	Kernel []byte
	Initrd []byte
	Rootfs []byte
}

// deriveKey returns the 32-byte AES-256 key used to protect .bin packages against casual inspection/editing.
func deriveKey() []byte {
	seed := []byte("clova-on-plus-xiaozhi-scig-single-bin-release-v1::integrity-lock-2026")
	sum := sha256.Sum256(seed)
	return sum[:]
}

// Pack encrypts and authenticates the 4 firmware parts into a single .bin file.
func Pack(outPath, version string, sshDisabled bool, dtb, kernel, initrd, rootfs []byte) (*PackageHeader, error) {
	if len(dtb) == 0 || len(kernel) == 0 || len(initrd) == 0 || len(rootfs) == 0 {
		return nil, errors.New("all 4 firmware parts (dtb, kernel, initrd, rootfs) must be non-empty")
	}

	type partItem struct {
		name string
		data []byte
	}
	items := []partItem{
		{name: "dtb", data: dtb},
		{name: "kernel", data: kernel},
		{name: "initrd", data: initrd},
		{name: "rootfs", data: rootfs},
	}

	var plain bytes.Buffer
	var totalBytes int64
	for _, it := range items {
		nameBytes := []byte(it.name)
		var nameLen [4]byte
		binary.LittleEndian.PutUint32(nameLen[:], uint32(len(nameBytes)))
		plain.Write(nameLen[:])
		plain.Write(nameBytes)

		var dataLen [8]byte
		binary.LittleEndian.PutUint64(dataLen[:], uint64(len(it.data)))
		plain.Write(dataLen[:])

		sum := sha256.Sum256(it.data)
		plain.Write(sum[:])
		plain.Write(it.data)
		totalBytes += int64(len(it.data))
	}

	plainBytes := plain.Bytes()
	payloadHash := sha256.Sum256(plainBytes)

	hdr := PackageHeader{
		Version:         version,
		Model:           "Clova ON+",
		BuiltAt:         time.Now().UTC().Format(time.RFC3339),
		SSHDisabled:     sshDisabled,
		Parts:           []string{"dtb", "kernel", "initrd", "rootfs"},
		TotalPlainBytes: totalBytes,
		PayloadSHA256:   hex.EncodeToString(payloadHash[:]),
	}
	hdrJSON, err := json.Marshal(hdr)
	if err != nil {
		return nil, fmt.Errorf("marshal header: %w", err)
	}

	block, err := aes.NewCipher(deriveKey())
	if err != nil {
		return nil, fmt.Errorf("aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("aes gcm: %w", err)
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("nonce: %w", err)
	}

	aad := append([]byte(MagicHeader), hdrJSON...)
	ciphertext := gcm.Seal(nil, nonce, plainBytes, aad)

	f, err := os.Create(outPath)
	if err != nil {
		return nil, fmt.Errorf("create output: %w", err)
	}
	defer f.Close()

	if _, err := f.Write([]byte(MagicHeader)); err != nil {
		return nil, err
	}
	var hdrLen [4]byte
	binary.LittleEndian.PutUint32(hdrLen[:], uint32(len(hdrJSON)))
	if _, err := f.Write(hdrLen[:]); err != nil {
		return nil, err
	}
	if _, err := f.Write(hdrJSON); err != nil {
		return nil, err
	}
	if _, err := f.Write(nonce); err != nil {
		return nil, err
	}
	if _, err := f.Write(ciphertext); err != nil {
		return nil, err
	}
	return &hdr, nil
}

// InspectHeader reads only the header metadata of a .bin file quickly without decrypting the full payload.
func InspectHeader(path string) (*PackageHeader, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}

	magic := make([]byte, len(MagicHeader))
	if _, err := io.ReadFull(f, magic); err != nil {
		return nil, 0, errors.New("file terlalu pendek atau bukan format .bin Clova")
	}
	if string(magic) != MagicHeader {
		return nil, 0, errors.New("header file tidak valid (bukan firmware Clova ON+)")
	}

	var hdrLen uint32
	if err := binary.Read(f, binary.LittleEndian, &hdrLen); err != nil {
		return nil, 0, errors.New("gagal membaca panjang header")
	}
	if hdrLen == 0 || hdrLen > 65536 {
		return nil, 0, errors.New("ukuran header tidak valid")
	}
	hdrJSON := make([]byte, hdrLen)
	if _, err := io.ReadFull(f, hdrJSON); err != nil {
		return nil, 0, errors.New("gagal membaca metadata header")
	}
	var hdr PackageHeader
	if err := json.Unmarshal(hdrJSON, &hdr); err != nil {
		return nil, 0, fmt.Errorf("metadata header rusak: %w", err)
	}
	return &hdr, st.Size(), nil
}

// Unpack decrypts and verifies the entire .bin file strictly in memory (never writes unencrypted files to disk).
func Unpack(path string) (*FirmwareBundle, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("gagal membaca file firmware: %w", err)
	}
	if len(raw) < len(MagicHeader)+4+12+16 {
		return nil, errors.New("file firmware terlalu kecil atau rusak")
	}
	if string(raw[:len(MagicHeader)]) != MagicHeader {
		return nil, errors.New("file bukan format firmware Clova (.bin)")
	}

	pos := len(MagicHeader)
	hdrLen := int(binary.LittleEndian.Uint32(raw[pos : pos+4]))
	pos += 4
	if hdrLen <= 0 || hdrLen > 65536 || pos+hdrLen > len(raw) {
		return nil, errors.New("header firmware tidak valid")
	}
	hdrJSON := raw[pos : pos+hdrLen]
	pos += hdrLen

	var hdr PackageHeader
	if err := json.Unmarshal(hdrJSON, &hdr); err != nil {
		return nil, fmt.Errorf("metadata firmware rusak: %w", err)
	}

	block, err := aes.NewCipher(deriveKey())
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonceSize := gcm.NonceSize()
	if pos+nonceSize >= len(raw) {
		return nil, errors.New("file firmware terpotong")
	}
	nonce := raw[pos : pos+nonceSize]
	pos += nonceSize
	ciphertext := raw[pos:]

	aad := append([]byte(MagicHeader), hdrJSON...)
	plain, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, errors.New("verifikasi integritas gagal: file firmware telah dimodifikasi atau rusak")
	}

	gotPayloadHash := sha256.Sum256(plain)
	if hex.EncodeToString(gotPayloadHash[:]) != hdr.PayloadSHA256 {
		return nil, errors.New("checksum payload tidak cocok")
	}

	bundle := &FirmwareBundle{Header: hdr}
	r := bytes.NewReader(plain)
	for r.Len() > 0 {
		var nameLen uint32
		if err := binary.Read(r, binary.LittleEndian, &nameLen); err != nil {
			return nil, fmt.Errorf("format part rusak: %w", err)
		}
		if nameLen == 0 || nameLen > 64 {
			return nil, errors.New("nama part tidak valid")
		}
		nameBuf := make([]byte, nameLen)
		if _, err := io.ReadFull(r, nameBuf); err != nil {
			return nil, err
		}
		name := string(nameBuf)

		var dataLen uint64
		if err := binary.Read(r, binary.LittleEndian, &dataLen); err != nil {
			return nil, err
		}
		if dataLen == 0 || dataLen > 256*1024*1024 {
			return nil, fmt.Errorf("ukuran part %s tidak valid", name)
		}

		var wantSHA [32]byte
		if _, err := io.ReadFull(r, wantSHA[:]); err != nil {
			return nil, err
		}

		data := make([]byte, dataLen)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, err
		}
		gotSHA := sha256.Sum256(data)
		if !bytes.Equal(gotSHA[:], wantSHA[:]) {
			return nil, fmt.Errorf("checksum SHA-256 part %s tidak cocok", name)
		}

		switch name {
		case "dtb":
			bundle.DTB = data
		case "kernel":
			bundle.Kernel = data
		case "initrd":
			bundle.Initrd = data
		case "rootfs":
			bundle.Rootfs = data
		}
	}

	if len(bundle.DTB) == 0 || len(bundle.Kernel) == 0 || len(bundle.Initrd) == 0 || len(bundle.Rootfs) == 0 {
		return nil, errors.New("file firmware tidak lengkap (kurang salah satu komponen boot/rootfs)")
	}
	return bundle, nil
}
