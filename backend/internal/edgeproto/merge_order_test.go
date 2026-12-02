package edgeproto_test

import (
	"math/rand"
	"reflect"
	"testing"

	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/edgeproto/edgeprototest"
)

// The parts of a minute give the same record in whatever order they are
// merged — left to right or as a merge of merges: an edge's backlog and
// another owner's share may arrive in any.
func TestMinuteMergesDoNotDependOnTheOrder(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for round := 0; round < 300; round++ {
		ports := edgeprototest.PortMinuteParts(rng, "rtr", "ether1", 2+rng.Intn(4))
		wantPort := edgeprototest.MergedPort(ports)
		devs := edgeprototest.DeviceMinuteParts(rng, "rtr", 2+rng.Intn(4))
		wantDev := edgeprototest.MergedDevice(devs)
		for shuffle := 0; shuffle < 6; shuffle++ {
			rng.Shuffle(len(ports), func(i, j int) { ports[i], ports[j] = ports[j], ports[i] })
			if got := edgeprototest.MergedPort(ports); !reflect.DeepEqual(got, wantPort) {
				t.Fatalf("round %d: port-minute parts merged in another order give\n %+v, want\n %+v", round, got, wantPort)
			}
			if got := portsRightToLeft(ports); !reflect.DeepEqual(got, wantPort) {
				t.Fatalf("round %d: port-minute parts merged right to left give\n %+v, want\n %+v", round, got, wantPort)
			}
			rng.Shuffle(len(devs), func(i, j int) { devs[i], devs[j] = devs[j], devs[i] })
			if got := edgeprototest.MergedDevice(devs); !edgeprototest.SameDeviceMinute(got, wantDev) {
				t.Fatalf("round %d: device-minute parts merged in another order give\n %+v, want\n %+v", round, got, wantDev)
			}
			if got := devicesRightToLeft(devs); !edgeprototest.SameDeviceMinute(got, wantDev) {
				t.Fatalf("round %d: device-minute parts merged right to left give\n %+v, want\n %+v", round, got, wantDev)
			}
		}
	}
}

func portsRightToLeft(parts []edgeproto.PortMinute) edgeproto.PortMinute {
	out := parts[len(parts)-1]
	for i := len(parts) - 2; i >= 0; i-- {
		out = parts[i].Merge(out)
	}
	return out
}

func devicesRightToLeft(parts []edgeproto.DeviceMinute) edgeproto.DeviceMinute {
	out := parts[len(parts)-1]
	for i := len(parts) - 2; i >= 0; i-- {
		out = parts[i].Merge(out)
	}
	return out
}
