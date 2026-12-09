#!/usr/bin/env bash
# install_test.sh — sandboxed regression test for install.sh env-file
# management. Stubs systemctl via PATH and uses a temporary HOME with
# --binary --no-linger; never touches real user services or deploys.
set -euo pipefail

here="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT

fail() { printf 'install_test: FAIL: %s\n' "$*" >&2; exit 1; }

# Fake bundle root: a herdrem binary sitting next to deploy/install.sh.
mkdir -p "$tmp/bundle/deploy" "$tmp/stubbin" "$tmp/home/.config/herdrem" "$tmp/home/.config/systemd/user"
cp "$here/install.sh" "$tmp/bundle/deploy/install.sh"
printf '#!/bin/sh\nexit 0\n' >"$tmp/bundle/herdrem"
chmod 0755 "$tmp/bundle/herdrem"

# systemctl stub absorbs daemon-reload/enable/restart.
printf '#!/bin/sh\nexit 0\n' >"$tmp/stubbin/systemctl"
chmod 0755 "$tmp/stubbin/systemctl"

env_file="$tmp/home/.config/herdrem/herdrem.env"

run_install() {
    env -i PATH="$tmp/stubbin:/usr/bin:/bin" HOME="$tmp/home" \
        HERDREM_INSTALL_DIR="$tmp/bin" HERDR_BIN=/usr/bin/true \
        bash "$tmp/bundle/deploy/install.sh" --binary --no-linger "$@" >/dev/null
}

marker_begin='# BEGIN herdrem-install.sh managed PATH'
marker_end='# END herdrem-install.sh managed PATH'

# Assert exactly one HERDREM_BACKENDS assignment with the expected literal
# line, positioned OUTSIDE (before) the managed PATH block, and that the
# managed block itself carries no HERDREM_BACKENDS.
assert_backends() {
    local want_line="$1"
    local count line_no begin_no block
    count="$(grep -c '^[[:space:]]*HERDREM_BACKENDS=' "$env_file" || true)"
    [[ "$count" == 1 ]] || fail "expected 1 HERDREM_BACKENDS line, got $count"
    grep -qxF "$want_line" <(grep '^[[:space:]]*HERDREM_BACKENDS=' "$env_file") \
        || fail "expected backend line '$want_line', got: $(grep '^[[:space:]]*HERDREM_BACKENDS=' "$env_file")"
    line_no="$(grep -n '^[[:space:]]*HERDREM_BACKENDS=' "$env_file" | cut -d: -f1)"
    begin_no="$(grep -nF "$marker_begin" "$env_file" | cut -d: -f1)"
    [[ -n "$begin_no" ]] || fail "managed PATH block missing"
    (( line_no < begin_no )) || fail "HERDREM_BACKENDS sits inside/after the managed block"
    block="$(sed -n "/$(printf '%s' "$marker_begin" | sed 's/[][\.*^$/]/\\&/g')/,/$(printf '%s' "$marker_end" | sed 's/[][\.*^$/]/\\&/g')/p" "$env_file")"
    [[ "$block" != *HERDREM_BACKENDS* ]] || fail "managed block still contains HERDREM_BACKENDS"
}

# Seed a LEGACY env file: a user `tui` assignment outside the block plus an
# old-style managed block that still carries HERDREM_BACKENDS="core".
cat >"$env_file" <<ENV
HERDREM_BIND=127.0.0.1
HERDREM_BACKENDS=tui
$marker_begin
HERDREM_BACKENDS="core"
HERDR_BIN="/legacy/herdr"
PATH="/legacy/bin"
$marker_end
ENV

# 1. Rerun (no flags): the user's `tui` outside the block must override the
#    legacy managed "core"; the migrated file keeps one user-owned line.
run_install
assert_backends 'HERDREM_BACKENDS=tui'

# 2. Plain rerun is idempotent and preserves the user value.
run_install
assert_backends 'HERDREM_BACKENDS=tui'

# 3. --backends core explicitly updates the user assignment in place.
run_install --backends core
assert_backends 'HERDREM_BACKENDS="core"'

# 4. An ordinary user edit (back to tui) is respected by the next plain rerun.
sed -i 's|^HERDREM_BACKENDS=.*|HERDREM_BACKENDS=tui|' "$env_file"
run_install
assert_backends 'HERDREM_BACKENDS=tui'

printf 'install_test: PASS\n'
