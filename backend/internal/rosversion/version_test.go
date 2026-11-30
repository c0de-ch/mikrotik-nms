package rosversion

import "testing"

func TestCompareVersions(t *testing.T) {
	order := []string{"7.15", "7.16beta1", "7.16beta2", "7.16rc1", "7.16rc3", "7.16", "7.16.1", "7.16.2", "7.17beta2", "7.17rc3", "7.17", "8.0"}
	for i := range order {
		for j := range order {
			a, ok1 := ParseVersion(order[i])
			b, ok2 := ParseVersion(order[j])
			if !ok1 || !ok2 {
				t.Fatalf("parse %q / %q", order[i], order[j])
			}
			want := sign(i - j)
			if got := a.Compare(b); got != want {
				t.Errorf("Compare(%s, %s) = %d, want %d", order[i], order[j], got, want)
			}
		}
	}
	a, _ := ParseVersion("7.17")
	b, _ := ParseVersion("7.17.0")
	if a.Compare(b) != 0 {
		t.Error("7.17 and 7.17.0 must be equal")
	}
	if v, ok := ParseVersion("7.16.2 (stable)"); !ok || v.Compare(Version{Nums: []int{7, 16, 2}, Pre: 2}) != 0 {
		t.Error("the /system/resource form must parse")
	}
	for _, bad := range []string{"", "x", "7.", "7.16-rc1", "7.16rc", "v7.16", "7.16alpha1"} {
		if _, ok := ParseVersion(bad); ok {
			t.Errorf("ParseVersion(%q) accepted", bad)
		}
	}
}

func TestUpdateAvailable(t *testing.T) {
	for _, c := range []struct {
		installed, newest string
		want              bool
	}{
		{"7.16.2", "7.17", true},
		{"7.17rc3", "7.17", true},
		{"7.17", "7.17", false},
		{"7.18beta2", "7.17", false}, // newer than the channel: no downgrade offered
		{"", "7.17", false},
		{"7.16", "", false},
		{"garbage", "7.17", false},
	} {
		if got := UpdateAvailable(c.installed, c.newest); got != c.want {
			t.Errorf("UpdateAvailable(%q, %q) = %v, want %v", c.installed, c.newest, got, c.want)
		}
	}
}

// The feed is RouterOS 7's: a v6 device is never offered 7.x; a channel the
// feed has not answered yet has no newest version.
func TestNewest(t *testing.T) {
	releases := map[string]string{"stable": "7.17", "long-term": "7.12.2"}
	if latest, avail := Newest(releases, "long-term", "6.49.17"); avail || latest != nil {
		t.Errorf("v6 on long-term: latest=%v avail=%v", latest, avail)
	}
	if _, avail := Newest(releases, "stable", "7.16.2"); !avail {
		t.Error("7.16.2 on stable should be offered 7.17")
	}
	if latest, avail := Newest(releases, "testing", "7.16.2"); avail || latest != nil {
		t.Errorf("unknown channel: latest=%v avail=%v", latest, avail)
	}
	if latest, avail := Newest(releases, "stable", "7.17"); avail || latest == nil || *latest != "7.17" {
		t.Errorf("up to date: latest=%v avail=%v", latest, avail)
	}
}
