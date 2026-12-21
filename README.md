# Samsung SCX-3400 Print & Scan Appliance

A self-contained, offline-first Go web appliance and CUPS print proxy for a legacy Wi-Fi **Samsung SCX-3400 Series** multi-function printer. Built to run on a lightweight Linux host or Proxmox LXC and stay reliable even after sitting idle for months.

![Print interface](docs/screenshot-print.png)

![Scan interface with flatbed preview and drag-to-crop](docs/screenshot-scan.png)

## Features

- **Printing (Web UI + AirPrint / Android Mopria):**
  - Drag-and-drop PDFs and images (PNG, JPG, WebP, TIFF, BMP, GIF) with EXIF auto-orientation and transparent-to-white flattening.
  - Server-side `pdftoppm` document preview and page thumbnail strip (100% offline, no external CDNs).
  - Page selection (`all`, custom ranges like `1-3, 5`, or click thumbnails), copies, scaling (`fit`, `fill`, `actual`), orientation (`auto`, `portrait`, `landscape`), and paper size (`A4` / `Letter`).
  - Live CUPS job progress, error reporting, and job cancellation.
  - Shared CUPS queue advertising **AirPrint (URF 1.4)** and **Mopria 1.3** (`application/pdf`, `image/pwg-raster`, `image/urf`) over Avahi mDNS so macOS, iOS, Android, Windows, and Linux print natively without vendor drivers or Rosetta.
- **Scanning (Web UI, native Go TCP `9400` client):**
  - Pure-Go implementation of the Samsung/Xerox MFP TCP scanning protocol (`scanner.go`) directly against port `9400` — avoids SANE `xerox_mfp-tcp`'s 1-second-per-band read timeout bug (~14 s vs ~82 s for a 300 DPI colour A4 scan, with zero SANE dependency).
  - **Flatbed preview + drag-to-crop:** quick 75 DPI preview with mouse/touch crop box, passing hardware crop coordinates directly to `SET_WINDOW`.
  - Colour, Grayscale, and B&W (Lineart) modes at 150 / 300 / 600 DPI (A4 or full glass).
  - Multi-page scan sessions with rotate, drag-and-drop or button reorder, delete, full-screen preview lightbox, and export as a combined multi-page **PDF** (pure-Go PDF writer) or **PNG/JPG** (single file or ZIP archive).
- **Appliance Hardening:**
  - Single static `CGO_ENABLED=0` Go binary (~8 MB, ~6–9 MB idle RSS) with all HTML/CSS/JS embedded via `//go:embed`.
  - Live printer availability and black toner level polled from SyncThru (`home.json`).
  - Automatic 2-hour temporary file cleanup (in-process loop + `systemd` hourly timer).
  - Automatic `systemd` service recovery (`Restart=always`, `After=network-online.target`) and CUPS `ErrorPolicy retry-job`.
  - Fully functional without internet access.

## Project Layout

- `main.go` — HTTP server, embedded UI, SyncThru status poller, CUPS job & upload handlers, scan session endpoints, temp cleanup.
- `media.go` — EXIF orientation, image normalization/thumbnails/rotation, image-to-sheet layout, pure-Go JPEG-to-PDF generator.
- `scanner.go` — Native pure-Go Samsung/Xerox MFP TCP (`9400`) flatbed scanner client with hardware crop support.
- `web/` — Offline responsive HTML, CSS, and vanilla JS frontend (embedded into the binary).
- `systemd/` — Unit files for `print-appliance.service` and `print-appliance-cleanup.timer`.
- `deploy.sh` — Builds static `linux/amd64` binary (using local `go` or Docker fallback) and deploys to the target host.

## Host Setup (Debian / Proxmox LXC)

Install CUPS, SpliX, Avahi, and Poppler (no Python or SANE required):

```bash
apt-get install -y --no-install-recommends \
  cups cups-client cups-filters printer-driver-splix \
  avahi-daemon poppler-utils
```

Configure the CUPS queue using SpliX over raw TCP port `9100` (the SCX-3400's 2014 IPP/URF firmware silently drops CUPS `everywhere` jobs):

```bash
lpadmin -p scx3400 -E \
  -v "socket://192.168.1.50:9100" \
  -m "drv:///splix-samsung.drv/scx3200.ppd" \
  -D "Samsung SCX-3400 (Proxy)" \
  -o printer-is-shared=true \
  -o printer-error-policy=retry-job \
  -o PageSize=A4
```

Set your printer's IP on the host via `/etc/default/print-appliance`:

```bash
echo "PRINTER_IP=192.168.1.50" > /etc/default/print-appliance
```

## Build & Deploy

```bash
TARGET=root@192.168.1.100 ./deploy.sh
```

You can also place `TARGET=root@<appliance-ip>` in a local `.env.local` file (gitignored) and run `./deploy.sh` directly.
