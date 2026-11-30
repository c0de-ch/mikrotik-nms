package poller

import (
	"testing"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
)

// The hysteresis: the first classification applies at once; a change only
// when a probe at least 24 h after the first disagreeing one still agrees
// with it, every probe in between agreeing too; a probe without facts says
// nothing.
func TestClassGateHysteresis(t *testing.T) {
	t0 := at(12, 0, 0)
	steps := []struct {
		name           string
		at             time.Duration
		current, probe devclass.Class
		want           classVerdict
		started        bool
	}{
		{"first classification is immediate", 0, devclass.C0Unknown, devclass.C3, classApply, false},
		{"an agreeing probe confirms", time.Hour, devclass.C3, devclass.C3, classConfirm, false},
		{"a change starts a candidate", 2 * time.Hour, devclass.C3, devclass.C2, classHold, true},
		{"the candidate holds under 24 h", 25 * time.Hour, devclass.C3, devclass.C2, classHold, false},
		{"a probe without facts says nothing", 25*time.Hour + time.Minute, devclass.C3, devclass.C0Unknown, classHold, false},
		{"24 h after the first: applied", 26 * time.Hour, devclass.C3, devclass.C2, classApply, false},
		{"the next change starts over", 27 * time.Hour, devclass.C2, devclass.C1, classHold, true},
		{"a probe back on the stored class drops it", 30 * time.Hour, devclass.C2, devclass.C2, classConfirm, false},
		{"so 24 h after the first C1 is not enough", 51 * time.Hour, devclass.C2, devclass.C1, classHold, true},
		{"a different candidate restarts the clock", 60 * time.Hour, devclass.C2, devclass.C3, classHold, true},
		{"…and needs its own 24 h", 75*time.Hour + time.Minute, devclass.C2, devclass.C3, classHold, false},
		{"…which it gets", 84 * time.Hour, devclass.C2, devclass.C3, classApply, false},
	}
	g := newClassGate()
	for _, st := range steps {
		got, started := g.judge("sw", st.current, st.probe, t0.Add(st.at))
		if got != st.want || (started != nil) != st.started {
			t.Errorf("%s: verdict %d (started %v), want %d (started %v)", st.name, got, started != nil, st.want, st.started)
		}
	}
	g.forget(map[string]bool{})
	if len(g.pending) != 0 {
		t.Error("forget must drop deleted devices' candidates")
	}
}
