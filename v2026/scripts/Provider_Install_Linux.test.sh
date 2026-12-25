#!/bin/sh
# Proves the installer keeps the provider's systemd user service alive after
# logout: lingering must end up on, or the installer must say it is not.
# Without lingering the user manager stops urnetwork.service at logout and
# starts it again at the next login.
set -eu

here="$(cd "$(dirname "$0")" && pwd)"
run_dir="$(mktemp -d "${TMPDIR:-/tmp}/urnetwork-linger.test.XXXXXX")"
trap 'rm -rf "$run_dir"' EXIT

# only the functions under test, never the installer's main flow
awk '/^(pr_err|pr_info|enable_lingering) \(\)$/ { on=1 } on { print } on && /^}$/ { on=0 }' \
    "$here/Provider_Install_Linux.sh" > "$run_dir/functions.sh"

fail ()
{
    echo "FAIL: $*" >&2
    exit 1
}

# $1 initial Linger value, $2 whether enable-linger succeeds, $3 has_systemd
run_case ()
{
    printf '%s\n' "$1" > "$run_dir/linger"
    : > "$run_dir/calls"
    cat > "$run_dir/loginctl" <<STUB
#!/bin/sh
echo "\$*" >> "$run_dir/calls"
case "\$1" in
    show-user) cat "$run_dir/linger" ;;
    enable-linger) [ "$2" = ok ] || exit 1; echo yes > "$run_dir/linger" ;;
esac
STUB
    chmod +x "$run_dir/loginctl"
    PATH="$run_dir:$PATH" me=urnet-tools operation=install has_systemd="$3" \
        sh -c ". '$run_dir/functions.sh'; enable_lingering" > "$run_dir/out" 2>&1 ||
        fail "enable_lingering must not abort the install: $(cat "$run_dir/out")"
}

run_case yes ok 1
grep -q enable-linger "$run_dir/calls" && fail "lingering already on was enabled again"
grep -q warning "$run_dir/out" && fail "warned although lingering is on"

run_case no ok 1
grep -q enable-linger "$run_dir/calls" || fail "lingering was not enabled"
grep -q warning "$run_dir/out" && fail "warned although enabling lingering succeeded"

run_case no fail 1
grep -q "warning:.*log out" "$run_dir/out" || fail "failed enable-linger was not reported: $(cat "$run_dir/out")"
grep -q "sudo loginctl enable-linger" "$run_dir/out" || fail "no remedy printed: $(cat "$run_dir/out")"

run_case no ok 0
[ -s "$run_dir/calls" ] && fail "loginctl was called without systemd"

# the release architecture for each `uname -m'
awk '/^get_arch \(\)$/ { on=1 } on { print } on && /^}$/ { on=0 }' \
    "$here/Provider_Install_Linux.sh" > "$run_dir/arch.sh"

for pair in x86_64:amd64 i686:386 aarch64:arm64 armv7l:arm armv8l:arm armv6l: mips:; do
    printf '#!/bin/sh\necho %s\n' "${pair%%:*}" > "$run_dir/uname"
    chmod +x "$run_dir/uname"
    got="$(PATH="$run_dir:$PATH" sh -c ". '$run_dir/arch.sh'; get_arch")"
    [ "$got" = "${pair#*:}" ] || fail "uname -m ${pair%%:*} gave '$got', want '${pair#*:}'"
done
rm -f "$run_dir/uname"

# the update interval survives a round trip through the timer unit
awk '/^(current_interval|interval_oncalendar) \(\)$/ { on=1 } on { print } on && /^}$/ { on=0 }' \
    "$here/Provider_Install_Linux.sh" > "$run_dir/interval.sh"

for interval in 6h daily weekly monthly; do
    got="$(systemd_update_timer="$run_dir/timer" sh -c ". '$run_dir/interval.sh'
        printf '[Timer]\nOnCalendar=%s\n' \"\$(interval_oncalendar $interval)\" > \"\$systemd_update_timer\"
        current_interval")"
    [ "$got" = "$interval" ] || fail "interval $interval read back as '$got'"
done

# options work in any position and in both `--opt value' and `--opt=value' form
run_installer ()
{
    HOME="$run_dir/home" URNETWORK_API_BASE="http://127.0.0.1:9/none" \
        sh "$here/Provider_Install_Linux.sh" "$@" > "$run_dir/out" 2>&1
}

mkdir -p "$run_dir/home"

for args in "-t 1.2 -B --no-start" "--tag=1.2 --no-modify-bashrc" "-B -t=1.2 --interval=weekly" "--interval weekly --tag 1.2"; do
    # shellcheck disable=SC2086
    run_installer $args && fail "install with no release server succeeded"
    grep -q "Fetching release information for tag: v1.2" "$run_dir/out" ||
        fail "options '$args' were not accepted: $(cat "$run_dir/out")"
done

run_installer --tag= && fail "an empty --tag= was accepted"
grep -q "requires an argument" "$run_dir/out" || fail "empty --tag= not reported: $(cat "$run_dir/out")"

run_installer --interval hourly && fail "an unknown interval was accepted"
grep -q "Invalid update interval" "$run_dir/out" || fail "bad interval not reported: $(cat "$run_dir/out")"

run_installer --purge && fail "an uninstall option was accepted by install"
grep -q "doesn't apply" "$run_dir/out" || fail "--purge on install not reported: $(cat "$run_dir/out")"

[ -e "$run_dir/home/.local/share/urnetwork-provider" ] && fail "a failed install left files behind"

