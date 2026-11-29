package poller

import (
	"context"
	"log"
	"runtime/debug"
	"sync"
	"time"

	"github.com/mikrotik-nms/backend/internal/devclass"
	"github.com/mikrotik-nms/backend/internal/edgeproto"
	"github.com/mikrotik-nms/backend/internal/routeros"
)

// CPU telemetry (design §2.5, Appendix B Tier 1 and 1c).
//
// Tier 1, the quiet-window sample: per device, once per minute, one
// /system/resource/print proplisted to cpu-load, free-memory and uptime. It
// is taken only once the device has been left alone for cpuQuietWindow —
// the NMS's own burst (a counter read is a 1–2 s spike on a small switch)
// must not be what the sample measures — and after cpuQuietMaxWait of
// waiting regardless, so a device that is never quiet still has a reading.
//
// Tier 1c, the post-poll sample: every 10 min, one cpu-load print
// cpuPostDelay after a Tier 0 read, stored apart (device_minutes.cpu_post).
// Next to the quiet-window line it shows what the NMS's read does to the CPU.
//
// That is the whole wire cost of this loop: one cheap command per device per
// minute plus one per 10 minutes. Neither runs on a paused device, an offline
// one, or one without a live pooled session.
const (
	cpuQuietWindow  = 3 * time.Second
	cpuQuietMaxWait = 10 * time.Second
	cpuPostDelay    = 3 * time.Second
	// cpuPostSlack is how late after cpuPostDelay the post-poll sample may
	// still be taken; a read the loop notices later than that is not
	// followed (the next one is).
	cpuPostSlack = 2 * time.Second
	// cpuFastTick is how often the loop looks again while a sample waits
	// for its moment; the device list is still re-read every pollerTick.
	cpuFastTick = time.Second
	// cpuStartupDelay lets the info loop dial the pool first.
	cpuStartupDelay = 12 * time.Second
	// Fleet-wide defaults of the two tiers (the class plan has the same
	// values for every class).
	defaultCPUInterval     = 60 * time.Second
	defaultCPUPostInterval = 10 * time.Minute
)

// SampleRecorder is what the CPU sampler tells the device-load recorder
// (LoadRecorder, which makes the device_minutes rows) and asks of it.
type SampleRecorder interface {
	// NotePaused records that an admin pause was in force for deviceID at t.
	NotePaused(deviceID string, t time.Time)
	// AddSample records a quiet-window sample taken at t. On a device's first
	// sample the recorder reads its last stored uptime from the database, so
	// that a reboot while the NMS was down shows.
	AddSample(deviceID string, t time.Time, s routeros.LoadSample)
	// AddPostSample records the CPU load of a post-poll sample taken at t.
	AddPostSample(deviceID string, t time.Time, cpu int)
	// LastCommandEnd is when deviceID's last command ended (zero: none seen):
	// the quiet window counts from it.
	LastCommandEnd(deviceID string) time.Time
}

// CounterReads says when each device's last counter read (Tier 0) ended,
// which the post-poll sample follows: PortStatsCollector.LastTier0, from the
// collector's memory.
type CounterReads interface {
	LastTier0(deviceID string) time.Time
}

// cpuDevice is the sampler's per-device memory.
type cpuDevice struct {
	// slot is the Tier 1 slot last served (sampled, or passed over on first
	// sight); zero = the device was never seen with the tier running.
	slot time.Time
	// pendingSince is when the current slot's sample could first have run
	// (the quiet-window wait counts from it); zero = nothing pending.
	pendingSince time.Time
	// busy: a sample of this device is in flight.
	busy bool
	// ownEnd is when this sampler's last command to the device ended.
	ownEnd time.Time
	// postT0 is the Tier 0 read the last post-poll sample followed.
	postT0 time.Time
}

