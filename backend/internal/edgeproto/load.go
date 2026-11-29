package edgeproto

// KindDeviceLoadSeen is a device's load as one quiet-window sample found it
// (/system/resource/print proplisted to cpu-load, free-memory and uptime;
// the CPU sampler's Tier 1, once a minute). Subject is the device's ID; Body
// is a DeviceLoadSeen; ObservedAt is when the reply arrived. A failed read
// reports nothing, and neither does the post-poll sample (Tier 1c), which
// goes to the device-load recorder alone. Applied by
// ingest.ApplyDeviceLoadSeen (the device row's cpu_load, memory_used and
// uptime), which tells the browsers on device.health.
const KindDeviceLoadSeen Kind = "device_load.seen"

// DeviceLoadSeen is the body of KindDeviceLoadSeen.
type DeviceLoadSeen struct {
	// CPULoad is in percent, 0..100.
	CPULoad int
	// FreeMemory is the free memory in bytes; HasFreeMemory: the reply
	// carried it. The memory in use is worked out where the sample is
	// applied, from the device's total.
	FreeMemory    int64
	HasFreeMemory bool
	// Uptime is the uptime as the device prints it ("1w2d3h4m5s"), "" when
	// the reply carried none.
	Uptime string
}