# --system: the rendered system unit, which grants the one capability
# (Provider_Install_Linux.sh render_system_service and its restart units)
sh -n "$here/Provider_Install_Linux.sh" || fail "the installer doesn't parse"
awk '/^(unit_path|render_system_service|render_system_restart_path|render_system_restart_service|system_unit_ours|want_system_service|extender_bind_hint|as_root|unit_active|unit_enabled|setup_system_service|write_systemd_units|interval_oncalendar|pr_err|pr_info) \(\)$/ { on=1 } on { print } on && /^}$/ { on=0 }' \
    "$here/Provider_Install_Linux.sh" > "$run_dir/system.sh"
marker="$(sed -n 's/^system_unit_marker="\(.*\)"$/\1/p' "$here/Provider_Install_Linux.sh")"
[ "$marker" = "# Installed by urnet-tools --system" ] || fail "no system unit marker: '$marker'"

render ()
{
    install_path="$1" system_unit_marker="$marker" sh -c ". '$run_dir/system.sh'; $2"
}

render "/home/alice/.local/share/urnetwork-provider" "render_system_service alice" > "$run_dir/unit" ||
    fail "render_system_service failed"
cat > "$run_dir/unit.want" <<'UNIT'
# Installed by urnet-tools --system. Remove with: urnet-tools uninstall
[Unit]
Description=URnetwork Provider
Documentation=https://ur.xyz/docs/miner/extender
Wants=network-online.target
After=network-online.target

[Service]
User=alice
ExecStart="/home/alice/.local/share/urnetwork-provider/bin/urnetwork" provide
Restart=on-failure
RestartSec=30
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
UNIT
cmp -s "$run_dir/unit" "$run_dir/unit.want" ||
    fail "system unit differs: $(diff "$run_dir/unit.want" "$run_dir/unit")"

render "/home/alice/50% share" "render_system_restart_path" > "$run_dir/path"
grep -qx 'PathChanged=/home/alice/50%% share/.version' "$run_dir/path" ||
    fail "restart path doesn't watch .version: $(cat "$run_dir/path")"
render "/x" "render_system_restart_service /usr/bin/systemctl" > "$run_dir/restart"
grep -qx 'ExecStart=/usr/bin/systemctl try-restart urnetwork.service' "$run_dir/restart" ||
    fail "restart service: $(cat "$run_dir/restart")"
grep -q '^User=' "$run_dir/restart" && fail "the root restart unit names a user"

# --system: which install runs the provider as a system service
cat > "$run_dir/id" <<STUB
#!/bin/sh
case "\$1" in
    -u) cat "$run_dir/uid" ;;
    -un) cat "$run_dir/uname_" ;;
esac
STUB
chmod +x "$run_dir/id"
mkdir -p "$run_dir/booted"

# $1 uid, $2 user, $3 --system, $4 operation, $5 no_user_manager, $6 shell code
pick ()
{
    echo "$1" > "$run_dir/uid"
    echo "$2" > "$run_dir/uname_"
    PATH="$run_dir:$PATH" install_path=/x system_unit_marker="$marker" system_service="$3" operation="$4" \
        no_user_manager="$5" system_service_file="$run_dir/sys/urnetwork.service" \
        systemd_booted_dir="$run_dir/booted" sh -c ". '$run_dir/system.sh'; $6"
}

mkdir -p "$run_dir/sys"
rm -f "$run_dir/sys/urnetwork.service"
pick 1000 alice 0 install 0 want_system_service && fail "a user install became a system service unasked"
[ "$(pick 1000 alice 0 install 0 extender_bind_hint)" = "urnet-tools reinstall --system" ] ||
    fail "a user service doesn't say how to bind TCP 443"
pick 1000 alice 1 install 0 want_system_service || fail "--system was not taken"
pick 1000 alice 1 reinstall 0 want_system_service || fail "reinstall --system was not taken"
pick 0 root 0 install 1 want_system_service || fail "root without a user session got no system service"
pick 0 root 0 update 1 want_system_service && fail "an update changed a root install into a system service"
pick 0 root 0 install 0 want_system_service && fail "root with a user session lost its user service"
[ -z "$(pick 0 root 0 install 0 extender_bind_hint)" ] || fail "root was told to get a privilege it has"
rmdir "$run_dir/booted"
pick 0 root 0 install 1 want_system_service && fail "a system service without systemd as init"
mkdir -p "$run_dir/booted"

# an installed system unit keeps the mode for its own user, through updates
pick 1000 alice 0 install 0 "render_system_service alice" > "$run_dir/sys/urnetwork.service"
pick 1000 alice 0 update 0 want_system_service || fail "an update of a system service went back to a user service"
[ -z "$(pick 1000 alice 0 update 0 extender_bind_hint)" ] || fail "a system service was told to get the privilege"
pick 1001 bob 0 update 0 want_system_service && fail "another user's system unit was taken as this user's"
sed 1d "$run_dir/sys/urnetwork.service" > "$run_dir/sys/handmade"
mv "$run_dir/sys/handmade" "$run_dir/sys/urnetwork.service"
pick 1000 alice 0 update 0 want_system_service && fail "a hand-written urnetwork.service was taken as the installer's"

# --system: the switch never leaves the user unit and the system unit both on
home="$run_dir/switch"
mkdir -p "$home/user" "$home/sys" "$home/work" "$home/booted"
printf '[Unit]\n' > "$home/user/urnetwork.service"
: > "$home/calls"
echo active > "$home/user-active"
cat > "$run_dir/systemctl" <<STUB
#!/bin/sh
echo "systemctl \$*" >> "$home/calls"
case "\$*" in
    "--user is-active --quiet urnetwork.service") [ "\$(cat "$home/user-active")" = active ]; exit \$? ;;
    "--user is-enabled urnetwork.service") echo enabled ;;
    "--user disable --now urnetwork.service") echo inactive > "$home/user-active" ;;
    "is-active --quiet urnetwork.service") exit 3 ;;
