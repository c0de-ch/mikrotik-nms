package installer

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// repoFile is a file of the repository, found from the backend module.
func repoFile(t *testing.T, rel string) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			p := filepath.Join(filepath.Dir(dir), rel)
			if _, err := os.Stat(p); err != nil {
				t.Fatalf("%s: %v", rel, err)
			}
			return p
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test directory")
		}
		dir = parent
	}
}

type run struct {
	stdout, stderr string
	code           int
}

// sh runs script with ping-sockets.sh sourced, under install.sh's shell
// options and with install.sh's log and warn, in env (which always sets
// every seam: no test may run the real systemd-sysctl or setpriv).
func sh(t *testing.T, env map[string]string, script string) run {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash here")
	}
	cmd := exec.Command(bash, "-c", `set -euo pipefail
log()  { echo "LOG $*"; }
warn() { echo "WARN $*" >&2; }
. "$H"
`+script)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "H=" + repoFile(t, "deploy/lxc/ping-sockets.sh")}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return run{stdout: out.String(), stderr: errb.String(), code: code}
}

func TestPingRangeFor(t *testing.T) {
	for _, c := range []struct {
		gid       int
		cur, want string
	}{
		{998, "1 0", "998 998"},
		{998, "1\t0", "998 998"},
		{998, "65534 65534", "998 998"},
		{998, "0 2147483647", ""},
		{998, "998 998", ""},
		{998, "100 200", "100 998"},
		{998, "1000 2000", "998 2000"},
		{998, "", "998 998"},
		{998, "x y", "998 998"},
		{65534, "65534 65534", ""},
	} {
		r := sh(t, map[string]string{"GID": strconv.Itoa(c.gid), "CUR": c.cur}, `ping_range_for "$GID" "$CUR"`)
		if r.code != 0 || strings.TrimSpace(r.stdout) != c.want {
			t.Errorf("ping_range_for %d %q = %q (exit %d, %s), want %q", c.gid, c.cur, r.stdout, r.code, r.stderr, c.want)
		}
	}
}

// fixture is a machine as the step sees it: a ping_group_range file, a
// sysctl.d directory, fakes of systemd-sysctl and of the probe.
type fixture struct {
	dir, proc, conf, user string
	gid                   int
	env                   map[string]string
}

