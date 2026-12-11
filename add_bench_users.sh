#!/bin/bash
set -e

# Configuration (defaults can be overridden via environment variables or arguments)
SERVER_HOST="${1:-${HOST:-192.168.86.120:8080}}"
ADMIN_EMAIL="${ADMIN_EMAIL:-rex@aol.com}"
ADMIN_PASS="${ADMIN_PASS:-admin}"
BOT_COUNT="${BOT_COUNT:-50}"
BOT_PASS="${BOT_PASS:-password}"

echo "Creating ${BOT_COUNT} bench bots on ${SERVER_HOST} using admin ${ADMIN_EMAIL}..."

go run ./cmd/admin-cli \
  -host "${SERVER_HOST}" \
  -admin "${ADMIN_EMAIL}" \
  -pass "${ADMIN_PASS}" \
  -count "${BOT_COUNT}" \
  -new-pass "${BOT_PASS}" \
  -new-role user

echo "Done creating ${BOT_COUNT} bench bots."