esac
exit 0
STUB
cat > "$run_dir/sudo" <<STUB
#!/bin/sh
echo "sudo \$*" >> "$home/calls"
exec "\$@"
STUB
chmod +x "$run_dir/systemctl" "$run_dir/sudo"
echo 1000 > "$run_dir/uid"
echo alice > "$run_dir/uname_"
PATH="$run_dir:$PATH" me=urnet-tools operation=reinstall install_path=/home/alice/.local/share/urnetwork-provider \
    system_unit_marker="$marker" system_service=1 has_systemd=1 no_user_manager=0 service_stopped=0 \
    workdir="$home/work" systemd_service="$home/user/urnetwork.service" system_unit_dir="$home/sys" \
    system_service_file="$home/sys/urnetwork.service" system_restart_path="$home/sys/urnetwork-restart.path" \
    system_restart_service="$home/sys/urnetwork-restart.service" systemd_booted_dir="$home/booted" \
    sh -c ". '$run_dir/system.sh'; setup_system_service; echo \"stopped=\$service_stopped\"" > "$home/out" 2>&1 ||
    fail "setup_system_service failed: $(cat "$home/out")"
[ -e "$home/user/urnetwork.service" ] && fail "the user's urnetwork.service is still there beside the system unit"
grep -qx "systemctl --user disable --now urnetwork.service" "$home/calls" || fail "the user unit was not stopped: $(cat "$home/calls")"
grep -q "^sudo install -m 644 .*/urnetwork.service $home/sys/urnetwork.service$" "$home/calls" || fail "no sudo install: $(cat "$home/calls")"
grep -qx "sudo systemctl enable --now urnetwork-restart.path" "$home/calls" || fail "the restart path was not turned on: $(cat "$home/calls")"
grep -qx "sudo systemctl enable urnetwork.service" "$home/calls" || fail "the system unit doesn't start at boot like the user unit did: $(cat "$home/calls")"
grep -qx "stopped=1" "$home/out" || fail "the running provider is not started again as the system service: $(cat "$home/out")"
grep -qx "User=alice" "$home/sys/urnetwork.service" || fail "the system unit doesn't run as alice"
# the user units the update rewrites leave the provider to the system unit
PATH="$run_dir:$PATH" me=urnet-tools operation=update install_path=/x system_unit_marker="$marker" system_service=0 \
    no_user_manager=0 systemd_userdir="$home/user" systemd_service="$home/user/urnetwork.service" \
    systemd_update_service="$home/user/urnetwork-update.service" systemd_update_timer="$home/user/urnetwork-update.timer" \
    system_service_file="$home/sys/urnetwork.service" systemd_booted_dir="$home/booted" \
    sh -c ". '$run_dir/system.sh'; write_systemd_units 6h" > "$home/out" 2>&1 || fail "write_systemd_units: $(cat "$home/out")"
[ -e "$home/user/urnetwork.service" ] && fail "an update wrote the user's urnetwork.service beside the system unit"
[ -e "$home/user/urnetwork-update.timer" ] || fail "an update dropped the update timer"
rm -f "$run_dir/systemctl" "$run_dir/sudo" "$run_dir/id"

# the signed SHA256SUMS check: staged, so a release without one only warns
awk '/^(pr_err|pr_info|file_sha256|sig_openssl|release_sig_check) \(\)$/ { on=1 } on { print } on && /^}$/ { on=0 }' \
    "$here/Provider_Install_Linux.sh" > "$run_dir/sig.sh"
sig_dir="$run_dir/sigtest"
mkdir -p "$sig_dir/bin"
echo "provider tarball" > "$sig_dir/urnetwork-provider-v1-linux-amd64.tar.gz"
# $1 SUMS ('' none), $2 SIG ('' none); prints the status, reasons in $sig_dir/out
sig_case ()
{
    PATH="$sig_dir/bin:$PATH" release_sig_key="${sig_key:-}" release_sig_required=0 \
        sh -c ". '$run_dir/sig.sh'; release_sig_check '$sig_dir/urnetwork-provider-v1-linux-amd64.tar.gz' urnetwork-provider-v1-linux-amd64.tar.gz '$1' '$2'; echo \$?" 2> "$sig_dir/out"
}
[ "$(sig_case "" "")" = 2 ] || fail "a release without SHA256SUMS was not a warning"
grep -q "warning: the release has no signed SHA256SUMS" "$sig_dir/out" || fail "no warning: $(cat "$sig_dir/out")"

sig_ssl=""
for c in "$(command -v openssl 2>/dev/null)" /opt/homebrew/opt/openssl@3/bin/openssl /usr/local/opt/openssl@3/bin/openssl; do
    [ -n "$c" ] && [ -x "$c" ] && "$c" version 2>/dev/null | grep -q '^OpenSSL [3-9]' && "$c" pkeyutl -help 2>&1 | grep -q -- -rawin && { sig_ssl="$c"; break; }
done
if [ -z "$sig_ssl" ]; then
    echo "SKIP signature tests: no OpenSSL 3 with Ed25519 here" >&2
