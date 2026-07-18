#!/usr/bin/env bash
set -euo pipefail

APP_DIR=/opt/wa-gateway
APP_USER=wa-gateway

if [[ $EUID -ne 0 ]]; then
  echo "Run as root: sudo bash scripts/install-ubuntu.sh"
  exit 1
fi

id "$APP_USER" >/dev/null 2>&1 || useradd --system --home "$APP_DIR" --shell /usr/sbin/nologin "$APP_USER"
mkdir -p "$APP_DIR"

if [[ ! -f bin/wa-gateway ]]; then
  echo "Build first with: make build"
  exit 1
fi

install -m 0755 bin/wa-gateway "$APP_DIR/wa-gateway"
[[ -f "$APP_DIR/.env" ]] || install -m 0640 .env.example "$APP_DIR/.env"
install -m 0644 deploy/wa-gateway.service /etc/systemd/system/wa-gateway.service
chown -R "$APP_USER:$APP_USER" "$APP_DIR"

systemctl daemon-reload
systemctl enable wa-gateway

echo "Edit $APP_DIR/.env, then run: systemctl restart wa-gateway"