// CPUSampler runs Tier 1 and Tier 1c. It is a collect half built on the seams
// (Seams): the devices come from Config, each read goes through Exec, and a
// quiet-window sample is reported to Sink as one KindDeviceLoadSeen, whose
// apply half stores it on the device row and then tells the browsers. Both
// samples also go into the device-load recorder (SampleRecorder).
type CPUSampler struct {
	config edgeproto.ConfigSource
	exec   routeros.DeviceExec
	sink   edgeproto.Sink

	load     SampleRecorder
	counters CounterReads // nil: there is no post-poll sample
	// closeSession closes a device's session after a panic while a sample of
	// it was handled.
	closeSession sessionCloser

	// Test seams: the clock, the slot phase and how a sample is run (a
	// goroutine; tests run it inline). reg is where the next runs are
	// published, postClock the post-poll tier's schedule.
	now       func() time.Time
	phase     func(deviceID string) uint64
	spawn     func(func())
	reg       *ScheduleRegistry
	postClock *tierClock

	mu        sync.Mutex
	devs      map[string]*cpuDevice
	devices   []edgeproto.DeviceSpec // cached list
	devicesAt time.Time
	lastLog   logTimes
}

// NewCPUSampler builds the sampler on s; Run starts it. load is the
// device-load recorder, counters says when each device's last counter read
// ended (nil: no post-poll samples), closeSession ends a device's session
// after a panic in a sample of it (nil: nothing does), now is the loop's clock
// (nil: time.Now).
func NewCPUSampler(s Seams, load SampleRecorder, counters CounterReads, closeSession func(deviceID string),
	now func() time.Time) *CPUSampler {
	if now == nil {
		now = time.Now
	}
	return &CPUSampler{
		config: s.Config, exec: s.Exec, sink: s.Sink,
		load: load, counters: counters, closeSession: closeSession,
		now:       now,
		phase:     devclass.Phase,
		spawn:     func(f func()) { go f() },
		reg:       Schedule(),
		postClock: newTierClock(Schedule()),
		devs:      make(map[string]*cpuDevice),
		lastLog:   make(logTimes),
	}
}

// Run drives the loop until ctx is done.
func (s *CPUSampler) Run(ctx context.Context) {
	if !sleepCtx(ctx, cpuStartupDelay) {
		return
	}
	for {
		now := s.now()
		wake := s.safeTick(ctx, now)
		wait := min(max(wake.Sub(now), 200*time.Millisecond), pollerTick)
		if !sleepCtx(ctx, wait) {
			return
		}
	}
}

func (s *CPUSampler) safeTick(ctx context.Context, now time.Time) (wake time.Time) {
	wake = now.Add(pollerTick)
	defer func() {
		if r := recover(); r != nil {
			log.Printf("poller cpu: panic in tick: %v\n%s", r, debug.Stack())
		}
	}()
	return s.tick(ctx, now)
}

// deviceList returns the devices as Config describes them, asked at most
// every pollerTick: the loop may wake every second while a sample waits, and
// that must not become a device-list query per second. So a device's pause and
// cadence are as of that listing: a pause that ends is seen at the next one.
func (s *CPUSampler) deviceList(now time.Time) []edgeproto.DeviceSpec {
	s.mu.Lock()
	fresh := s.devices != nil && now.Sub(s.devicesAt) < pollerTick && !now.Before(s.devicesAt)
	devices := s.devices
	s.mu.Unlock()
	if fresh {
		return devices
	}
	devices, err := s.config.Devices()
	if err != nil {
		log.Printf("poller cpu: list devices: %v", err)
		return nil
	}
	if devices == nil {
		devices = []edgeproto.DeviceSpec{}
	}
	keep := specIDs(devices)
	s.postClock.retain(keep)
	s.mu.Lock()
	s.devices, s.devicesAt = devices, now
	for id := range s.devs {
		if !keep[id] {
			delete(s.devs, id)
		}
	}
	s.mu.Unlock()
	return devices
}

func (s *CPUSampler) stateLocked(id string) *cpuDevice {
	st := s.devs[id]
	if st == nil {
		st = &cpuDevice{}
		s.devs[id] = st
	}
	return st
}

