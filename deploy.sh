#!/usr/bin/env bash
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Optional local overrides (gitignored), e.g. TARGET=root@192.168.1.100
if [ -f "$DIR/.env.local" ]; then
  # shellcheck disable=SC1091
  source "$DIR/.env.local"
fi

if [ -z "${TARGET:-}" ]; then
  echo "Usage: TARGET=root@<appliance-ip> ./deploy.sh (or set TARGET in .env.local)" >&2
  exit 1
fi

BIN="$DIR/print-appliance"

# Find Go compiler (PATH, GO_BIN env, or Docker fallback)
GO_CMD="${GO_BIN:-}"
if [ -z "$GO_CMD" ]; then
  if command -v go >/dev/null 2>&1; then
    GO_CMD="go"
  fi
fi

echo "Building static Go binary (linux/amd64, CGO_ENABLED=0)..."
if [ -n "$GO_CMD" ]; then
  (cd "$DIR" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 "$GO_CMD" build -trimpath -ldflags="-s -w" -o "$BIN" .)
elif command -v docker >/dev/null 2>&1; then
  docker run --rm -v "$DIR:/src" -w /src -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH=amd64 golang:1.24-alpine \
    go build -trimpath -ldflags="-s -w" -o /src/print-appliance .
else
  echo "Error: neither 'go' nor 'docker' is available to build the binary." >&2
  exit 1
fi

ls -lh "$BIN"

echo "Deploying Print & Scan Appliance to ${TARGET}..."
ssh -o StrictHostKeyChecking=accept-new "$TARGET" 'mkdir -p /var/lib/print-appliance/uploads /var/lib/print-appliance/scans /etc/avahi/services'
scp "$BIN" "${TARGET}:/usr/local/bin/print-appliance.new"
scp "$DIR/avahi/scx3400-escl.service" "${TARGET}:/etc/avahi/services/scx3400-escl.service"
scp "$DIR/systemd/print-appliance.service" \
    "$DIR/systemd/print-appliance-cleanup.service" \
    "$DIR/systemd/print-appliance-cleanup.timer" \
    "${TARGET}:/etc/systemd/system/"

ssh "$TARGET" '
set -euo pipefail
chmod +x /usr/local/bin/print-appliance.new
mv /usr/local/bin/print-appliance.new /usr/local/bin/print-appliance

systemctl daemon-reload
systemctl enable --now print-appliance.service print-appliance-cleanup.timer
systemctl restart print-appliance.service
systemctl reload-or-restart avahi-daemon.service
sleep 1
systemctl is-active print-appliance.service cups.service avahi-daemon.service
'
echo "Deployed to ${TARGET}."
