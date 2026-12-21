#!/usr/bin/env python3
"""
Build single-file encrypted release firmware (.bin) + Cross-Platform 1-Click Installer
for Windows (x64), macOS (Apple Silicon & Intel), and Linux (x64 & arm64).
- NEVER modifies dev files in firmware/ or backups/
- Writes hardened rootfs using tarfile.GNU_FORMAT (zero PAX headers -> 100% BusyBox tar safe)
- Strips Dropbear SSH (S55dropbear) ONLY in the temporary release rootfs
- Verifies critical boot & runtime files before packing
- Outputs to C:\\Users\\frank\\Downloads\\Clova-Xiaozhi-Simple-Release\\
"""
import hashlib
import os
import shutil
import subprocess
import tarfile
import tempfile

BASE_DIR = os.path.dirname(os.path.abspath(__file__))
FW_DIR = os.path.join(BASE_DIR, "firmware")
INSTALLER_DIR = os.path.join(BASE_DIR, "simple-installer")
PACKBIN_EXE = os.path.join(INSTALLER_DIR, "packbin.exe")
ZADIG_SRC = os.path.join(BASE_DIR, "drivers", "zadig-2.9.exe")
RELEASE_DIR = os.path.abspath(os.path.join(BASE_DIR, "..", "Clova-Xiaozhi-Simple-Release"))

VERSION = "1.6.1"
DEV_DTB = os.path.join(FW_DIR, "clova-128m-final.dtb")
DEV_KERNEL = os.path.join(FW_DIR, "vmlinuz-6.12.32-current-meson64")
DEV_INITRD = os.path.join(FW_DIR, "initrd-clova-installer.cpio.gz")
DEV_ROOTFS = os.path.join(FW_DIR, "clova-xiaozhi-v1.0-rootfs.tar.gz")

STRIP_PATHS = {
    "etc/init.d/S55dropbear",
    "etc/init.d/S98xzyt",
    "usr/local/bin/xz-yt-agent",
    "etc/xiaozhi/yt_domain",
}

REQUIRED_ENTRIES = {
    "sbin/init",
    "etc/inittab",
    "etc/init.d/rcS",
    "etc/init.d/S99xiaozhi",
    "usr/local/bin/clova-agent",
    "usr/local/bin/clova-xiaozhi-rs",
}

BUILD_TARGETS = [
    ("windows", "amd64", "ClovaFlasher-Windows-x64.exe", "-s -w -H=windowsgui"),
    ("linux", "amd64", "ClovaFlasher-Linux-x64", "-s -w"),
    ("linux", "arm64", "ClovaFlasher-Linux-arm64", "-s -w"),
    ("darwin", "arm64", "ClovaFlasher-macOS-AppleSilicon", "-s -w"),
    ("darwin", "amd64", "ClovaFlasher-macOS-Intel", "-s -w"),
]


def sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def build_hardened_rootfs(src_tgz: str, dst_tgz: str) -> tuple[int, list[str]]:
    stripped = []
    seen = set()
    count = 0
    with tarfile.open(src_tgz, "r:gz") as tin, tarfile.open(
        dst_tgz, "w:gz", format=tarfile.GNU_FORMAT, compresslevel=6
    ) as tout:
        for member in tin.getmembers():
            norm = member.name.lstrip("./")
            if norm in STRIP_PATHS:
                stripped.append(member.name)
                continue
            member.pax_headers = {}
            seen.add(norm)
            fobj = tin.extractfile(member) if member.isfile() else None
            tout.addfile(member, fobj)
            count += 1

    missing = REQUIRED_ENTRIES - seen
    if missing:
        raise RuntimeError(f"Critical rootfs entries missing: {sorted(missing)}")

    # Verify zero PAX headers in output archive
    with tarfile.open(dst_tgz, "r:gz") as tcheck:
        pax_cnt = sum(1 for m in tcheck.getmembers() if m.pax_headers)
        if pax_cnt != 0:
            raise RuntimeError(f"Expected 0 PAX headers, got {pax_cnt}")
    return count, stripped


def build_all_flashers():
    print("[1/5] Cross-compiling ClovaFlasher for Windows, Linux, and macOS (pure Go, CGO_ENABLED=0)...")
    env_base = os.environ.copy()
    env_base["CGO_ENABLED"] = "0"

    subprocess.run(["go", "build", "-ldflags=-s -w", "-o", PACKBIN_EXE, "./cmd/packbin"],
                   cwd=INSTALLER_DIR, env={**env_base, "GOOS": "windows", "GOARCH": "amd64"}, check=True)

    os.makedirs(RELEASE_DIR, exist_ok=True)
    built_files = []
    for goos, goarch, out_name, ldflags in BUILD_TARGETS:
        out_path = os.path.join(RELEASE_DIR, out_name)
        env = {**env_base, "GOOS": goos, "GOARCH": goarch}
        subprocess.run(
            ["go", "build", f"-ldflags={ldflags}", "-o", out_path, "./cmd/flasher"],
            cwd=INSTALLER_DIR,
            env=env,
            check=True,
        )
        size_mb = os.path.getsize(out_path) / (1024 * 1024)
        print(f"      OK {out_name} ({size_mb:.2f} MB)")
        built_files.append(out_name)
    return built_files