// tick runs, per device, the samples whose moment has come, and returns when
// the loop should look again: the next moment a waiting sample may run, at
// most a pollerTick ahead.
func (s *CPUSampler) tick(ctx context.Context, now time.Time) time.Time {
	wake := now.Add(pollerTick)
	sooner := func(t time.Time) {
		if t.Before(wake) {
			wake = t
		}
	}
	for _, dev := range s.deviceList(now) {
		if dev.Paused {
			s.load.NotePaused(dev.ID, now)
		}
		var cpuIv, postIv time.Duration
		if dev.Online {
			cpuIv = dev.RunInterval(devclass.TierCPU)
			postIv = dev.RunInterval(devclass.TierCPUPost)
		}
		// The post-poll sample first: when both fall together, the
		// quiet-window sample then waits out its 3 s after it.
		s.tickPost(ctx, dev, postIv, now, sooner)
		s.tickQuiet(ctx, dev, cpuIv, now, sooner)
	}
	return wake
}

// tickQuiet runs dev's Tier 1 sample when its slot has come and the device
// is quiet (or was waited for long enough). A slot is served at most once; a
// device first seen mid-slot waits for its next one, so a start does not
// sample the whole fleet in one burst.
func (s *CPUSampler) tickQuiet(ctx context.Context, dev edgeproto.DeviceSpec, interval time.Duration, now time.Time,
	sooner func(time.Time)) {
	s.mu.Lock()
	st := s.stateLocked(dev.ID)
	if interval <= 0 {
		st.pendingSince = time.Time{}
		s.mu.Unlock()
		s.reg.clear(dev.ID, devclass.TierCPU)
		return
	}
	slot := devclass.SlotAt(now, interval, s.phase(dev.ID))
	next := slot.Add(interval)
	if st.slot.IsZero() {
		st.slot = slot
	}
	if !slot.After(st.slot) || st.busy {
		s.mu.Unlock()
		s.reg.set(dev.ID, devclass.TierCPU, next)
		sooner(next)
		return
	}
	ownEnd := st.ownEnd
	s.mu.Unlock()

	run := s.exec.Device(ctx, dev.ID)
	if run == nil {
		// No live session: the slot stays open and is looked at again each
		// tick; the wait starts when a session is there.
		s.mu.Lock()
		st.pendingSince = time.Time{}
		s.mu.Unlock()
		s.reg.set(dev.ID, devclass.TierCPU, now.Add(pollerTick))
		return
	}

	s.mu.Lock()
	if st.pendingSince.IsZero() {
		st.pendingSince = now
	}
	quietAt := maxTime(s.load.LastCommandEnd(dev.ID), ownEnd).Add(cpuQuietWindow)
	deadline := st.pendingSince.Add(cpuQuietMaxWait)
	if now.Before(quietAt) && now.Before(deadline) {
		s.mu.Unlock()
		at := minTime(quietAt, deadline)
		s.reg.set(dev.ID, devclass.TierCPU, at)
		sooner(at)
		return
	}
	st.slot, st.pendingSince, st.busy = slot, time.Time{}, true
	s.mu.Unlock()
	s.reg.set(dev.ID, devclass.TierCPU, next)
	s.spawn(func() { s.sample(ctx, dev, run) })
}

// tickPost runs dev's post-poll sample when it is due and a Tier 0 read
// ended cpuPostDelay ago. While it is due and no such read is at hand, the
// loop looks again every second so the delay is met to the second.
func (s *CPUSampler) tickPost(ctx context.Context, dev edgeproto.DeviceSpec, interval time.Duration, now time.Time,
	sooner func(time.Time)) {
	if !s.postClock.due(dev.ID, devclass.TierCPUPost, interval, now) {
		return
	}
	s.mu.Lock()
	st := s.stateLocked(dev.ID)
	busy, followed := st.busy, st.postT0
	s.mu.Unlock()
	if busy {
		sooner(now.Add(cpuFastTick))
		return
	}
	t0 := s.lastCounterRead(dev.ID)
	age := now.Sub(t0)
	switch {
	case t0.IsZero() || !t0.After(followed) || age >= cpuPostDelay+cpuPostSlack || age < 0:
		sooner(now.Add(cpuFastTick)) // wait for the next read
		return
	case age < cpuPostDelay:
		sooner(t0.Add(cpuPostDelay))
		return
	}
	run := s.exec.Device(ctx, dev.ID)
	if run == nil {
		s.postClock.retryAt(dev.ID, devclass.TierCPUPost, now.Add(noClientRetry))
		return
	}
	s.mu.Lock()
	st.postT0, st.busy = t0, true
	s.mu.Unlock()
	s.spawn(func() { s.samplePost(dev, run, interval) })
}