else
    # the installer looks for openssl on PATH
    ln -s "$sig_ssl" "$sig_dir/bin/openssl"
    "$sig_ssl" genpkey -algorithm ed25519 -out "$sig_dir/key.pem" 2>/dev/null
    "$sig_ssl" genpkey -algorithm ed25519 -out "$sig_dir/other.pem" 2>/dev/null
    sig_key="$("$sig_ssl" pkey -in "$sig_dir/key.pem" -pubout -outform DER | tail -c 32 | base64)"
    sum="$("$sig_ssl" dgst -sha256 "$sig_dir/urnetwork-provider-v1-linux-amd64.tar.gz" | awk '{ print $NF }')"
    # $1 key, $2 sums content
    sign_sums ()
    {
        printf '%s\n' "$2" > "$sig_dir/SHA256SUMS"
        "$sig_ssl" pkeyutl -sign -inkey "$1" -rawin -in "$sig_dir/SHA256SUMS" | base64 > "$sig_dir/SHA256SUMS.sig"
    }
    other_line="2222222222222222222222222222222222222222222222222222222222222222  urnetwork-provider-v1-linux-arm64.tar.gz"
    sign_sums "$sig_dir/key.pem" "$other_line
$sum  urnetwork-provider-v1-linux-amd64.tar.gz"
    [ "$(sig_case "$sig_dir/SHA256SUMS" "$sig_dir/SHA256SUMS.sig")" = 0 ] || fail "a good signature was refused: $(cat "$sig_dir/out")"
    # one changed byte in SHA256SUMS after signing
    sed 's/^2/3/' "$sig_dir/SHA256SUMS" > "$sig_dir/SHA256SUMS.t" && mv "$sig_dir/SHA256SUMS.t" "$sig_dir/SHA256SUMS"
    [ "$(sig_case "$sig_dir/SHA256SUMS" "$sig_dir/SHA256SUMS.sig")" = 1 ] || fail "a changed SHA256SUMS was accepted"
    grep -q "signature does not match" "$sig_dir/out" || fail "changed SHA256SUMS reason: $(cat "$sig_dir/out")"
    sign_sums "$sig_dir/other.pem" "$sum  urnetwork-provider-v1-linux-amd64.tar.gz"
    [ "$(sig_case "$sig_dir/SHA256SUMS" "$sig_dir/SHA256SUMS.sig")" = 1 ] || fail "another key's signature was accepted"
    sign_sums "$sig_dir/key.pem" "1111111111111111111111111111111111111111111111111111111111111111  urnetwork-provider-v1-linux-amd64.tar.gz"
    [ "$(sig_case "$sig_dir/SHA256SUMS" "$sig_dir/SHA256SUMS.sig")" = 1 ] || fail "a tarball with the wrong sha256 was accepted"
    grep -q "signed SHA256SUMS says 1111" "$sig_dir/out" || fail "wrong sha256 reason: $(cat "$sig_dir/out")"
    sign_sums "$sig_dir/key.pem" "$other_line"
    [ "$(sig_case "$sig_dir/SHA256SUMS" "$sig_dir/SHA256SUMS.sig")" = 1 ] || fail "a SHA256SUMS without the tarball was accepted"
    grep -q "has no sha256 for urnetwork-provider-v1-linux-amd64.tar.gz" "$sig_dir/out" || fail "missing line reason: $(cat "$sig_dir/out")"
fi

# The installed provider checks both signatures (provider check-release),
# also where there is no OpenSSL 3; and the script replaces itself only with
# the release's copy, only when the check passes.
awk '/^(pr_err|pr_info|file_sha256|sig_openssl|sig_provider|release_sig_check|release_assets|download_quiet|network_fetch|valid_tools_script|script_tools_version|signed_tools_script|prepare_tools_script) \(\)$/ { on=1 } on { print } on && /^}$/ { on=0 }' \
    "$here/Provider_Install_Linux.sh" > "$run_dir/tools.sh"
pv_dir="$run_dir/provider"
mkdir -p "$pv_dir/install/bin" "$pv_dir/bin" "$pv_dir/files" "$pv_dir/work"
# a fake installed provider: check-release answers with the code in $pv_dir/code
cat > "$pv_dir/install/bin/urnetwork" <<STUB
#!/bin/sh
echo "\$*" >> "$pv_dir/calls"
[ "\$1" = check-release ] || exit 1
[ "\$2" = --probe ] && { echo "check-release 1"; exit 0; }
exit "\$(cat "$pv_dir/code")"
STUB
chmod +x "$pv_dir/install/bin/urnetwork"
# a fake curl: https://dl.test/<name> serves $pv_dir/files/<name>
cat > "$pv_dir/bin/curl" <<STUB
#!/bin/sh
f="$pv_dir/files/\${2##*/}"
[ -f "\$f" ] || exit 22
if [ "\${3:-}" = -o ]; then cp "\$f" "\$4"; else cat "\$f"; fi
STUB
chmod +x "$pv_dir/bin/curl"
echo "provider tarball" > "$pv_dir/files/urnetwork-provider-2026.12.4-1-linux-amd64.tar.gz"
echo "sums" > "$pv_dir/files/SHA256SUMS"
echo "sig" > "$pv_dir/files/SHA256SUMS.sig"
echo "sigs" > "$pv_dir/files/SHA256SUMS.sigs"

