import hashlib
import io
import os
import shutil
import tarfile

src_tar = r"C:\Users\frank\Downloads\clova-xiaozhi-rust\firmware\clova-xiaozhi-v1.0-rootfs.tar.gz"
tmp_tar = src_tar + ".tmp"
agent_bin = r"C:\Users\frank\Downloads\clova-xiaozhi-rust\clova-agent\clova-agent-arm64"
win_fw_dir = r"C:\Users\frank\Downloads\Clova-Xiaozhi-v1.0-Windows-x64\Clova-Xiaozhi-v1.0-Windows-x64\firmware"

with open(agent_bin, "rb") as f:
    hdr = f.read(20)
assert hdr[:4] == b"\x7fELF" and hdr[4] == 2 and hdr[18:20] == b"\xb7\x00", f"Not ELF64 AArch64: {hdr[:20].hex()}"

agent_size = os.path.getsize(agent_bin)

def patch_s99(raw: bytes) -> bytes:
    s = raw.decode("utf-8", "replace").replace("\r\n", "\n")

    # 1. Replace ensure_mdns() with no-op (clova-agent now serves offline-only :80 portal, no heavy :8080 dashboard)
    old_mdns = """ensure_mdns() {
  if [ -x /usr/local/bin/clova-mdns ] && ! pidof clova-mdns >/dev/null 2>&1; then
    /usr/local/bin/clova-mdns -iface wlan0 -host clova.local -captive :80 -target http://192.168.4.1:8080/ >/tmp/clova-mdns.log 2>&1 &
  fi
}"""
    new_mdns = """ensure_mdns() {
  killall clova-mdns 2>/dev/null || true
}"""
    if old_mdns in s:
        s = s.replace(old_mdns, new_mdns, 1)

    # 2. Ensure clova-agent starts with -portal :80
    old_agent = """ensure_agent() {
  if [ -x /usr/local/bin/clova-agent ] && ! pidof clova-agent >/dev/null 2>&1; then
    /usr/local/bin/clova-agent -iface wlan0 >> /tmp/clova-agent.log 2>&1 &
  fi
}"""
    new_agent = """ensure_agent() {
  if [ -x /usr/local/bin/clova-agent ] && ! pidof clova-agent >/dev/null 2>&1; then
    /usr/local/bin/clova-agent -iface wlan0 -portal :80 >> /tmp/clova-agent.log 2>&1 &
  fi
}"""
    if old_agent in s:
        s = s.replace(old_agent, new_agent, 1)

    # 3. Clean duplicate ensure_agent lines
    s = s.replace("    ensure_agent\n  ensure_agent\n", "    ensure_agent\n")

    # 4. Pre-scan Wi-Fi ONLY right before starting hostapd (NOT inside try_wifi_connect_with_timeout, which slowed connecting!)
    old_prescan_in_try = (
        '    # Pre-scan Wi-Fi while wlan0 is still in STA mode for offline portal Scan Wi-Fi\n'
        '  (iw dev wlan0 scan 2>/dev/null || iwlist wlan0 scan 2>/dev/null) > /tmp/wifi_scan_cache.txt || true\n'
    )
    if old_prescan_in_try in s:
        s = s.replace(old_prescan_in_try, '', 1)

    old_ap_kill = '  killall -9 wpa_supplicant dhcpcd udhcpc 2>/dev/null || true\n  rm -f "$AP_HOSTAPD_PID"'
    new_ap_kill = (
        '  (iw dev wlan0 scan 2>/dev/null || iwlist wlan0 scan 2>/dev/null) > /tmp/wifi_scan_cache.txt || true\n'
        '  killall -9 wpa_supplicant dhcpcd udhcpc 2>/dev/null || true\n'
        '  rm -f "$AP_HOSTAPD_PID"'
    )
    if "wifi_scan_cache.txt" not in s and old_ap_kill in s:
        s = s.replace(old_ap_kill, new_ap_kill, 1)

    # 4b. Speed up udhcpc so connecting after Save is snappy ("sat-set")
    s = s.replace('udhcpc -B -i wlan0 -n -q -t 8 -T 2', 'udhcpc -B -i wlan0 -n -q -t 5 -T 1')

    # 4c. Sync NTP in background when Wi-Fi connects so TLS certs validate cleanly
    if "ntpdate -u" not in s and 'echo "=== [SUPERVISOR] WIFI CONNECTED' in s:
        s = s.replace(
            '  echo "=== [SUPERVISOR] WIFI CONNECTED (ip=$CUR_IP) ===" >> "$LOGFILE"\n',
            '  echo "=== [SUPERVISOR] WIFI CONNECTED (ip=$CUR_IP) ===" >> "$LOGFILE"\n'
            '  (ntpdate -u -t 4 time.cloudflare.com >/dev/null 2>&1 || ntpdate -u -t 4 time.google.com >/dev/null 2>&1 || true) &\n',
            1,
        )

    # 5. Start clova-agent immediately at boot (before 90s Wi-Fi timeout) so hardware buttons & 3x reset work immediately
    marker_boot = "  # 1) Try to connect to saved Wi-Fi for up to 90 seconds (1.5 min)\n"
    if "ensure_agent\n  # 1) Try to connect" not in s and marker_boot in s:
        s = s.replace(marker_boot, "  ensure_agent\n" + marker_boot, 1)

    # 6. Route play_prompt() through ALSA softvol (Softmaster) respecting /etc/xiaozhi/volume (default 45%)
    old_play = """play_prompt() {
  wav="$1"
  [ -f "$wav" ] || return 0
  enable_speaker_amp
  /usr/bin/aplay -q -D plughw:0,0 "$wav" >/dev/null 2>&1 \\
    || /usr/bin/aplay -q -D default "$wav" >/dev/null 2>&1 || true
}"""
    new_play = """apply_saved_volume() {
  VOL=45
  if [ -f /etc/xiaozhi/volume ]; then
    RV=$(cat /etc/xiaozhi/volume 2>/dev/null | tr -cd '0-9')
    [ -n "$RV" ] && [ "$RV" -ge 0 ] && [ "$RV" -le 100 ] && VOL="$RV"
  else
    mkdir -p /etc/xiaozhi
    echo "$VOL" > /etc/xiaozhi/volume
  fi
  amixer -q sset Softmaster "${VOL}%" 2>/dev/null \\
    || amixer -q sset Master "${VOL}%" 2>/dev/null || true
}

play_prompt() {
  wav="$1"
  [ -f "$wav" ] || return 0
  enable_speaker_amp
  apply_saved_volume
  /usr/bin/aplay -q -D plug:softvol "$wav" >/dev/null 2>&1 \\
    || /usr/bin/aplay -q -D plughw:0,0 "$wav" >/dev/null 2>&1 \\
    || /usr/bin/aplay -q -D default "$wav" >/dev/null 2>&1 || true
}"""
    if old_play in s:
        s = s.replace(old_play, new_play, 1)

    # 7. Ensure S99xiaozhi stop also kills hostapd/dnsmasq/udhcpd/aplay so saving Wi-Fi cleanly leaves hotspot mode
    old_stop = """    cleanup_children
    /usr/local/bin/clova-led off"""
    new_stop = """    kill_by_pattern "/opt/xiaozhi/bin/hostapd|/usr/sbin/hostapd|clova-hostapd\\.conf|/opt/xiaozhi/bin/dnsmasq|/usr/sbin/dnsmasq|udhcpd"
    killall -9 wpa_supplicant dhcpcd udhcpc aplay 2>/dev/null || true
    cleanup_children
    /usr/local/bin/clova-led off"""
    if old_stop in s:
        s = s.replace(old_stop, new_stop, 1)

    # 8. Clearer LED + status JSON when connecting & connected
    old_online_block = """  # 3) ONLINE -> Pure wlan0 STA (NO wlan1 AP interference!), start clova-mdns (mDNS + UI + MCP bridge), play "Wi-Fi connected.", launch Rust client!
  kill_by_pattern "/opt/xiaozhi/bin/hostapd|clova-hostapd\\.conf|/opt/xiaozhi/bin/dnsmasq|/usr/sbin/dnsmasq|udhcpd"
  ensure_mdns
  ensure_agent
  play_prompt "$WAV_ONLINE"
  warmup_alsa_pdm"""
    new_online_block = """  # 3) ONLINE -> Pure wlan0 STA (NO wlan1 AP interference!), green LED, clear status JSON, play "Wi-Fi connected." at saved volume, launch Rust client!
  kill_by_pattern "/opt/xiaozhi/bin/hostapd|/usr/sbin/hostapd|clova-hostapd\\.conf|/opt/xiaozhi/bin/dnsmasq|/usr/sbin/dnsmasq|udhcpd"
  CUR_IP=$(ip -4 addr show dev wlan0 2>/dev/null | awk '/inet / {print $2; exit}' | cut -d/ -f1)
  printf '{"state":"connected","message":"Wi-Fi tersambung! IP: %s"}\\n' "$CUR_IP" > /tmp/wifi_connect_status.json
  /usr/local/bin/clova-led green
  echo "=== [SUPERVISOR] WIFI CONNECTED (ip=$CUR_IP) ===" >> "$LOGFILE"
  ensure_mdns
  ensure_agent
  play_prompt "$WAV_ONLINE"
  warmup_alsa_pdm"""
    if old_online_block in s:
        s = s.replace(old_online_block, new_online_block, 1)

    # 9. Write connecting status before attempting Wi-Fi
    old_try_start = "    /usr/local/bin/clova-led yellow\n"
    if "wifi_connect_status.json" not in s and old_try_start in s:
        s = s.replace(
            old_try_start,
            old_try_start + '  printf \'{"state":"connecting","message":"Menyambung ke Wi-Fi tersimpan..."}\\n\' > /tmp/wifi_connect_status.json\n',
            1,
        )

    # 10. Mirror diagnose_wifi_error into /tmp/wifi_connect_status.json as state="error" so portal shows red error cleanly
    old_wrong = '    echo "Password Wi-Fi salah! Silakan periksa kembali password Wi-Fi kamu." > "$LASTERR"'
    new_wrong = (
        '    ERRMSG="Password Wi-Fi salah! Silakan ulangi masukkan password Wi-Fi."\n'
        '    echo "$ERRMSG" > "$LASTERR"\n'
        '    printf \'{"state":"error","message":"%s"}\\n\' "$ERRMSG" > /tmp/wifi_connect_status.json'
    )
    if old_wrong in s:
        s = s.replace(old_wrong, new_wrong, 1)

    old_dhcp_err = '    echo "Wi-Fi tersambung tapi router tidak memberikan IP (DHCP gagal)." > "$LASTERR"'
    new_dhcp_err = (
        '    ERRMSG="Wi-Fi tersambung tapi router tidak memberikan IP (DHCP gagal). Silakan coba lagi."\n'
        '    echo "$ERRMSG" > "$LASTERR"\n'
        '    printf \'{"state":"error","message":"%s"}\\n\' "$ERRMSG" > /tmp/wifi_connect_status.json'
    )
    if old_dhcp_err in s:
        s = s.replace(old_dhcp_err, new_dhcp_err, 1)

    old_timeout_err = '    echo "Jaringan Wi-Fi tidak ditemukan atau gagal tersambung selama 90 detik (pastikan Wi-Fi 2.4 GHz aktif dan password benar)." > "$LASTERR"'
    new_timeout_err = (
        '    ERRMSG="Gagal tersambung ke Wi-Fi. Pastikan nama Wi-Fi 2.4 GHz & password benar, lalu ulangi."\n'
        '    echo "$ERRMSG" > "$LASTERR"\n'
        '    printf \'{"state":"error","message":"%s"}\\n\' "$ERRMSG" > /tmp/wifi_connect_status.json'
    )
    if old_timeout_err in s:
        s = s.replace(old_timeout_err, new_timeout_err, 1)

    # 11. Quick internet reachability check after DHCP succeeds before declaring online
    old_ok_ret = """        rm -f "$LASTERR"
        return 0"""
    new_ok_ret = """        # Quick internet check (non-blocking retry up to ~4s)
        if ping -c 1 -W 2 1.1.1.1 >/dev/null 2>&1 || ping -c 1 -W 2 8.8.8.8 >/dev/null 2>&1; then
          INET_NOTE="internet aktif"
        else
          INET_NOTE="Wi-Fi tersambung (cek koneksi internet router)"
        fi
        CUR_IP=$(ip -4 addr show dev wlan0 2>/dev/null | awk '/inet / {print $2; exit}' | cut -d/ -f1)
        printf '{"state":"connected","message":"Berhasil! Wi-Fi & %s (IP: %s)"}\\n' "$INET_NOTE" "$CUR_IP" > /tmp/wifi_connect_status.json
        rm -f "$LASTERR"
        return 0"""
    if "INET_NOTE=" not in s and old_ok_ret in s:
        s = s.replace(old_ok_ret, new_ok_ret, 1)

    # 12. Adopt MNIROY-ClovaON's proven Wi-Fi AP/captive portal config (fast redirect, clean single-radio AP)
    old_hostapd_conf = """write_open_hostapd_conf() {
  cat > "$AP_CONF" <<EOF
interface=wlan0
driver=nl80211
ctrl_interface=/var/run/hostapd
ssid=${AP_SSID}
hw_mode=g
channel=6
auth_algs=1
wmm_enabled=1
ignore_broadcast_ssid=0
EOF
}"""
    new_hostapd_conf = """write_open_hostapd_conf() {
  cat > "$AP_CONF" <<EOF
interface=wlan0
driver=nl80211
ssid=${AP_SSID}
hw_mode=g
channel=6
wmm_enabled=0
macaddr_acl=0
auth_algs=1
ignore_broadcast_ssid=0
EOF
}"""
    if old_hostapd_conf in s:
        s = s.replace(old_hostapd_conf, new_hostapd_conf, 1)

    old_dnsmasq_cmd = """  DNSMASQ_BIN=/opt/xiaozhi/bin/dnsmasq
  [ -x "$DNSMASQ_BIN" ] || DNSMASQ_BIN=/usr/sbin/dnsmasq
  "$DNSMASQ_BIN" \\"""
    new_dnsmasq_cmd = """  /usr/sbin/dnsmasq \\"""
    if old_dnsmasq_cmd in s:
        s = s.replace(old_dnsmasq_cmd, new_dnsmasq_cmd, 1)

    old_hostapd_launch = (
        '  HOSTAPD_BIN=/opt/xiaozhi/bin/hostapd\n'
        '  [ -x "$HOSTAPD_BIN" ] || HOSTAPD_BIN=/usr/sbin/hostapd\n'
        '  if "$HOSTAPD_BIN" -B -P "$AP_HOSTAPD_PID" "$AP_CONF" >> "$APLOG" 2>&1; then'
    )
    new_hostapd_launch = '  if /usr/sbin/hostapd -B -P "$AP_HOSTAPD_PID" "$AP_CONF" >> "$APLOG" 2>&1; then'
    if old_hostapd_launch in s:
        s = s.replace(old_hostapd_launch, new_hostapd_launch, 1)

    # Deduplicate repeated kill_by_pattern blocks inside stop)
    dup_block = (
        '    kill_by_pattern "/opt/xiaozhi/bin/hostapd|/usr/sbin/hostapd|clova-hostapd\\.conf|/opt/xiaozhi/bin/dnsmasq|/usr/sbin/dnsmasq|udhcpd"\n'
        '    killall -9 wpa_supplicant dhcpcd udhcpc aplay 2>/dev/null || true\n'
    )
    while dup_block + dup_block in s:
        s = s.replace(dup_block + dup_block, dup_block)

    return s.encode("utf-8")

