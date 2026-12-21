# Third-Party Components & Licenses

**Clova Xiaozhi Edition v1.0** dan **Windows 64-bit Installer** menggabungkan kode sumber proyek ini dengan komponen sumber terbuka pihak ketiga. Berikut daftar lisensi dan atribusinya:

| Komponen | Peran | Lisensi | Sumber / Referensi |
|---|---|---|---|
| **Clova Xiaozhi Edition (`core-firmware/`, `windows-installer/`, `optional-integrations/`)** | Go voice client, LADSPA EQ, skrip sistem, Windows GUI Installer | MIT License | Repository ini |
| **Linux Kernel (`6.12.32-current-meson64`, Armbian Meson64)** | Kernel RAM-boot sementara untuk backup/flashing NAND & RNDIS gadget | GPL-2.0-only | https://kernel.org / https://armbian.com |
| **BusyBox** | Utilitas shell minimal pada RAM-boot initrd | GPL-2.0-only | https://busybox.net |
| **mtd-utils (`ubiattach`, `ubidetach`, `ubinfo`)** | Pengelolaan UBI/UBIFS NAND pada RAM-boot | GPL-2.0-only | https://linux-mtd.infradead.org |
| **Dropbear SSH** | Server SSH ringan (RAM-boot & opsional maintenance key-only) | MIT License | https://matt.ucc.asn.au/dropbear/ |
| **BlueZ (`5.66`)** | Bluetooth host stack untuk mode Bluetooth A2DP Speaker | GPL-2.0-or-later / LGPL-2.1-or-later | https://www.bluez.org |
| **BlueALSA (`4.0.0`)** | Bridge Bluetooth A2DP ke ALSA PCM | MIT License | https://github.com/arkq/bluez-alsa |
| **ALSA (`alsa-lib`, `aplay`, `arecord`)** | Subsistem audio Linux & LADSPA plugin host | LGPL-2.1-or-later / GPL-2.0-or-later | https://www.alsa-project.org |
| **microWakeWord & TensorFlow Lite C** | Deteksi wake word lokal ("Alexa") pada perangkat | Apache-2.0 | https://github.com/kahrendt/microWakeWord / https://www.tensorflow.org/lite |
| **libopus** | Codec audio Opus 16 kHz / 24 kHz | BSD-3-Clause | https://opus-codec.org |
| **libwdi / Zadig (`v1.5.1` / `zadig-2.9.exe`)** | Instalasi driver Microsoft WinUSB resmi untuk `1B8E:C003` di Windows 10/11 | LGPL-3.0 / GPL-3.0 | https://github.com/pbatard/libwdi |
| **Go Standard Library, `golang.org/x/crypto`, `golang.org/x/sys`** | Runtime Windows `.exe`, SSH client native, Win32/WinUSB syscalls | BSD-3-Clause | https://go.dev |
| **gorilla/websocket** | Klien WebSocket Xiaozhi / Tenclass | BSD-2-Clause | https://github.com/gorilla/websocket |

## Catatan Kepatuhan
- Seluruh komponen GPL/LGPL yang didistribusikan secara biner dalam paket rilis (kernel Linux 6.12.32, BusyBox, Dropbear, BlueZ, Zadig/libwdi) digunakan tanpa perubahan tertutup; kode sumber upstream tersedia melalui tautan resmi di atas.
- Firmware publik tidak menyertakan kunci privat, token layanan pihak ketiga, maupun data pribadi pengguna.