# $1 the provider's answer; prints release_sig_check's status
pv_case ()
{
    echo "$1" > "$pv_dir/code"
    : > "$pv_dir/calls"
    install_path="$pv_dir/install" release_sig_required=0 \
        sh -c ". '$run_dir/tools.sh'; release_sig_check '$pv_dir/files/urnetwork-provider-2026.12.4-1-linux-amd64.tar.gz' urnetwork-provider-2026.12.4-1-linux-amd64.tar.gz '$pv_dir/files/SHA256SUMS' '$pv_dir/files/SHA256SUMS.sig' '$pv_dir/files/SHA256SUMS.sigs' 2026.12.4-1; echo \$?" 2> "$pv_dir/out"
}
[ "$(pv_case 0)" = 0 ] || fail "the installed provider's pass was not taken: $(cat "$pv_dir/out")"
grep -q -- "--release=2026.12.4-1 .*--sigs=$pv_dir/files/SHA256SUMS.sigs" "$pv_dir/calls" || fail "check-release got: $(cat "$pv_dir/calls")"
[ "$(pv_case 10)" = 1 ] || fail "the installed provider's refusal was not taken"
grep -q "refused the download" "$pv_dir/out" || fail "refusal reason: $(cat "$pv_dir/out")"
[ "$(pv_case 3)" = 2 ] || fail "an unsigned release was not a warning with the provider"
grep -q "warning: the release has no signed SHA256SUMS" "$pv_dir/out" || fail "unsigned reason: $(cat "$pv_dir/out")"
# an older provider that exits 0 for any command is not a checker
cp "$pv_dir/install/bin/urnetwork" "$pv_dir/urnetwork.real"
printf '#!/bin/sh\necho "\$*" >> "%s/calls"\nexit 0\n' "$pv_dir" > "$pv_dir/install/bin/urnetwork"
[ "$(pv_case 0)" != 0 ] || fail "an older provider that exits 0 for anything was taken as a checker"
cp "$pv_dir/urnetwork.real" "$pv_dir/install/bin/urnetwork"

# the script's own update: $1 operation, $2 the provider's answer ('' no
# provider), $3 whether the release has its copy, $4 script_url ('' default);
# prints which urnet-tools was picked
default_url="https://dl.test/Provider_Install_Linux.sh"
printf '#!/bin/sh\n# urnet-tools -- URnetwork manager script\ntools_version=9\necho release copy\n' > "$pv_dir/release-copy.sh"
printf '#!/bin/sh\n# urnet-tools -- URnetwork manager script\ntools_version=9\necho main copy\n' > "$pv_dir/files/Provider_Install_Linux.sh"
printf '#!/bin/sh\n# urnet-tools -- URnetwork manager script\ntools_version=9\necho fork copy\n' > "$pv_dir/files/fork.sh"
printf '#!/bin/sh\n# urnet-tools -- URnetwork manager script\n. "$FUNCS"\nprepare_tools_script\n' > "$pv_dir/self.sh"
tools_case ()
{
    rm -f "$pv_dir/work/"* "$pv_dir/files/Provider_Install_Linux-2026.12.4-1.sh"
    assets='{"name": "SHA256SUMS", "browser_download_url": "https://dl.test/SHA256SUMS"}, {"name": "SHA256SUMS.sig", "browser_download_url": "https://dl.test/SHA256SUMS.sig"}, {"name": "SHA256SUMS.sigs", "browser_download_url": "https://dl.test/SHA256SUMS.sigs"}'
    if [ "$3" = yes ]; then
        cp "$pv_dir/release-copy.sh" "$pv_dir/files/Provider_Install_Linux-2026.12.4-1.sh"
        assets="$assets, {\"name\": \"Provider_Install_Linux-2026.12.4-1.sh\", \"browser_download_url\": \"https://dl.test/Provider_Install_Linux-2026.12.4-1.sh\"}"
    fi
    printf '{"tag_name": "v2026.12.4-1", "assets": [%s]}' "$assets" > "$pv_dir/release.json"
    tc_install="$pv_dir/install"
    if [ -z "$2" ]; then
        tc_install="$pv_dir/none"
    else
        echo "$2" > "$pv_dir/code"
    fi
    # no SHA256SUMS.sig without a provider: nothing here can check it
    [ -n "$2" ] || rm -f "$pv_dir/files/SHA256SUMS.sig"
    PATH="$pv_dir/bin:$PATH" FUNCS="$run_dir/tools.sh" operation="$1" workdir="$pv_dir/work" \
        script_url="${4:-$default_url}" default_script_url="$default_url" tools_version=3 \
        version_to_install=v2026.12.4-1 release_json="$pv_dir/release.json" install_path="$tc_install" \
        release_sig_required=0 release_sig_key=x \
        sh "$pv_dir/self.sh" 2> "$pv_dir/out"
    echo "sig" > "$pv_dir/files/SHA256SUMS.sig"
    if [ ! -f "$pv_dir/work/tools.sh" ]; then
        echo none
    elif grep -q "echo release copy" "$pv_dir/work/tools.sh"; then
        echo release
    elif grep -q "echo main copy" "$pv_dir/work/tools.sh"; then
        echo main
    elif grep -q "echo fork copy" "$pv_dir/work/tools.sh"; then
        echo fork
    else
        echo self
    fi
}
[ "$(tools_case update 0 yes)" = release ] || fail "a checked release copy was not taken: $(cat "$pv_dir/out")"
[ "$(tools_case update 10 yes)" = self ] || fail "a copy the check refused replaced the script"
grep -q "Keeping this urnet-tools; the release's copy was refused" "$pv_dir/out" || fail "refused copy reason: $(cat "$pv_dir/out")"
[ "$(tools_case update 3 yes)" = self ] || fail "an unsigned copy replaced the script although the provider can check"
[ "$(tools_case update 0 no)" = self ] || fail "the script was replaced from main although the provider can check"
grep -q "could not be checked" "$pv_dir/out" || fail "no copy reason: $(cat "$pv_dir/out")"
# staged: nothing here can check yet, so once, unchecked, with a warning
[ "$(tools_case update "" yes)" = release ] || fail "the staged update did not take the release copy: $(cat "$pv_dir/out")"
grep -q "unchecked this once" "$pv_dir/out" || fail "no staged warning: $(cat "$pv_dir/out")"
[ "$(tools_case update "" no)" = main ] || fail "the staged update without a release copy did not fall back: $(cat "$pv_dir/out")"
# a URL set by hand is used as before, with a warning
[ "$(tools_case update 0 yes https://dl.test/fork.sh)" = fork ] || fail "a hand-set URL was not used"
grep -q "is not signed; using it as set" "$pv_dir/out" || fail "no hand-set warning: $(cat "$pv_dir/out")"


