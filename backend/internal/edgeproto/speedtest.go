package edgeproto

// SpeedTestSpec is one enabled speed test: a download the device DeviceID
// runs itself, from URL, sourced from SrcAddress when that is not "".
type SpeedTestSpec struct {
	ID         string
	DeviceID   string
	URL        string
	SrcAddress string
}

// KindSpeedTestRun is the outcome of one run of a speed test: the throughput
// the device measured (/tool/fetch output=none on a session of its own), or
// why there is none. Every run reports one, also a run that could not start
// (the device gone, offline, refusing the fetch), so the series shows why it
// has a hole; a paused device's test does not run and reports nothing.
// Subject is the test's ID; Body is a SpeedTestRun; ObservedAt is when the
// run ended, which is the sample's recorded_at. Applied by
// ingest.ApplySpeedTestRun (speed_samples), which tells the browsers on
// connectivity.speed.
const KindSpeedTestRun Kind = "speed_test.run"

// SpeedTestRun is the body of KindSpeedTestRun.
type SpeedTestRun struct {
	DeviceID string
	// Mbps is nil when there is no figure; Error says why.
	Mbps       *float64
	Bytes      int64
	DurationMs int64
	Error      string
}