func newFixture(t *testing.T, rng string) *fixture {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Skipf("no current user: %v", err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		t.Skipf("gid %q: %v", u.Gid, err)
	}
	dir := t.TempDir()
	f := &fixture{dir: dir, proc: filepath.Join(dir, "ping_group_range"), conf: filepath.Join(dir, "sysctl.d", "60-mikrotik-nms-ping.conf"),
		user: u.Username, gid: gid}
	if err := os.WriteFile(f.proc, []byte(rng+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// systemd-sysctl FILE: write the file's value into the range.
	apply := filepath.Join(dir, "systemd-sysctl")
	writeScript(t, apply, `v=$(sed -n 's/^net.ipv4.ping_group_range = //p' "$1"); printf '%s\n' "$v" > "$PING_RANGE_PROC"`)
	// The probe: what PROBE_RESULT says, else whether the range covers the
	// user's group.
	probe := filepath.Join(dir, "probe")
	writeScript(t, probe, `case "${PROBE_RESULT:-}" in allowed) exit 0;; refused) exit 1;; unknown) exit 2;; esac
gid=$(id -g "$1"); read -r low high < "$PING_RANGE_PROC" || exit 1
[ "$low" -le "$gid" ] && [ "$gid" -le "$high" ] && exit 0
exit 1`)
	f.env = map[string]string{
		"PING_RANGE_PROC": f.proc, "PING_SYSCTL_CONF": f.conf, "PING_SYSCTL_APPLY": apply, "PING_PROBE": probe,
		"PING_SYSCTL_DIRS": filepath.Join(dir, "sysctl.d"), "USER_NAME": f.user,
	}
	return f
}

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) allow(t *testing.T, extra ...string) run {
	t.Helper()
	env := map[string]string{}
	for k, v := range f.env {
		env[k] = v
	}
	for i := 0; i+1 < len(extra); i += 2 {
		env[extra[i]] = extra[i+1]
	}
	r := sh(t, env, `allow_ping_sockets "$USER_NAME"; echo "EXIT 0"`)
	if r.code != 0 || !strings.Contains(r.stdout, "EXIT 0") {
		t.Fatalf("allow_ping_sockets failed the install: exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	return r
}

func (f *fixture) read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func (f *fixture) want() string { return strconv.Itoa(f.gid) + " " + strconv.Itoa(f.gid) }

// Disabled (the kernel default): the drop-in is written, applied with
// systemd-sysctl, and a second run changes nothing.
func TestAllowPingSocketsWritesAppliesAndIsIdempotent(t *testing.T) {
	f := newFixture(t, "1\t0")
	r := f.allow(t)
	conf := f.read(t, f.conf)
	if !strings.Contains(conf, "net.ipv4.ping_group_range = "+f.want()) || strings.TrimSpace(f.read(t, f.proc)) != f.want() {
		t.Fatalf("conf %q, range %q; want both %q\n%s%s", conf, f.read(t, f.proc), f.want(), r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout, "LOG ping sockets: net.ipv4.ping_group_range = "+f.want()) || r.stderr != "" {
		t.Errorf("first run said:\n%s%s", r.stdout, r.stderr)
	}
	r = f.allow(t)
	if !strings.Contains(r.stdout, "nothing to change") || f.read(t, f.conf) != conf {
		t.Errorf("second run changed something or said otherwise:\n%s%s", r.stdout, r.stderr)
	}
}

// Without systemd-sysctl the value goes straight into /proc.
func TestAllowPingSocketsFallsBackToProc(t *testing.T) {
	f := newFixture(t, "1 0")
	f.allow(t, "PING_SYSCTL_APPLY", "")
	if strings.TrimSpace(f.read(t, f.proc)) != f.want() || !strings.Contains(f.read(t, f.conf), f.want()) {
		t.Errorf("range %q, conf %q", f.read(t, f.proc), f.read(t, f.conf))
	}
}

// A range that lets the group in is never touched: no drop-in, whatever it
// is — the vendor default, or a container's unmapped view while ping sockets
// work (the probe says so).
func TestAllowPingSocketsNeverNarrows(t *testing.T) {
	for _, c := range []struct{ rng, probe string }{{"0 2147483647", ""}, {"65534 65534", "allowed"}} {
		f := newFixture(t, c.rng)
		r := f.allow(t, "PROBE_RESULT", c.probe)
		if _, err := os.Stat(f.conf); err == nil || strings.TrimSpace(f.read(t, f.proc)) != c.rng || !strings.Contains(r.stdout, "nothing to change") {
			t.Errorf("range %q (probe %q): conf written or range changed to %q\n%s%s", c.rng, c.probe, f.read(t, f.proc), r.stdout, r.stderr)
		}
	}
}

// What the probe says decides: refused under a container's unmapped view →
// the group's own range; could not tell → the range's parse rule; refused
// although the range covers the group → nothing is written and the warning
// names a security profile.
func TestAllowPingSocketsFollowsTheProbe(t *testing.T) {
	f := newFixture(t, "65534 65534")
	f.allow(t, "PROBE_RESULT", "refused", "PING_SYSCTL_APPLY", "")
	if strings.TrimSpace(f.read(t, f.proc)) != f.want() {
		t.Errorf("refused under 65534 65534: range %q, want %q", f.read(t, f.proc), f.want())
	}

	// A range just above the group: widened down to it.
	f = newFixture(t, "1 1")
	above := strconv.Itoa(f.gid+1) + " " + strconv.Itoa(f.gid+2)
	if err := os.WriteFile(f.proc, []byte(above+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := f.allow(t, "PROBE_RESULT", "unknown")
	want := strconv.Itoa(f.gid) + " " + strconv.Itoa(f.gid+2)
	if strings.TrimSpace(f.read(t, f.proc)) != want || !strings.Contains(r.stdout, "persisted") {
		t.Errorf("probe unknown, range %s: range %q, want %q\n%s%s", above, f.read(t, f.proc), want, r.stdout, r.stderr)
	}

	f = newFixture(t, "0 2147483647")
	r = f.allow(t, "PROBE_RESULT", "refused")
	if _, err := os.Stat(f.conf); err == nil || !strings.Contains(r.stderr, "security profile") {
		t.Errorf("refused under a covering range: conf written, or no warning naming a security profile\n%s%s", r.stdout, r.stderr)
	}
}

// A failure warns, and the install goes on under set -euo pipefail.
func TestAllowPingSocketsNeverFailsTheInstall(t *testing.T) {
	f := newFixture(t, "1 0")
	blocker := filepath.Join(f.dir, "a-file")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r := f.allow(t,
		"PING_SYSCTL_CONF", filepath.Join(blocker, "sysctl.d", "60-mikrotik-nms-ping.conf"), // its directory cannot be made
		"PING_RANGE_PROC", filepath.Join(f.dir, "missing", "ping_group_range"),
		"PING_SYSCTL_APPLY", "")
	if !strings.Contains(r.stderr, "could not write") || !strings.Contains(r.stderr, "could not set") {
		t.Errorf("want warnings that the drop-in and the range could not be set:\n%s%s", r.stdout, r.stderr)
	}

	r = sh(t, f.env, `allow_ping_sockets no-such-user-mikrotik-nms; echo "EXIT 0"`)
	if r.code != 0 || !strings.Contains(r.stdout, "EXIT 0") || !strings.Contains(r.stderr, "no user") {
		t.Errorf("a missing user: exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}

// A sysctl.d file sorting after the drop-in that sets the range wins at boot
// (systemd-sysctl applies only the last assignment of a key): say so. One
// sorting before — a vendor default — does not.
func TestAllowPingSocketsWarnsOfALaterAssignment(t *testing.T) {
	f := newFixture(t, "1 0")
	dir := f.env["PING_SYSCTL_DIRS"]
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "50-default.conf"), []byte("-net.ipv4.ping_group_range = 0 2147483647\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := f.allow(t)
	if strings.Contains(r.stderr, "wins at boot") {
		t.Errorf("a vendor default before the drop-in was taken for an override:\n%s", r.stderr)
	}
	if err := os.WriteFile(f.proc, []byte("1 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.conf); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "99-local.conf"), []byte("net.ipv4.ping_group_range = 5 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = f.allow(t)
	if !strings.Contains(r.stderr, "99-local.conf sets net.ipv4.ping_group_range") {
		t.Errorf("a later assignment was not named:\n%s", r.stderr)
	}
}

// install.sh runs the step after the service user exists, guarded so that a
// missing helper only warns.
func TestInstallShRunsThePingStep(t *testing.T) {
	b, err := os.ReadFile(repoFile(t, "deploy/lxc/install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	user := strings.Index(s, "useradd --system")
	step := strings.Index(s, `if [[ -f "$SCRIPT_DIR/ping-sockets.sh" ]]; then`)
	source := strings.Index(s, `. "$SCRIPT_DIR/ping-sockets.sh"`)
	call := strings.Index(s, `allow_ping_sockets "$SERVICE_USER" || true`)
	if user < 0 || step < user || source < step || call < source {
		t.Errorf("install.sh must create the user, then (guarded) source ping-sockets.sh and call allow_ping_sockets: "+
			"useradd at %d, guard at %d, source at %d, call at %d", user, step, source, call)
	}
}
