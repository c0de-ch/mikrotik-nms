// Package centraljobs runs the background work that needs no device and no
// UDP socket — the hourly rollups of the port, device and flow minutes,
// retention, the topology pass, the flow observation points and address plan
// — under one scheduler, on every instance. MIKROTIK_NMS_POLLERS and
// MIKROTIK_NMS_FLOW_LISTEN do not switch it off: an instance whose devices
// are polled elsewhere keeps rolling up, expiring and building the map.
//
// A job runs on the scheduler's clock (Job.Every) or, on an instance that
// polls, when the loop whose reads it follows triggers it (Job.Driven,
// Scheduler.Trigger): on that loop's goroutine, right after those reads,
// exactly where it ran before it moved here. A job's Begin — its startup
// catch-up — runs once per leadership, before the job's first run; a loop
// whose first writes must come after it waits for it (Scheduler.Begun).
//
// The scheduler runs jobs only while its Leader says this process leads.
// Today there is one process per database (Always); a leader election plugs
// in behind the same interface — a Lead that fails is tried again, it never
// stops the jobs — and a process behind one registers every job timed: only
// Always takes a driven job. A panic in a job's Begin, Run or Every is the
// job's error.
//
// The package reaches no device and no network: internal/fences pins what it
// imports and what those packages link.
package centraljobs