# A new version has to stay running, else the one it replaced comes back: the
# whole installer against a fake release and a fake systemd, which runs the
# installed provider program. The fake provider either stays up or exits, and
# every `systemctl show' is one second later (sleep returns at once).
rb="$run_dir/rollback"
mkdir -p "$rb/bin" "$rb/fixtures"

cat > "$rb/bin/uname" <<'STUB'
#!/bin/sh
echo x86_64
STUB
cat > "$rb/bin/sleep" <<'STUB'
#!/bin/sh
exit 0
STUB
# the fake provider is a script, so the ELF header check has to see one
cat > "$rb/bin/od" <<'STUB'
#!/bin/sh
cat > /dev/null
echo 177ELF
STUB
cat > "$rb/bin/loginctl" <<'STUB'
#!/bin/sh
echo yes
STUB
cat > "$rb/bin/journalctl" <<'STUB'
#!/bin/sh
kind=system
[ "$1" = --user ] && kind=user
tail -n 5 "$MOCK_DIR/$kind/log" 2>/dev/null
STUB
cat > "$rb/bin/sudo" <<'STUB'
#!/bin/sh
echo "sudo $*" >> "$MOCK_DIR/calls"
[ -e "$MOCK_DIR/no-sudo" ] && { echo "sudo: a terminal is required" >&2; exit 1; }
exec "$@"
STUB
cat > "$rb/bin/curl" <<'STUB'
#!/bin/sh
out=""
url=""
while [ $# -gt 0 ]; do
    case "$1" in
        -o) out="$2"; shift 2 ;;
        -*) shift ;;
        *) url="$1"; shift ;;
    esac
done
case "$url" in
    https://api.test/releases/latest) src="$MOCK_DIR/../fixtures/latest.json" ;;
    https://api.test/releases/tags/*) src="$MOCK_DIR/../fixtures/${url##*/}.json" ;;
    https://dl.test/*) src="$MOCK_DIR/../fixtures/${url##*/}" ;;
    *) exit 22 ;;
esac
[ -f "$src" ] || exit 22
if [ -n "$out" ]; then cp "$src" "$out"; else cat "$src"; fi
STUB
# systemd: `state' has the provider service's state and pid, `left' how many
# seconds the program still runs, `wait' how many until RestartSec is over
cat > "$rb/bin/systemctl" <<'STUB'
#!/bin/sh
kind=system
if [ "$1" = --user ]; then kind=user; shift; fi
d="$MOCK_DIR/$kind"
unit="$MOCK_DIR/etc/urnetwork.service"
[ "$kind" = user ] && unit="$HOME/.config/systemd/user/urnetwork.service"
mkdir -p "$d"
echo "systemctl $kind $*" >> "$MOCK_DIR/calls"
cmd="$1"
shift

run_provider ()
{
    program="$(sed -n 's/^ExecStart="\(.*\)" provide$/\1/p' "$unit" 2>/dev/null)"
    [ -n "$program" ] || exit 5
    rm -f "$d/left" "$d/wait"
    output="$("$program" provide 2>/dev/null)"
    code=$?
    printf '%s\n' "$output" >> "$d/log"
    pid=$(($(cat "$d/last-pid" 2>/dev/null || echo 100) + 1))
    echo "$pid" > "$d/last-pid"
    case "$output" in
        *"stays up for "*) echo "active $pid" > "$d/state"; echo "${output##*stays up for }" > "$d/left" ;;
        *"stays up"*) echo "active $pid" > "$d/state" ;;
        *) ended "$code" ;;
    esac
}

# Restart=on-failure, RestartSec=30
ended ()
{
    if [ "$1" -eq 0 ]; then
        echo "inactive 0" > "$d/state"
    else
        echo "activating 0" > "$d/state"
        echo 30 > "$d/wait"
    fi
}

state () { cat "$d/state" 2>/dev/null || echo "inactive 0"; }

# the root path unit restarts the service some seconds after .version changed
path_unit ()
{
    [ "$kind" = system ] && [ -e "$d/urnetwork-restart.path.on" ] || return 0
    version_file="$(sed -n 's/^PathChanged=//p' "$MOCK_DIR/etc/urnetwork-restart.path")"
    seen="$(cat "$d/path-seen" 2>/dev/null)"
    [ "$(cat "$version_file" 2>/dev/null)" = "$seen" ] && return 0
    late="$(cat "$d/path-late" 2>/dev/null || echo 5)"
    if [ "$late" -gt 0 ]; then echo $((late - 1)) > "$d/path-late"; return 0; fi
    rm -f "$d/path-late"
    cat "$version_file" > "$d/path-seen"
    case "$(state)" in active*) run_provider ;; esac
}

one_second ()
{
    if [ -e "$d/wait" ]; then
        n=$(($(cat "$d/wait") - 1))
        if [ "$n" -le 0 ]; then run_provider; else echo "$n" > "$d/wait"; fi
    elif [ -e "$d/left" ]; then
        n=$(($(cat "$d/left") - 1))
        if [ "$n" -le 0 ]; then rm -f "$d/left"; ended 1; else echo "$n" > "$d/left"; fi
    fi
    path_unit
}

now=0
name=""
for arg in "$@"; do
    case "$arg" in --now) now=1 ;; -*) ;; *) name="${name:-$arg}" ;; esac
done