replaced_agent = False
replaced_s99 = False
replaced_ca = False
replaced_wav = False
ca_bundle_path = r"C:\Users\frank\Downloads\clova-xiaozhi-rust\clova-agent\ca_bundle.pem"
ca_bytes = open(ca_bundle_path, "rb").read()
short_wav_path = r"C:\Users\frank\Downloads\clova-xiaozhi-rust\clova-agent\xiaozhi-offline-setup-short.wav"
short_wav_bytes = open(short_wav_path, "rb").read()

with tarfile.open(src_tar, "r:gz") as tin, tarfile.open(tmp_tar, "w:gz", compresslevel=6) as tout:
    for m in tin.getmembers():
        # Strip legacy YouTube poller (had hardcoded domain & raced with clova-agent WSS audio)
        if m.name in (
            "./etc/init.d/S98xzyt", "etc/init.d/S98xzyt",
            "./usr/local/bin/xz-yt-agent", "usr/local/bin/xz-yt-agent",
            "./etc/xiaozhi/yt_domain", "etc/xiaozhi/yt_domain",
        ):
            continue
        if m.name in ("./usr/local/bin/clova-agent", "usr/local/bin/clova-agent"):
            ti = tarfile.TarInfo(name=m.name)
            ti.size = agent_size
            ti.mode = 0o755
            ti.uid = 0
            ti.gid = 0
            ti.uname = "root"
            ti.gname = "root"
            ti.mtime = int(os.path.getmtime(agent_bin))
            with open(agent_bin, "rb") as af:
                tout.addfile(ti, af)
            replaced_agent = True
        elif m.name in ("./etc/ssl/certs/ca-certificates.crt", "etc/ssl/certs/ca-certificates.crt"):
            ti = tarfile.TarInfo(name=m.name)
            ti.size = len(ca_bytes)
            ti.mode = 0o644
            ti.uid = 0
            ti.gid = 0
            ti.uname = "root"
            ti.gname = "root"
            ti.mtime = int(os.path.getmtime(ca_bundle_path))
            tout.addfile(ti, io.BytesIO(ca_bytes))
            replaced_ca = True
        elif m.name in ("./usr/local/share/xiaozhi-offline-setup.wav", "usr/local/share/xiaozhi-offline-setup.wav"):
            ti = tarfile.TarInfo(name=m.name)
            ti.size = len(short_wav_bytes)
            ti.mode = 0o644
            ti.uid = 0
            ti.gid = 0
            ti.uname = "root"
            ti.gname = "root"
            ti.mtime = int(os.path.getmtime(short_wav_path))
            tout.addfile(ti, io.BytesIO(short_wav_bytes))
            replaced_wav = True
        elif m.name in ("./etc/init.d/S99xiaozhi", "etc/init.d/S99xiaozhi"):
            orig = tin.extractfile(m).read()
            patched = patch_s99(orig)
            ti = tarfile.TarInfo(name=m.name)
            ti.size = len(patched)
            ti.mode = 0o755
            ti.uid = 0
            ti.gid = 0
            ti.uname = "root"
            ti.gname = "root"
            ti.mtime = int(os.path.getmtime(agent_bin))
            tout.addfile(ti, io.BytesIO(patched))
            replaced_s99 = True
        else:
            if m.isfile():
                fobj = tin.extractfile(m)
                tout.addfile(m, fobj)
            else:
                tout.addfile(m)

