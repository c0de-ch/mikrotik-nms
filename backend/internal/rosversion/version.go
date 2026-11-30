// Package rosversion parses and compares RouterOS versions, and holds the one
// rule of firmware availability: the newest version of a device's update
// channel against the version the device reports installed. Pure — no I/O —
// so the apply half (internal/ingest) can judge a firmware read without
// linking the release feed's HTTP client (internal/firmware).
package rosversion

import (
	"regexp"
	"strconv"
	"strings"
)

// Version is a parsed RouterOS version: dotted numbers plus an optional
// pre-release (beta < rc < release).
type Version struct {
	Nums []int
	Pre  int // 0 beta, 1 rc, 2 release
	PreN int
}

var versionRe = regexp.MustCompile(`^(\d+(?:\.\d+)*)(?:(beta|rc)(\d+))?$`)

// ParseVersion parses "7.16.2", "7.17rc3", "7.17beta2" (and tolerates a
// trailing " (stable)" as /system/resource prints it).
func ParseVersion(s string) (Version, bool) {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, ' '); i >= 0 {
		s = s[:i]
	}
	m := versionRe.FindStringSubmatch(s)
	if m == nil {
		return Version{}, false
	}
	var v Version
	for _, p := range strings.Split(m[1], ".") {
		n, err := strconv.Atoi(p)
		if err != nil || n > 1_000_000 {
			return Version{}, false
		}
		v.Nums = append(v.Nums, n)
	}
	switch m[2] {
	case "beta":
		v.Pre = 0
	case "rc":
		v.Pre = 1
	default:
		v.Pre = 2
	}
	if m[3] != "" {
		n, err := strconv.Atoi(m[3])
		if err != nil || n > 1_000_000 {
			return Version{}, false
		}
		v.PreN = n
	}
	return v, true
}

// Compare returns -1, 0 or 1 as a is older than, equal to or newer than b.
// Missing trailing numbers count as 0 (7.17 == 7.17.0).
func (a Version) Compare(b Version) int {
	n := max(len(a.Nums), len(b.Nums))
	for i := range n {
		var x, y int
		if i < len(a.Nums) {
			x = a.Nums[i]
		}
		if i < len(b.Nums) {
			y = b.Nums[i]
		}
		if x != y {
			return sign(x - y)
		}
	}
	if a.Pre != b.Pre {
		return sign(a.Pre - b.Pre)
	}
	return sign(a.PreN - b.PreN)
}

func sign(d int) int {
	switch {
	case d < 0:
		return -1
	case d > 0:
		return 1
	}
	return 0
}

// UpdateAvailable reports whether newest is a newer version than installed.
// Unparseable input is never an update: a wrong "update available" would
// send an admin into an upgrade job for nothing.
func UpdateAvailable(installed, newest string) bool {
	a, ok := ParseVersion(installed)
	if !ok {
		return false
	}
	b, ok := ParseVersion(newest)
	if !ok {
		return false
	}
	return b.Compare(a) > 0
}

// Newest is the availability rule for a device on channel with installed
// as its installed version, against releases (channel → newest version, the
// stored release feed): the channel's newest version, nil while it is
// unknown, and whether it is an update. The feed is RouterOS 7's
// (NEWESTa7.*): a v6 device on "stable" is not offered 7.x as an update —
// that is a major upgrade its job would not perform ("already up to date").
func Newest(releases map[string]string, channel, installed string) (latest *string, available bool) {
	v, ok := releases[channel]
	if !ok || v == "" {
		return nil, false
	}
	if iv, ok := ParseVersion(installed); !ok || len(iv.Nums) == 0 || iv.Nums[0] != 7 {
		return nil, false
	}
	return &v, UpdateAvailable(installed, v)
}
