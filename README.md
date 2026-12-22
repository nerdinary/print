# Samsung SCX-3400 Print & Scan Server

A small web app for an old Wi-Fi Samsung SCX-3400 printer/scanner. Instead of hunting for drivers on every device (or relying on Rosetta on macOS and the Samsung app on Android), drop this on a Linux box or Proxmox LXC and print or scan straight from a browser.

It also shares the printer over CUPS and exposes standard AirScan (eSCL) over mDNS, so macOS, iOS, Android, Windows, and Linux can print and scan natively without vendor drivers or Rosetta.

![Print interface](docs/screenshot-print.png)

![Scan interface](docs/screenshot-scan.png)

## What it does

**Printing**
- Drag and drop PDFs or images with a live preview
- Pick pages, copies, paper size, orientation, and scaling
- Live print job status and cancel button
- Works with native AirPrint and Android printing via CUPS

**Scanning**
- Quick flatbed preview with drag-to-crop
- Colour, grayscale, or B&W at 150 / 300 / 600 DPI
- Scan multiple pages, then rotate, reorder, or remove them
- Download as a single PDF or as PNG/JPG images
- Works natively with macOS Image Capture, Windows Scan, and Android Mopria Scan via built-in AirScan (eSCL)

**Built to sit idle**
- Single Go binary with the web UI compiled in, no internet required
- Shows live printer status and toner level
- Automatically cleans up uploaded and scanned files after 2 hours
- Talks directly to the scanner over port 9400 (SANE's `xerox_mfp` backend pauses for a second on every strip over TCP, turning a ~14s scan into ~80s)

## Setup

Install the host packages on Debian (e.g. a small Proxmox LXC):

```bash
apt-get install -y --no-install-recommends \
  cups cups-client cups-filters printer-driver-splix \
  avahi-daemon poppler-utils
```

Add the printer in CUPS using SpliX over port 9100 (the printer's built-in AirPrint/IPP endpoint silently drops jobs from CUPS):

```bash
lpadmin -p scx3400 -E \
  -v "socket://192.168.1.50:9100" \
  -m "drv:///splix-samsung.drv/scx3200.ppd" \
  -D "Samsung SCX-3400 (Proxy)" \
  -o printer-is-shared=true \
  -o printer-error-policy=retry-job \
  -o PageSize=A4
```

Point the app at your printer's IP on the host:

```bash
echo "PRINTER_IP=192.168.1.50" > /etc/default/print-appliance
```

Build and deploy (uses local `go`, or Docker if `go` isn't installed):

```bash
TARGET=root@192.168.1.100 ./deploy.sh
```

You can save `TARGET=root@192.168.1.100` in a local `.env.local` file (gitignored) and just run `./deploy.sh`.
