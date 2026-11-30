package edgeproto

import (
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
)

// KindDeviceInfoSeen is what a device's info pass (Tier 6) read of it: one
// proplisted /system/resource/print — load, memory and uptime, the static
// details, and the class the probe judged from its facts. Subject is the
// device's ID; Body is a DeviceInfoSeen; ObservedAt is when the reply
// arrived. A failed read reports nothing. Applied by
// ingest.ApplyDeviceInfoSeen (the class with an audit row when it changed,
// then the device row's health and static details), which tells the browsers
// on device.health.
const KindDeviceInfoSeen Kind = "device_info.seen"

// DeviceInfoSeen is the body of KindDeviceInfoSeen.
type DeviceInfoSeen struct {
	// CPULoad is in percent; MemoryFree and MemoryTotal in bytes (0 when the
	// reply did not carry them); Uptime as the device prints it.
	CPULoad     int
	MemoryFree  int64
	MemoryTotal int64
	Uptime      string
	// Platform, Board, Version and Architecture are the static details
	// (platform, board-name, version, architecture-name).
	Platform     string
	Board        string
	Version      string
	Architecture string
	// Class is the class the probe stores, nil when it stores none: the
	// probe disagreed with the stored class and the change has not held for
	// long enough yet (the collect half's hysteresis).
	Class *ClassProbe
}

// ClassProbe is a class the info pass stores for its device.
type ClassProbe struct {
	// Class is the class to store; Previous the one stored before the probe
	// (devclass.C0Unknown when the device was never classified). They differ
	// when the probe changes the class, which goes to the audit log; equal,
	// the probe confirms the stored class and refreshes its time and facts.
	Class    devclass.Class
	Previous devclass.Class
	// Facts are the facts the class was judged from, the frequency the
	// highest ever seen; ProbedAt is when.
	Facts    devclass.ResourceFacts
	ProbedAt time.Time
}

// KindFirmwareSeen is a device's firmware as read by a proplisted
// /system/package/update/print and /system/routerboard/print (read-only; the
// info pass, or an admin's firmware action on its own session). Subject is
// the device's ID; Body is a FirmwareSeen. A read without an installed
// version is not reported. Applied by ingest.ApplyFirmwareSeen
// (firmware_status, compared with the stored release feed), which tells the
// browsers on firmware.update when an update has just become available.
const KindFirmwareSeen Kind = "firmware.seen"

// FirmwareSeen is the body of KindFirmwareSeen.
type FirmwareSeen struct {
	// Channel is the update channel, InstalledVersion the installed RouterOS
	// version.
	Channel          string
	InstalledVersion string
	// Routerboard: the device has RouterBOARD firmware and the read of it
	// answered; RouterboardCurrent and RouterboardUpgrade are then its
	// current-firmware and upgrade-firmware. Without it the stored values
	// stay as they are.
	Routerboard        bool
	RouterboardCurrent string
	RouterboardUpgrade string
}
