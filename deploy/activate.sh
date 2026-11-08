#!/usr/bin/env bash
set -Eeuo pipefail

app=${1:?Usage: activate.sh APP RELEASE}
release=${2:?Usage: activate.sh APP RELEASE}
[[ "$app" == sosal-bot || "$app" == ban-dislike-bot ]]
[[ "$release" =~ ^[0-9]+-[0-9]+$ ]]
cd "/opt/$app"

# Each upload has its own directory; current changes only after verification.
cd "releases/$release"
sha256sum --check --strict SHA256SUMS
chmod 755 "$app"
if [[ "$app" == sosal-bot ]]; then
    chmod 755 migrate
fi
cd ../..
previous=$(readlink current || true)
ln -sfnT "releases/$release" current.new
mv -Tf current.new current

if sudo -n systemctl restart "$app"; then
    sleep 8
    if systemctl is-active --quiet "$app" &&
        [[ $(systemctl show "$app" -p NRestarts --value) == 0 ]]; then
        systemctl status "$app" --no-pager
        exit 0
    fi
fi

systemctl status "$app" --no-pager || true
if [[ -n "$previous" ]]; then
    ln -sfnT "$previous" current.new
    mv -Tf current.new current
    sudo -n systemctl restart "$app"
fi
# Code rolls back; SQLite schema changes require a separate recovery decision.
exit 1