case "$cmd" in
    show-environment|daemon-reload|reset-failed) ;;
    show)
        one_second
        now_state="$(state)"
        echo "MainPID=${now_state##* }"
        echo "ActiveState=${now_state%% *}"
        ;;
    is-active)
        if [ "$name" = urnetwork.service ]; then
            case "$(state)" in active*) exit 0 ;; esac
            exit 3
        fi
        [ -e "$d/$name.on" ] || exit 3
        ;;
    is-enabled) if [ -e "$d/$name.enabled" ]; then echo enabled; else echo disabled; exit 1; fi ;;
    enable)
        touch "$d/$name.enabled"
        [ "$now" -eq 1 ] && touch "$d/$name.on"
        [ "$name" = urnetwork-restart.path ] && [ ! -e "$d/path-seen" ] &&
            cat "$(sed -n 's/^PathChanged=//p' "$MOCK_DIR/etc/urnetwork-restart.path")" > "$d/path-seen"
        exit 0
        ;;
    disable) rm -f "$d/$name.enabled" "$d/$name.on" ;;
    start) case "$(state)" in active*) ;; *) [ "$name" != urnetwork.service ] || run_provider ;; esac ;;
    restart) run_provider ;;
    try-restart) case "$(state)" in active*) run_provider ;; esac ;;
    stop) echo "inactive 0" > "$d/state"; rm -f "$d/left" "$d/wait" ;;
esac
STUB
chmod +x "$rb/bin/"*

# $1 tag, $2 what the provider does: `up', `up N' (stops after N seconds),
# or `exit N' (at once)
rb_release ()
{
    rb_build="$rb/build-$1"
    mkdir -p "$rb_build/linux/amd64"
    {
        echo "#!/bin/sh"
        echo "# fake provider $1"
        echo 'case "$1" in provide) ;; *) exit 0 ;; esac'
        echo "echo 'provider $1'"
        echo '[ -e "$MOCK_DIR/broken-machine" ] && { echo "no network"; exit 1; }'
        case "$2" in
            up) echo "echo 'stays up'" ;;
            up*) echo "echo 'stays up for ${2#up }'" ;;
            exit*) echo "echo 'cannot start'; ${2}" ;;
        esac
    } > "$rb_build/linux/amd64/provider"
    chmod 755 "$rb_build/linux/amd64/provider"
    tar -czf "$rb/fixtures/urnetwork-provider-$1.tar.gz" -C "$rb_build" linux
    rb_sum="$(shasum -a 256 "$rb/fixtures/urnetwork-provider-$1.tar.gz" 2>/dev/null || sha256sum "$rb/fixtures/urnetwork-provider-$1.tar.gz")"
    cat > "$rb/fixtures/$1.json" <<JSON
{"tag_name": "$1", "assets": [{"name": "urnetwork-provider-$1.tar.gz",
 "browser_download_url": "https://dl.test/urnetwork-provider-$1.tar.gz", "digest": "sha256:${rb_sum%% *}"}]}
JSON
    cp "$rb/fixtures/$1.json" "$rb/fixtures/latest.json"
}

# a new machine: $1 names it, $2 the installer it runs
rb_machine ()
{
    rb_dir="$rb/$1"
    rb_installer="$2"
    rb_install="$rb_dir/home/.local/share/urnetwork-provider"
    mkdir -p "$rb_dir/home" "$rb_dir/etc" "$rb_dir/booted"
    : > "$rb_dir/calls"
}

rb_run ()
{
    env -u XDG_CONFIG_HOME -u XDG_CACHE_HOME -u XDG_RUNTIME_DIR -u URNETWORK_AUTH_CODE \
        -u URNETWORK_INSTALL_PATH -u URNETWORK_PROVIDER_INSTALL -u URNETWORK_TOOLS_MODE \
        HOME="$rb_dir/home" MOCK_DIR="$rb_dir" PATH="$rb/bin:$PATH" URNETWORK_API_BASE=https://api.test \
        URNETWORK_TOOLS_URL=https://raw.test/none.sh sh "$@" > "$rb_dir/out" 2>&1 < /dev/null
}
rb_install_run () { rb_run "$rb_installer" -y "$@"; }
rb_tools () { rb_run "$rb_install/bin/urnet-tools" "$@"; }
rb_out () { cat "$rb_dir/out"; }
rb_sign_in ()
{
    mkdir -p "$rb_dir/home/.urnetwork"
    echo x > "$rb_dir/home/.urnetwork/jwt"
    echo x > "$rb_dir/home/.urnetwork/.provider.jwt"
}

# $1 user or system, $2 version: that version is installed, runs, and nothing
# is left over
rb_runs ()
{
    [ "$(cat "$rb_install/.version")" = "$2" ] || fail "$3: .version is $(cat "$rb_install/.version"), want $2: $(rb_out)"
    grep -aq "^# fake provider $2\$" "$rb_install/bin/urnetwork" || fail "$3: the installed program isn't $2: $(rb_out)"
    case "$(cat "$rb_dir/$1/state")" in active*) ;; *) fail "$3: the provider isn't running: $(rb_out)" ;; esac
    [ "$(grep '^provider ' "$rb_dir/$1/log" | tail -n1)" = "provider $2" ] || fail "$3: the provider that runs isn't $2"
    [ -z "$(find "$rb_install/bin" -name '.urnetwork*')" ] || fail "$3: files left in bin"
}