assert replaced_agent and replaced_s99 and replaced_ca and replaced_wav, f"Missing entries: agent={replaced_agent} s99={replaced_s99} ca={replaced_ca} wav={replaced_wav}"
os.replace(tmp_tar, src_tar)

def sha256_file(p):
    h = hashlib.sha256()
    with open(p, "rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()

new_sha = sha256_file(src_tar)
new_size = os.path.getsize(src_tar)

win_tar = os.path.join(win_fw_dir, "clova-xiaozhi-v1.0-rootfs.tar.gz")
shutil.copy2(src_tar, win_tar)
assert sha256_file(win_tar) == new_sha, "Sync SHA mismatch!"

for fw_dir in (os.path.dirname(src_tar), win_fw_dir):
    sum_path = os.path.join(fw_dir, "SHA256SUMS.txt")
    seen = set()
    lines = []
    if os.path.exists(sum_path):
        with open(sum_path, "r", encoding="utf-8") as f:
            for ln in f:
                if "clova-xiaozhi-v1.0-rootfs.tar.gz" in ln:
                    if "rootfs" not in seen:
                        lines.append(f"{new_sha}  clova-xiaozhi-v1.0-rootfs.tar.gz\n")
                        seen.add("rootfs")
                elif ln.strip():
                    lines.append(ln if ln.endswith("\n") else ln + "\n")
    if "rootfs" not in seen:
        lines.append(f"{new_sha}  clova-xiaozhi-v1.0-rootfs.tar.gz\n")
    with open(sum_path, "w", encoding="utf-8", newline="\n") as f:
        f.writelines(lines)

print(f"REPACK_OK size={new_size} sha256={new_sha} agent_size={agent_size}")
