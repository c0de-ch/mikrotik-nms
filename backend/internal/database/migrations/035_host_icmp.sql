-- +goose Up
-- Host ICMP (M1). A ping target pings from the NMS host's own ICMP prober
-- ('host') or from a RouterOS device over the API ('device'). Strictly
-- additive (N-1 rule): the previous release reads and writes these tables by
-- column name and never sees the new columns. A target it creates gets the
-- default; the new binary still pings one with a source address or
-- interface from its device (queries.PingTarget.EffectiveProbeFrom).
--
-- Existing targets move to the host when they can; device_id is kept, so
-- setting a target back to device-sourced restores its device. A target
-- with a source address or interface stays on its device: the host cannot
-- send from a VLAN or a chosen source address. No CHECK constraint: the
-- values are validated in Go, and a later value (the edge) must not need a
-- table rebuild.
ALTER TABLE ping_targets ADD COLUMN probe_from TEXT NOT NULL DEFAULT 'host';
UPDATE ping_targets SET probe_from = 'device' WHERE src_address <> '' OR src_interface <> '';

-- Where each sample and traceroute was taken from: 'host', or 'device' (the
-- device in device_id). NULL = written before this migration, when every
-- probe ran on a device (ping_samples.device_id names it; a traceroute's
-- device was not recorded). The measured path changes when a target moves
-- to the host, and a chart across that moment says why.
ALTER TABLE ping_samples ADD COLUMN probe_from TEXT;
ALTER TABLE traceroute_runs ADD COLUMN probe_from TEXT;
ALTER TABLE traceroute_runs ADD COLUMN device_id TEXT;

-- +goose Down
ALTER TABLE traceroute_runs DROP COLUMN device_id;
ALTER TABLE traceroute_runs DROP COLUMN probe_from;
ALTER TABLE ping_samples DROP COLUMN probe_from;
ALTER TABLE ping_targets DROP COLUMN probe_from;