# $1 user or system, $2 version that fails, $3 version that has to be back
rb_goes_back ()
{
    if rb_tools update; then
        fail "$1: an update to $2, which doesn't stay up, succeeded: $(rb_out)"
    fi
    rb_runs "$1" "$3" "$1, after $2 failed"
    grep -q "$2 doesn't stay running" "$rb_dir/out" || fail "$1: the failed version isn't named: $(rb_out)"
    grep -q "$3 is back and running" "$rb_dir/out" || fail "$1: the script doesn't say that $3 is back: $(rb_out)"
    ! grep -q "Updated successfully" "$rb_dir/out" || fail "$1: a failed update says it succeeded: $(rb_out)"
}

# --- a user service
rb_machine user "$here/Provider_Install_Linux.sh"
rb_release v1 up
rb_install_run || fail "install v1: $(rb_out)"
[ ! -e "$rb_dir/user/state" ] || fail "an install without a sign-in started the provider"
rb_sign_in
rb_tools start || fail "start v1: $(rb_out)"
rb_runs user v1 "start"

rb_release v2 "exit 1"
rb_goes_back user v2 v1
grep -q "cannot start" "$rb_dir/out" || fail "the failed version's log isn't shown: $(rb_out)"

# the next update leaves the running provider alone
: > "$rb_dir/calls"
rb_tools update || fail "an update that skips v2 failed: $(rb_out)"
grep -q "skip it for 7 days" "$rb_dir/out" || fail "the skipped version isn't reported: $(rb_out)"
! grep -Eq "user (stop|start|restart) urnetwork.service" "$rb_dir/calls" || fail "a skipped update touched the provider: $(cat "$rb_dir/calls")"
rb_runs user v1 "skipped update"

# asked for by its tag, it's tried again
if rb_tools reinstall --tag v2; then fail "reinstall of v2 succeeded: $(rb_out)"; fi
grep -q "v2 doesn't stay running" "$rb_dir/out" || fail "reinstall --tag v2 didn't try it: $(rb_out)"
rb_runs user v1 "reinstall --tag v2"

# and so it is after 7 days
echo "v2 $(($(date +%s) - 8 * 86400))" > "$rb_install/.skip-version"
rb_goes_back user v2 v1

# a version that runs stays, and nothing is skipped any more
rb_release v3 up
rb_tools update || fail "update to v3: $(rb_out)"
rb_runs user v3 "update to v3"
[ ! -e "$rb_install/.skip-version" ] || fail "v3 runs, but a version is still skipped"

# one that ends without an error, and one that ends a little later
rb_release v4 "exit 0"
rb_goes_back user v4 v3
rb_release v5 "up 8"
rb_goes_back user v5 v3

# neither runs: the version from before is back, and v6 isn't blamed
rb_release v6 up
touch "$rb_dir/broken-machine"
rm -f "$rb_install/.skip-version"
if rb_tools update; then fail "update on a broken machine succeeded: $(rb_out)"; fi
grep -q "v3 is back, but it doesn't stay running either" "$rb_dir/out" || fail "broken machine: $(rb_out)"
[ "$(cat "$rb_install/.version")" = v3 ] || fail "broken machine: v3 isn't back"
[ ! -e "$rb_install/.skip-version" ] || fail "broken machine: v6 is skipped although v3 fails too"
rm -f "$rb_dir/broken-machine"
rb_tools start || fail "start v3 again: $(rb_out)"

# a stopped provider stays stopped, so there is nothing to check
rb_tools stop || fail "stop: $(rb_out)"
rb_release v7 "exit 1"
rb_tools update || fail "update of a stopped provider: $(rb_out)"
[ "$(cat "$rb_install/.version")" = v7 ] || fail "update of a stopped provider kept $(cat "$rb_install/.version")"
case "$(cat "$rb_dir/user/state")" in inactive*) ;; *) fail "an update started a stopped provider" ;; esac

# the installer starts it, over an earlier version that wasn't running
rb_release v8 up
rb_tools update || fail "update to v8: $(rb_out)"
rb_release v9 "exit 1"
if rb_install_run; then fail "install of v9 succeeded: $(rb_out)"; fi
rb_runs user v8 "install of v9"

# --- the system service: an update doesn't ask for sudo; the path unit
# restarts the provider a little later
sed -e "s|^system_unit_dir=.*|system_unit_dir=\"$rb/system/etc\"|" \
    -e "s|^systemd_booted_dir=.*|systemd_booted_dir=\"$rb/system/booted\"|" \
    "$here/Provider_Install_Linux.sh" > "$rb/system-installer.sh"
rb_machine system "$rb/system-installer.sh"
rb_sign_in
rb_release v1 up
rb_install_run --system || fail "install --system: $(rb_out)"
rb_runs system v1 "install --system"

: > "$rb_dir/calls"
rb_release v2 up
rb_tools update || fail "system update to v2: $(rb_out)"
rb_runs system v2 "system update to v2"
rb_release v3 "exit 1"
rb_goes_back system v3 v2
! grep -q '^sudo' "$rb_dir/calls" || fail "an update of a system service asked for sudo: $(cat "$rb_dir/calls")"

# systemd doesn't start a service again that ended without an error
rb_release v4 "exit 0"
rb_goes_back system v4 v2
grep -qx "sudo systemctl start urnetwork.service" "$rb_dir/calls" || fail "v2 was started without root: $(cat "$rb_dir/calls")"
rb_release v5 "exit 0"
touch "$rb_dir/no-sudo"
if rb_tools update; then fail "system update to v5 succeeded: $(rb_out)"; fi
grep -q "v2 is back, but it wasn't started; run \`urnet-tools start'" "$rb_dir/out" || fail "no sudo: $(rb_out)"
[ "$(cat "$rb_install/.version")" = v2 ] || fail "no sudo: v2 isn't back"
rm -f "$rb_dir/no-sudo"

echo "Provider_Install_Linux: OK"
