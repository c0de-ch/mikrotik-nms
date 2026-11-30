package edgeproto

import "time"

// KindLivenessChecked is the result of one liveness check of a device: a TCP
// connect to its API port (two tries), every health interval, paused or not.
// Subject is the device's ID; Body is a LivenessChecked; ObservedAt is when
// the check ended. Applied by ingest.ApplyLivenessChecked, which owns the
// device's status: online and last_seen now when it answered; otherwise
// "unknown" (not responding) while its last contact is within the grace
// period, "offline" after it — last_seen untouched, so it keeps meaning the
// last successful contact. It tells the browsers on device.health.
const KindLivenessChecked Kind = "device.liveness"

// LivenessChecked is the body of KindLivenessChecked.
type LivenessChecked struct {
	// Reachable: the API port answered.
	Reachable bool
	// Error is why it did not, "" when it did.
	Error string
	// OfflineAfter is the grace period (offline_threshold_seconds): how long
	// after its last contact an unreachable device is still "not
	// responding" rather than offline.
	OfflineAfter time.Duration
}