// lastCounterRead is when deviceID's last Tier 0 read ended; zero when there
// was none or nobody says (counters nil).
func (s *CPUSampler) lastCounterRead(deviceID string) time.Time {
	if s.counters == nil {
		return time.Time{}
	}
	return s.counters.LastTier0(deviceID)
}

// done marks the end of a sample command to deviceID at end.
func (s *CPUSampler) done(deviceID string, end time.Time) {
	s.mu.Lock()
	if st := s.devs[deviceID]; st != nil {
		st.busy = false
		st.ownEnd = end
	}
	s.mu.Unlock()
}

// recoverSample keeps a panic in one device's sample from taking the loop
// (or the process) down, and closes the device's session.
func (s *CPUSampler) recoverSample(dev edgeproto.DeviceSpec) {
	if r := recover(); r != nil {
		log.Printf("poller cpu: panic sampling %s (%s): %v\n%s", dev.Name, dev.ID, r, debug.Stack())
		s.done(dev.ID, s.now())
		if s.closeSession != nil {
			s.closeSession(dev.ID)
		}
	}
}

// sample takes dev's quiet-window sample: into the recorder, and to the Sink,
// whose apply half stores it on the device row and then publishes
// device.health. A failed read is no sample — the minute simply has none.
func (s *CPUSampler) sample(ctx context.Context, dev edgeproto.DeviceSpec, run routeros.Runner) {
	defer s.recoverSample(dev)
	res, err := routeros.ReadLoadSample(run)
	end := s.now().UTC()
	s.done(dev.ID, end)
	if err != nil {
		s.logThrottled("cpu:"+dev.ID, "poller cpu: load sample of %s: %v", dev.Name, err)
		return
	}
	s.load.AddSample(dev.ID, end, res)

	// What was read is stored even while the loop is stopping.
	if err := s.sink.Emit(context.WithoutCancel(ctx), nil, edgeproto.Observation{
		Kind: edgeproto.KindDeviceLoadSeen, Subject: dev.ID, ObservedAt: end,
		Body: edgeproto.DeviceLoadSeen{
			CPULoad: res.CPULoad, FreeMemory: res.FreeMemory, HasFreeMemory: res.HasFreeMemory, Uptime: res.Uptime,
		},
	}); err != nil {
		s.logThrottled("store:"+dev.ID, "poller cpu: store load of %s: %v", dev.Name, err)
	}
}

// samplePost takes dev's post-poll sample. The attempt counts as the tier's
// run either way: the next one is due an interval later.
func (s *CPUSampler) samplePost(dev edgeproto.DeviceSpec, run routeros.Runner, interval time.Duration) {
	defer s.recoverSample(dev)
	cpu, err := routeros.ReadCPULoad(run)
	end := s.now().UTC()
	s.done(dev.ID, end)
	s.postClock.ran(dev.ID, devclass.TierCPUPost, interval, end)
	if err != nil {
		s.logThrottled("post:"+dev.ID, "poller cpu: post-poll sample of %s: %v", dev.Name, err)
		return
	}
	s.load.AddPostSample(dev.ID, end, cpu)
}

// logThrottled logs at most once per portStatsLogEvery per key.
func (s *CPUSampler) logThrottled(key, format string, args ...any) {
	now := s.now()
	s.mu.Lock()
	last, seen := s.lastLog[key]
	if seen && now.Sub(last) < portStatsLogEvery {
		s.mu.Unlock()
		return
	}
	s.lastLog[key] = now
	s.mu.Unlock()
	log.Printf(format, args...)
}
