#!/usr/bin/env bash
# Exercise the real activation script with fake systemd, without touching /opt.
set -Eeuo pipefail
script=$(realpath "${1:-deploy/activate.sh}")
export DEPLOY_TEST_ROOT
DEPLOY_TEST_ROOT=$(mktemp -d)
trap 'rm -rf "$DEPLOY_TEST_ROOT"' EXIT
cd() {
    if [[ "$1" == /opt/* ]]; then
        builtin cd "$DEPLOY_TEST_ROOT/${1##*/}"
    else
        builtin cd "$@"
    fi
}
sudo() {
    shift # -n
    "$@"
}
sleep() { :; }
systemctl() {
    case "$1" in
        restart) [[ $(cat current/"$2") != broken ]];;
        is-active) [[ $(cat current/ban-dislike-bot) != crash-loop ]];;
        show) echo 0;;
        status) :;;
        *) return 1;;
    esac
}
export -f cd sudo sleep systemctl
app_dir="$DEPLOY_TEST_ROOT/ban-dislike-bot"
mkdir -p "$app_dir/releases/1-1" "$app_dir/releases/2-1"
printf old > "$app_dir/releases/1-1/ban-dislike-bot"
ln -s releases/1-1 "$app_dir/current"
ln -s releases/interrupted "$app_dir/current.new"
builtin cd "$app_dir/releases/2-1"
printf new > ban-dislike-bot
sha256sum ban-dislike-bot > SHA256SUMS
bash "$script" ban-dislike-bot 2-1
[[ $(readlink "$app_dir/current") == releases/2-1 ]]

for content in broken crash-loop; do
    ln -sfn releases/1-1 "$app_dir/current"
    printf '%s' "$content" > ban-dislike-bot
    sha256sum ban-dislike-bot > SHA256SUMS
    if bash "$script" ban-dislike-bot 2-1; then
        echo "Expected activation failure for $content" >&2
        exit 1
    fi
    [[ $(readlink "$app_dir/current") == releases/1-1 ]]
done

printf tampered > ban-dislike-bot
if bash "$script" ban-dislike-bot 2-1; then
    echo 'Expected checksum failure' >&2
    exit 1
fi
[[ $(readlink "$app_dir/current") == releases/1-1 ]]
echo 'Activation, rollback, and checksum checks passed'
