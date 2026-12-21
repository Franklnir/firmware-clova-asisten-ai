import os, io, tarfile, hashlib

fw_dir = r'C:\Users\frank\Downloads\clova-xiaozhi-rust\firmware'
rootfs_path = os.path.join(fw_dir, 'clova-xiaozhi-v1.0-rootfs.tar.gz')
sha_path = os.path.join(fw_dir, 'SHA256SUMS.txt')

udhcpc_wrapper = """#!/bin/sh
# Smart DHCP wrapper for Clova ON+ (fixes Broadcom brcmfmac 'sending select ... no lease, failing')
# 1. Stop any lingering AP DHCP server (dnsmasq/udhcpd) so port 67/68 never collides on wlan0
for p in $(ps | grep -E '/opt/xiaozhi/bin/dnsmasq|/usr/sbin/dnsmasq|udhcpd' | grep -v grep | awk '{print $1}'); do
  kill -9 "$p" 2>/dev/null || true
done
# 2. Clear any stale AP IP (192.168.4.1) on wlan0 without tearing down WPA link
ip addr del 192.168.4.1/24 dev wlan0 2>/dev/null || true

has_sta_ip() {
  ip4=$(ip -4 addr show dev wlan0 2>/dev/null | awk '/inet / {print $2; exit}' | cut -d/ -f1)
  if [ -z "$ip4" ]; then
    ip4=$(ifconfig wlan0 2>/dev/null | awk '/inet addr:/ {sub("addr:","",$2); print $2; exit}')
  fi
  [ -n "$ip4" ] && [ "$ip4" != "192.168.4.1" ] && return 0
  return 1
}

# 3. Primary: BusyBox udhcpc WITH -B (broadcast replies) - fixes router unicast ACK drop
/bin/busybox udhcpc -B "$@"
if has_sta_ip; then
  exit 0
fi

# 4. Fallback 1: BusyBox udhcpc standard (in case a router rejects broadcast flag)
/bin/busybox udhcpc "$@"
if has_sta_ip; then
  exit 0
fi

# 5. Fallback 2: dhcpcd one-shot IPv4 (without touching wpa_supplicant)
if [ -x /usr/sbin/dhcpcd ]; then
  /usr/sbin/dhcpcd -4 -1 -t 8 --nohook wpa_supplicant wlan0 2>&1 || true
elif [ -x /sbin/dhcpcd ]; then
  /sbin/dhcpcd -4 -1 -t 8 --nohook wpa_supplicant wlan0 2>&1 || true
fi

if has_sta_ip; then
  if [ ! -s /tmp/resolv.conf ] || ! grep -q nameserver /tmp/resolv.conf 2>/dev/null; then
    echo 'nameserver 8.8.8.8' >> /tmp/resolv.conf
  fi
  exit 0
fi
exit 1
"""

with tarfile.open(rootfs_path, 'r:gz') as tf:
    s99_bytes = tf.extractfile('./etc/init.d/S99xiaozhi').read()

s99 = s99_bytes.decode('utf-8')
old_block = '''      kill_by_pattern "/opt/xiaozhi/bin/hostapd|clova-hostapd\\.conf"
      killall -9 wpa_supplicant dhcpcd udhcpc 2>/dev/null || true
      mkdir -p /tmp/dot-clova-wpa /var/run/wpa_supplicant
      : > "$WPALOG"
      ifconfig wlan0 0.0.0.0 2>/dev/null || true
      ifconfig wlan0 up 2>/dev/null || ip link set wlan0 up 2>/dev/null || true'''

new_block = '''      kill_by_pattern "/opt/xiaozhi/bin/hostapd|clova-hostapd\\.conf|/opt/xiaozhi/bin/dnsmasq|/usr/sbin/dnsmasq|udhcpd"
      killall -9 wpa_supplicant dhcpcd udhcpc dnsmasq udhcpd 2>/dev/null || true
      mkdir -p /tmp/dot-clova-wpa /var/run/wpa_supplicant
      : > "$WPALOG"
      ip addr flush dev wlan0 2>/dev/null || ifconfig wlan0 0.0.0.0 2>/dev/null || true
      ip link set wlan0 down 2>/dev/null || ifconfig wlan0 down 2>/dev/null || true
      iw dev wlan0 set type managed 2>/dev/null || true
      ip link set wlan0 up 2>/dev/null || ifconfig wlan0 up 2>/dev/null || true'''

assert old_block in s99, 'old_block not found in S99xiaozhi!'
s99_new = s99.replace(old_block, new_block, 1).replace('\r\n', '\n').encode('utf-8')
udhcpc_new = udhcpc_wrapper.replace('\r\n', '\n').encode('utf-8')

tmp_out = rootfs_path + '.tmp'
replaced_s99 = False
replaced_udhcpc = False

with tarfile.open(rootfs_path, 'r:gz') as zin, tarfile.open(tmp_out, 'w:gz', compresslevel=6) as zout:
    for m in zin.getmembers():
        if m.name in ('./etc/init.d/S99xiaozhi', 'etc/init.d/S99xiaozhi'):
            ti = tarfile.TarInfo(name=m.name)
            ti.size = len(s99_new)
            ti.mode = 0o755
            ti.uid = 0
            ti.gid = 0
            ti.mtime = m.mtime
            zout.addfile(ti, io.BytesIO(s99_new))
            replaced_s99 = True
        elif m.name in ('./sbin/udhcpc', 'sbin/udhcpc'):
            ti = tarfile.TarInfo(name=m.name)
            ti.type = tarfile.REGTYPE
            ti.size = len(udhcpc_new)
            ti.mode = 0o755
            ti.uid = 0
            ti.gid = 0
            ti.mtime = m.mtime
            zout.addfile(ti, io.BytesIO(udhcpc_new))
            replaced_udhcpc = True
        else:
            if m.isfile():
                zout.addfile(m, zin.extractfile(m))
            else:
                zout.addfile(m)

assert replaced_s99 and replaced_udhcpc, f'Replace failed: s99={replaced_s99}, udhcpc={replaced_udhcpc}'
os.replace(tmp_out, rootfs_path)

def sha256_file(path):
    h = hashlib.sha256()
    with open(path, 'rb') as f:
        for chunk in iter(lambda: f.read(1024*1024), b''):
            h.update(chunk)
    return h.hexdigest()

lines = []
with open(sha_path, 'r', encoding='utf-8') as f:
    for line in f:
        line = line.strip()
        if not line:
            continue
        parts = line.split()
        fname = parts[-1].lstrip('*')
        fpath = os.path.join(fw_dir, fname)
        if os.path.exists(fpath):
            h = sha256_file(fpath)
            lines.append(f'{h}  {fname}')
        else:
            lines.append(line)

with open(sha_path, 'w', encoding='utf-8', newline='\n') as f:
    f.write('\n'.join(lines) + '\n')

print('SUCCESS!')
print('Rootfs size:', os.path.getsize(rootfs_path))
for l in lines:
    print(l)
