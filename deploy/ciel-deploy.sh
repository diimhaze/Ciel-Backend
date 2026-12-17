#!/usr/bin/env bash
set -euo pipefail
SRC=/opt/ciel-src
if [ ! -d "$SRC/.git" ]; then
  git clone --depth 1 --branch main "${CIEL_REPOSITORY_URL:?Set CIEL_REPOSITORY_URL}" "$SRC"
fi
git -C "$SRC" fetch --depth 1 origin main
git -C "$SRC" reset --hard FETCH_HEAD
echo "deploying $(git -C "$SRC" log -1 --format='%h %s')"
DOMAIN="$(cat /etc/ciel-domain)" bash "$SRC/server/deploy/setup.sh"
