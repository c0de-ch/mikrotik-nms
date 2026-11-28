# shellcheck shell=bash
# Sourced by install.sh (it needs install.sh's log and warn). The backend pings
# client watches and plain internet targets from this host over unprivileged
# ICMP "ping" sockets, which the kernel allows only to the groups in
# net.ipv4.ping_group_range — one range for ICMP and ICMPv6 ping sockets; the
# kernel default "1 0" allows nobody. backend/internal/installer tests these
# functions.
#
# Test seams (never set by install.sh): PING_SYSCTL_CONF, PING_RANGE_PROC,
# PING_SYSCTL_APPLY (set but empty = no systemd-sysctl), PING_PROBE (a command
# run instead of the real probe), PING_SYSCTL_DIRS.

# ping_range_read FILE prints "LOW HIGH" from a ping_group_range file, or
# nothing.
ping_range_read() {
    local v
    v="$(cat "$1" 2>/dev/null)" || return 0
    # shellcheck disable=SC2086 # split the two numbers on any whitespace
    set -- $v
    [[ $# -eq 2 ]] && printf '%s %s\n' "$1" "$2"
    return 0
}

# ping_range_for GID "LOW HIGH" prints the range to set so that GID may open
# ping sockets, or nothing when the range already allows it — a range that
# covers GID is never narrowed. Unreadable or empty, or allowing no group
# (low > high: the kernel default "1 0") → "GID GID"; "65534 65534", how an
# unprivileged container shows a range it cannot map, → "GID GID"; any other
# range is widened just enough to include GID, so no group loses access.
ping_range_for() {
    local gid="$1" low="" high=""
    read -r low high _ <<<"$2" || true
    if [[ ! "$low" =~ ^[0-9]+$ || ! "$high" =~ ^[0-9]+$ ]] || (( low > high )); then
        printf '%s %s\n' "$gid" "$gid"
        return 0
    fi
    (( low <= gid && gid <= high )) && return 0
    if (( low == 65534 && high == 65534 )); then
        printf '%s %s\n' "$gid" "$gid"
        return 0
    fi
    printf '%s %s\n' "$(( gid < low ? gid : low ))" "$(( gid > high ? gid : high ))"
}

# ping_probe USER: may USER, with its groups, open an IPv4 ping socket here?
# Exit 0: yes; 1: refused; anything else: could not tell (a tool missing,
# setpriv refused). The range may read "65534 65534" in a container while
# ping sockets work (the host side widened it), so the range alone cannot
# say. IPv4 only: one range governs both families, and a kernel without
# IPv6 must not read as "not permitted". perl-base and util-linux are
# Essential on Debian.
ping_probe() {
    local user="$1" gid rc=0
    if [[ -n "${PING_PROBE:-}" ]]; then
        "$PING_PROBE" "$user" || rc=$?
        return "$rc"
    fi
    command -v setpriv >/dev/null 2>&1 && command -v perl >/dev/null 2>&1 || return 2
    gid="$(id -g "$user" 2>/dev/null)" || return 2
    setpriv --reuid="$user" --regid="$gid" --init-groups -- \
        perl -MSocket -e 'socket(my $s, PF_INET, SOCK_DGRAM, 1) or exit 1; exit 0' 2>/dev/null || rc=$?
    case "$rc" in
        0 | 1) return "$rc" ;;
    esac
    return 2
}

# ping_range_overrides CONF prints the sysctl.d files that set
# net.ipv4.ping_group_range and sort after CONF: at boot systemd-sysctl
# applies only the last assignment of a key, so theirs would win.
ping_range_overrides() {
    local mine dirs dir f
    mine="$(basename "$1")"
    dirs="${PING_SYSCTL_DIRS-/etc/sysctl.d /run/sysctl.d /usr/local/lib/sysctl.d /usr/lib/sysctl.d /lib/sysctl.d}"
    for dir in $dirs; do
        for f in "$dir"/*.conf; do
            [[ -f "$f" && "$(basename "$f")" > "$mine" ]] || continue
            grep -Eq '^[[:space:]]*-?net[./]ipv4[./]ping_group_range[[:space:]]*=' "$f" 2>/dev/null && printf '%s\n' "$f"
        done
    done
    return 0
}

# allow_ping_sockets USER: the install step. If USER may already open ping
# sockets, nothing changes. Otherwise it writes a sysctl.d drop-in with the
# range ping_range_for gives, applies that file now (systemd-sysctl FILE —
# the LXC has no procps sysctl — else the value straight into /proc) and
# checks the result. It never fails the install: a failure is a warning, and
# the backend's host pings then record "not permitted" samples naming the
# fix.
#
# The drop-in is 60-…, after a vendor default such as Debian 13's
# linux-sysctl-defaults (50-default.conf: -net.ipv4.ping_group_range =
# 0 2147483647): at boot systemd-sysctl applies only the last assignment of a
# key, and in an unprivileged container the vendor value cannot be applied
# (its gids are not mapped). Where the vendor value applies, the group is
# already allowed and no drop-in is written — so it never narrows one.
allow_ping_sockets() {
    local user="$1"
    local conf="${PING_SYSCTL_CONF:-/etc/sysctl.d/60-mikrotik-nms-ping.conf}"
    local proc="${PING_RANGE_PROC:-/proc/sys/net/ipv4/ping_group_range}"
    local appliers="${PING_SYSCTL_APPLY-/usr/lib/systemd/systemd-sysctl /lib/systemd/systemd-sysctl}"
    local gid="" cur want got sd over probe=0 applied=0
    gid="$(id -g "$user" 2>/dev/null)" || gid=""
    if [[ ! "$gid" =~ ^[0-9]+$ ]]; then
        warn "ping sockets: no user '$user' — host pings will report 'not permitted' (see docs/DEPLOYMENT.md)"
        return 0
    fi
    ping_probe "$user" || probe=$?
    if (( probe == 0 )); then
        log "ping sockets: '$user' (gid $gid) may open ICMP ping sockets — nothing to change"
        return 0
    fi
    cur="$(ping_range_read "$proc")"
    want="$(ping_range_for "$gid" "$cur")"
    if [[ -z "$want" ]]; then
        if (( probe == 1 )); then
            warn "ping sockets: net.ipv4.ping_group_range ($cur) allows gid $gid, yet '$user' may not open ICMP ping sockets:" \
                "a security profile (AppArmor, seccomp) refuses them — host pings will report 'not permitted'"
        else
            log "ping sockets: net.ipv4.ping_group_range ($cur) already lets gid $gid open them"
        fi
        return 0
    fi
    if ! { install -d -m 0755 "$(dirname "$conf")" &&
        printf '%s\n' \
            "# Written by mikrotik-nms deploy/lxc/install.sh: the backend ('$user', gid $gid) pings" \
            "# client watches and internet targets from this host over unprivileged ICMP ping" \
            "# sockets; this range (IPv4 and IPv6 ping sockets) lets its group open them." \
            "net.ipv4.ping_group_range = $want" >"$conf.tmp" &&
        mv -f "$conf.tmp" "$conf"; } 2>/dev/null; then
        rm -f "$conf.tmp" 2>/dev/null || true
        warn "ping sockets: could not write $conf — the setting will not survive a reboot"
    fi
    for sd in $appliers; do
        if [[ -x "$sd" ]] && "$sd" "$conf" >/dev/null 2>&1; then
            applied=1
            break
        fi
    done
    if (( ! applied )); then
        { printf '%s\n' "$want" >"$proc"; } 2>/dev/null || true
    fi
    probe=0
    ping_probe "$user" || probe=$?
    got="$(ping_range_read "$proc")"
    if (( probe == 0 )) || { (( probe != 1 )) && [[ -n "$got" && -z "$(ping_range_for "$gid" "$got")" ]]; }; then
        log "ping sockets: net.ipv4.ping_group_range = ${got:-?} ('$user', gid $gid), persisted in $conf"
    else
        warn "ping sockets: could not set net.ipv4.ping_group_range to '$want' (it reads '${got:-?}') —" \
            "host pings will report 'not permitted' until it is set; see docs/DEPLOYMENT.md"
    fi
    over="$(ping_range_overrides "$conf")"
    if [[ -n "$over" ]]; then
        warn "ping sockets: $(printf '%s' "$over" | tr '\n' ' ') sets net.ipv4.ping_group_range after $conf and wins at boot:" \
            "make it include gid $gid, or host pings stop after a reboot"
    fi
    return 0
}