def write_unix_launchers():
    mac_cmd = """#!/bin/bash
cd "$(dirname "$0")"
ARCH=$(uname -m)
if [ "$ARCH" = "arm64" ]; then
  BIN="./ClovaFlasher-macOS-AppleSilicon"
else
  BIN="./ClovaFlasher-macOS-Intel"
fi
chmod +x "$BIN" 2>/dev/null || true
if [ ! -f /opt/homebrew/lib/libusb-1.0.dylib ] && [ ! -f /usr/local/lib/libusb-1.0.dylib ] && [ ! -f ./libusb-1.0.dylib ]; then
  echo "libusb belum terpasang. Install dulu dengan: brew install libusb"
fi
echo "Meminta izin administrator (sudo) agar IP USB RNDIS bisa diatur otomatis..."
sudo "$BIN"
"""
    linux_sh = """#!/bin/bash
cd "$(dirname "$0")"
ARCH=$(uname -m)
if [ "$ARCH" = "aarch64" ] || [ "$ARCH" = "arm64" ]; then
  BIN="./ClovaFlasher-Linux-arm64"
else
  BIN="./ClovaFlasher-Linux-x64"
fi
chmod +x "$BIN" 2>/dev/null || true
echo "Menjalankan Clova ON+ Flasher dengan sudo (untuk akses USB & RNDIS)..."
sudo "$BIN"
"""
    with open(os.path.join(RELEASE_DIR, "Jalankan-macOS.command"), "w", encoding="utf-8", newline="\n") as f:
        f.write(mac_cmd)
    with open(os.path.join(RELEASE_DIR, "jalankan-linux.sh"), "w", encoding="utf-8", newline="\n") as f:
        f.write(linux_sh)


def main():
    for req in (DEV_DTB, DEV_KERNEL, DEV_INITRD, DEV_ROOTFS):
        if not os.path.isfile(req):
            raise FileNotFoundError(f"Missing required file: {req}")

    os.makedirs(RELEASE_DIR, exist_ok=True)
    os.makedirs(os.path.join(RELEASE_DIR, "drivers"), exist_ok=True)

    # Remove old Windows filename if present so folder stays tidy
    old_win = os.path.join(RELEASE_DIR, "ClovaFlasher.exe")
    if os.path.exists(old_win):
        os.remove(old_win)

    built_files = build_all_flashers()

    out_bin = os.path.join(RELEASE_DIR, f"clova-xiaozhi-v{VERSION}.bin")
    with tempfile.TemporaryDirectory(prefix="clova-release-") as tmp:
        hardened_rootfs = os.path.join(tmp, "rootfs-release-nossh.tar.gz")
        print("[2/5] Creating hardened release rootfs (GNU_FORMAT, 0 PAX headers, SSH disabled)...")
        count, stripped = build_hardened_rootfs(DEV_ROOTFS, hardened_rootfs)
        print(f"      Kept {count} entries; stripped: {stripped}")

        print(f"[3/5] Packing & encrypting single-file firmware -> {os.path.basename(out_bin)}...")
        subprocess.run(
            [
                PACKBIN_EXE,
                "-dtb", DEV_DTB,
                "-kernel", DEV_KERNEL,
                "-initrd", DEV_INITRD,
                "-rootfs", hardened_rootfs,
                "-version", VERSION,
                "-ssh-disabled=true",
                "-out", out_bin,
            ],
            check=True,
        )

    print("[4/5] Writing macOS/Linux launchers, Zadig driver, and CARA-PAKAI.txt...")
    write_unix_launchers()
    if os.path.isfile(ZADIG_SRC):
        shutil.copy2(ZADIG_SRC, os.path.join(RELEASE_DIR, "drivers", "zadig-2.9.exe"))

    guide = f"""=== CLOVA ON+ XIAOZHI — SIMPLE 1-KLIK FLASHER v{VERSION} (Windows / macOS / Linux) ===

1 File Firmware Utama (untuk semua OS):
- clova-xiaozhi-v{VERSION}.bin  (terenkripsi AES-256-GCM & terverifikasi SHA-256)

Cara Menjalankan:
[Windows]
  Klik kanan ClovaFlasher-Windows-x64.exe -> Run as Administrator.
  (Jika USB belum terdeteksi, install driver WinUSB 1B8E:C003 via drivers\\zadig-2.9.exe)

[macOS (Apple Silicon & Intel)]
  1. Pastikan libusb terpasang: brew install libusb
  2. Klik 2x Jalankan-macOS.command (atau jalankan di Terminal: bash Jalankan-macOS.command)

[Linux (x64 & ARM64)]
  Jalankan di Terminal: bash jalankan-linux.sh

Langkah Flash:
1. Colokkan kabel USB-A ke Clova ON+ hingga status di browser berubah hijau ("Siap flash!").
2. Klik tombol "Mulai Flash Firmware" dan tunggu hingga 100% selesai & terverifikasi.
3. PENTING: Setelah 100% selesai, CABUT KABEL USB DARI PC lalu colok Clova ke adaptor charger 5V biasa!
   (Jika tetap dicolok ke port USB PC, Clova akan kembali masuk mode U-Boot dengan lampu putih diam.)
4. Tunggu ~30 detik sampai lampu berubah ungu, sambungkan HP ke hotspot Clova-Xiaozhi-Setup -> http://192.168.4.1.
"""
    with open(os.path.join(RELEASE_DIR, "CARA-PAKAI.txt"), "w", encoding="utf-8") as f:
        f.write(guide)

    print("[5/5] Writing SHA256SUMS.txt...")
    all_sum_files = [f"clova-xiaozhi-v{VERSION}.bin"] + built_files
    with open(os.path.join(RELEASE_DIR, "SHA256SUMS.txt"), "w", encoding="utf-8") as f:
        for fn in all_sum_files:
            fp = os.path.join(RELEASE_DIR, fn)
            f.write(f"{sha256_file(fp)}  {fn}\n")

    print(f"DONE! Cross-platform release bundle ready at: {RELEASE_DIR}")


if __name__ == "__main__":
    main()
