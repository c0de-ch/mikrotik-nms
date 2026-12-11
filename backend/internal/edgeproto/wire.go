package edgeproto

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"
)

// The wire format: an Observation as it leaves the process that read the
// devices — in an edge's outbox, and on its way to central. A Record is the
// Observation with its body as JSON; the kind says which body type it is.
//
// Edge and central are built from one repository but need not run the same
// release, so the format is pinned (testdata/wire: one filled record per
// kind) and read leniently: a field the reader does not know is ignored, a
// field the writer did not send is the zero value. Renaming or retyping a
// body field is a change of the format — the golden files show it.

// Record is an Observation in its wire form.
type Record struct {
	Kind     Kind   `json:"kind"`
	Subject  string `json:"subject"`
	OwnerGen int64  `json:"owner_gen,omitempty"`
	// ObservedAt travels in UTC with nanoseconds.
	ObservedAt time.Time       `json:"observed_at"`
	UID        string          `json:"uid,omitempty"`
	Body       json.RawMessage `json:"body"`
}

// ErrUnknownKind is Decode's error for a record of a kind this build has no
// body type for: a newer writer's, or not a record at all. The receiver
// quarantines it; it is no reason to stop a stream.
var ErrUnknownKind = errors.New("edgeproto: unknown kind")

// bodyTypes is the body type of every stored kind (Kinds), by value.
var bodyTypes = map[Kind]reflect.Type{
	KindClientSeen:            reflect.TypeFor[ClientSeen](),
	KindClientRefreshed:       reflect.TypeFor[ClientRefreshed](),
	KindNeighborSeen:          reflect.TypeFor[NeighborSeen](),
	KindUplinksSeen:           reflect.TypeFor[UplinksSeen](),
	KindPortHostsSeen:         reflect.TypeFor[PortHostsSeen](),
	KindBridgePresenceSeen:    reflect.TypeFor[BridgePresenceSeen](),
	KindRelationsSeen:         reflect.TypeFor[RelationsSeen](),
	KindDeviceLoadSeen:        reflect.TypeFor[DeviceLoadSeen](),
	KindSpeedTestRun:          reflect.TypeFor[SpeedTestRun](),
	KindProbePing:             reflect.TypeFor[ProbePing](),
	KindProbeSignal:           reflect.TypeFor[ProbeSignal](),
	KindTracerouteRun:         reflect.TypeFor[TracerouteRun](),
	KindDeviceInfoSeen:        reflect.TypeFor[DeviceInfoSeen](),
	KindFirmwareSeen:          reflect.TypeFor[FirmwareSeen](),
	KindLivenessChecked:       reflect.TypeFor[LivenessChecked](),
	KindBridgesSeen:           reflect.TypeFor[BridgesSeen](),
	KindBridgeVLANsSeen:       reflect.TypeFor[BridgeVLANsSeen](),
	KindPortStatesSeen:        reflect.TypeFor[PortStatesSeen](),
	KindLoopEvent:             reflect.TypeFor[LoopEvent](),
	KindDeviceFindingSeen:     reflect.TypeFor[DeviceFindingSeen](),
	KindNetworkHealthSummary:  reflect.TypeFor[NetworkHealthSummary](),
	KindWifiEvent:             reflect.TypeFor[WifiEvent](),
	KindWifiClientSeen:        reflect.TypeFor[WifiClientSeen](),
	KindWifiRegistrationsSeen: reflect.TypeFor[WifiRegistrationsSeen](),
	KindInterfacesSeen:        reflect.TypeFor[InterfacesSeen](),
	KindPortMinutesSeen:       reflect.TypeFor[PortMinutesSeen](),
	KindDeviceMinutesSeen:     reflect.TypeFor[DeviceMinutesSeen](),
	KindAuditPassStarted:      reflect.TypeFor[AuditPassStarted](),
	KindAuditPassFinished:     reflect.TypeFor[AuditPassFinished](),
	KindAuditPassesCutOff:     reflect.TypeFor[AuditPassesCutOff](),
	KindAddressesSeen:         reflect.TypeFor[AddressesSeen](),
}

// BodyType is the body type of a stored kind; ok is false for a kind that is
// not stored (a live kind, an unknown one).
func BodyType(k Kind) (t reflect.Type, ok bool) {
	t, ok = bodyTypes[k]
	return t, ok
}

// Encode is o in its wire form. It refuses what could not be read back as
// the same observation: a kind that is not stored, and a body that is not
// the kind's body type by value.
func Encode(o Observation) (Record, error) {
	want, ok := bodyTypes[o.Kind]
	if !ok {
		return Record{}, fmt.Errorf("%w %q", ErrUnknownKind, o.Kind)
	}
	if got := reflect.TypeOf(o.Body); got != want {
		return Record{}, fmt.Errorf("edgeproto: %s %q: body is %T, want %s", o.Kind, o.Subject, o.Body, want)
	}
	body, err := json.Marshal(o.Body)
	if err != nil {
		return Record{}, fmt.Errorf("edgeproto: %s %q: %w", o.Kind, o.Subject, err)
	}
	return Record{Kind: o.Kind, Subject: o.Subject, OwnerGen: o.OwnerGen, ObservedAt: o.ObservedAt.UTC(), UID: o.UID, Body: body}, nil
}

// Decode is the observation r stands for, its body the kind's body type by
// value, as the apply functions take it. A kind without a body type is
// ErrUnknownKind; a body that is not JSON of the kind's shape is an error
// naming the kind. Fields of the body this build does not know are ignored.
func Decode(r Record) (Observation, error) {
	want, ok := bodyTypes[r.Kind]
	if !ok {
		return Observation{}, fmt.Errorf("%w %q", ErrUnknownKind, r.Kind)
	}
	body := reflect.New(want)
	raw := bytes.TrimSpace(r.Body)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return Observation{}, fmt.Errorf("edgeproto: %s %q: no body", r.Kind, r.Subject)
	}
	if err := json.Unmarshal(raw, body.Interface()); err != nil {
		return Observation{}, fmt.Errorf("edgeproto: %s %q: %w", r.Kind, r.Subject, err)
	}
	return Observation{Kind: r.Kind, Subject: r.Subject, OwnerGen: r.OwnerGen, ObservedAt: r.ObservedAt, UID: r.UID,
		Body: body.Elem().Interface()}, nil
}
