package edgeproto

import (
	"encoding"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var updateWire = flag.Bool("update", false, "rewrite testdata/wire from what the code produces")

var timeType = reflect.TypeFor[time.Time]()

// fill sets v to a value of its type with nothing left at zero: every field
// of a struct, two elements in a slice, a value behind every pointer, each
// one different (n counts them). It fails the test for a type that would not
// come back from JSON as it went — an unexported field, an interface, a
// function, a map with keys that are no strings — so that a new field of a
// body is either one that travels or a decision someone has to make here.
func fill(t *testing.T, v reflect.Value, path string, n *int) {
	t.Helper()
	*n++
	if v.Type() == timeType {
		v.Set(reflect.ValueOf(time.Date(2026, 3, 4, 5, 6, 7, 123456789, time.UTC).Add(time.Duration(*n) * time.Minute)))
		return
	}
	if _, custom := v.Addr().Interface().(encoding.TextUnmarshaler); custom {
		t.Errorf("%s: %s marshals itself; teach fill a value of it", path, v.Type())
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(fmt.Sprintf("s%d", *n))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(*n%100 + 1))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(*n%100 + 1))
	case reflect.Float32, reflect.Float64:
		v.SetFloat(float64(*n) + 0.5)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(t, v.Elem(), path, n)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		for i := range 2 {
			fill(t, v.Index(i), fmt.Sprintf("%s[%d]", path, i), n)
		}
	case reflect.Array:
		for i := range v.Len() {
			fill(t, v.Index(i), fmt.Sprintf("%s[%d]", path, i), n)
		}
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			t.Errorf("%s: a map keyed by %s does not travel as JSON", path, v.Type().Key())
			return
		}
		v.Set(reflect.MakeMap(v.Type()))
		key, elem := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(t, key, path+"[key]", n)
		fill(t, elem, path+"[value]", n)
		v.SetMapIndex(key, elem)
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if !f.IsExported() {
				t.Errorf("%s.%s is unexported: it would be lost on the way", path, f.Name)
				continue
			}
			if tag := f.Tag.Get("json"); tag == "-" {
				t.Errorf("%s.%s is left out of the JSON: it would be lost on the way", path, f.Name)
				continue
			}
			fill(t, v.Field(i), path+"."+f.Name, n)
		}
	default:
		t.Errorf("%s: a %s does not travel as JSON", path, v.Kind())
	}
}

// filled is an observation of kind with every field of its body set.
func filled(t *testing.T, kind Kind) Observation {
	t.Helper()
	bt, ok := BodyType(kind)
	if !ok {
		t.Fatalf("kind %q has no body type", kind)
	}
	body := reflect.New(bt).Elem()
	n := 0
	fill(t, body, bt.Name(), &n)
	return Observation{Kind: kind, Subject: "subject-of-" + string(kind), OwnerGen: 7,
		ObservedAt: time.Date(2026, 3, 4, 5, 6, 7, 987654321, time.UTC), UID: "0195c0de-0000-7000-8000-000000000001",
		Body: body.Interface()}
}

// Every stored kind has a body type, and nothing else has one: a kind that
// could not be put on the wire could not leave an edge.
func TestEveryStoredKindHasABodyType(t *testing.T) {
	kinds := Kinds()
	for _, k := range kinds {
		if _, ok := BodyType(k); !ok {
			t.Errorf("stored kind %q has no body type in bodyTypes", k)
		}
	}
	for k := range bodyTypes {
		if !slices.Contains(kinds, k) {
			t.Errorf("bodyTypes names %q, which is no stored kind", k)
		}
	}
	for _, k := range LiveKinds() {
		if _, ok := BodyType(k); ok {
			t.Errorf("live kind %q has a wire body type: live records are not stored or sent as records", k)
		}
	}
}

// An observation comes back from the wire as it went: every field of every
// kind's body, the envelope with it.
func TestEveryKindTravels(t *testing.T) {
	for _, kind := range Kinds() {
		o := filled(t, kind)
		rec, err := Encode(o)
		if err != nil {
			t.Errorf("%s: encode: %v", kind, err)
			continue
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Errorf("%s: marshal: %v", kind, err)
			continue
		}
		var back Record
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Errorf("%s: unmarshal: %v", kind, err)
			continue
		}
		got, err := Decode(back)
		if err != nil {
			t.Errorf("%s: decode: %v", kind, err)
			continue
		}
		if !reflect.DeepEqual(got, o) {
			t.Errorf("%s came back changed:\n got %+v\nwant %+v", kind, got, o)
		}
		// By value, as the apply functions assert it.
		if bt, _ := BodyType(kind); reflect.TypeOf(got.Body) != bt {
			t.Errorf("%s: decoded body is %T, want %s", kind, got.Body, bt)
		}
	}
}

// The wire format of every kind is pinned: a changed file is a change of
// what edges of the release before send, and of what this one expects.
func TestWireFormatIsPinned(t *testing.T) {
	dir := filepath.Join("testdata", "wire")
	update := *updateWire || os.Getenv("UPDATE_GOLDEN") != ""
	seen := map[string]bool{}
	for _, kind := range Kinds() {
		rec, err := Encode(filled(t, kind))
		if err != nil {
			t.Errorf("%s: %v", kind, err)
			continue
		}
		got, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, '\n')
		name := string(kind) + ".json"
		seen[name] = true
		path := filepath.Join(dir, name)
		if update {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s: %v (go test ./internal/edgeproto -run TestWireFormatIsPinned -update writes it)", kind, err)
			continue
		}
		if string(got) != string(want) {
			t.Errorf("the wire format of %s changed (%s). An edge of the release before still sends the old form: "+
				"keep reading it, or say why it may break, then rewrite the file with -update.\n got:\n%s\nwant:\n%s", kind, path, got, want)
		}
	}
	if update {
		return
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if !seen[f.Name()] {
			t.Errorf("%s pins a kind that no longer exists: remove it", filepath.Join(dir, f.Name()))
		}
	}
}

// What cannot be read back as the same observation is refused when it is
// written; what cannot be understood when it is read is told apart: a kind
// this build does not know (to be quarantined), and a body that is not the
// kind's.
func TestEncodeAndDecodeRefusals(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if _, err := Encode(Observation{Kind: "no.such.kind", Subject: "x", ObservedAt: at, Body: ClientSeen{}}); !errors.Is(err, ErrUnknownKind) {
		t.Errorf("encode of an unknown kind: %v, want ErrUnknownKind", err)
	}
	if _, err := Encode(Observation{Kind: KindPortsSnapshot, Subject: "x", ObservedAt: at}); !errors.Is(err, ErrUnknownKind) {
		t.Errorf("encode of a live kind: %v, want ErrUnknownKind", err)
	}
	for name, body := range map[string]any{"another kind's body": NeighborSeen{}, "a pointer": &ClientSeen{}, "nothing": nil} {
		if _, err := Encode(Observation{Kind: KindClientSeen, Subject: "x", ObservedAt: at, Body: body}); err == nil ||
			errors.Is(err, ErrUnknownKind) || !strings.Contains(err.Error(), "ClientSeen") {
			t.Errorf("encode of client.seen with %s: %v, want the body type named", name, err)
		}
	}

	if _, err := Decode(Record{Kind: "no.such.kind", Subject: "x", Body: json.RawMessage(`{}`)}); !errors.Is(err, ErrUnknownKind) {
		t.Errorf("decode of an unknown kind: %v, want ErrUnknownKind", err)
	}
	for name, body := range map[string]string{"no body": ``, "null": `null`, "not JSON": `{"IP":`, "an array": `[1,2]`, "a wrong type": `{"IP":7}`} {
		_, err := Decode(Record{Kind: KindClientSeen, Subject: "x", Body: json.RawMessage(body)})
		if err == nil || errors.Is(err, ErrUnknownKind) || !strings.Contains(err.Error(), string(KindClientSeen)) {
			t.Errorf("decode of client.seen with %s: %v, want an error naming the kind", name, err)
		}
	}

	// A field a newer writer added is ignored; one an older writer did not
	// send is the zero value.
	o, err := Decode(Record{Kind: KindAddressesSeen, Subject: "d", ObservedAt: at,
		Body: json.RawMessage(`{"Addresses":[{"Address":"192.0.2.1/24","AddedInALaterRelease":true}],"AlsoNew":1}`)})
	if err != nil {
		t.Fatalf("a body with fields this build does not know: %v", err)
	}
	if got := o.Body.(AddressesSeen); len(got.Addresses) != 1 || got.Addresses[0].Address != "192.0.2.1/24" || got.Addresses[0].Interface != "" {
		t.Errorf("decoded %+v", got)
	}
}

// The time of the read travels as an instant in UTC, whatever zone the
// reader's clock was in.
func TestObservedAtTravelsInUTC(t *testing.T) {
	zone := time.FixedZone("somewhere", 3*3600+1800)
	local := time.Date(2026, 3, 4, 8, 36, 7, 5, zone)
	rec, err := Encode(Observation{Kind: KindAddressesSeen, Subject: "d", ObservedAt: local, Body: AddressesSeen{}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(rec)
	if !strings.Contains(string(raw), `"observed_at":"2026-03-04T05:06:07.000000005Z"`) {
		t.Errorf("record = %s, want the time in UTC with its nanoseconds", raw)
	}
	var back Record
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if o, err := Decode(back); err != nil || !o.ObservedAt.Equal(local) {
		t.Errorf("decoded %v (%v), want the instant %v", o.ObservedAt, err, local)
	}
}
