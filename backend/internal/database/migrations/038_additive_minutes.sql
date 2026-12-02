-- +goose Up

-- Additive minutes (ingest semantics v2, design 5.4): two parts of one minute
-- — what was read before a restart and the rest after it, two owners' shares
-- around a transfer — are merged field by field instead of the later one
-- replacing the earlier. What the merge needs and the rows did not hold:
--
--   port_stats_1m.rx_packets / tx_packets
--       the packets counted in the minute. Of a merged minute *_pps_avg is
--       worked out from them as *_bps_avg is from the bytes: sum / covered_s.
--   device_minutes.uptime_at
--       when uptime_s was read (unix seconds): of two parts, the uptime read
--       later stands.
--
-- NULL = written under ingest semantics v1 (the code default) or before this
-- migration. Nullable columns only, so the previous release runs on them.
ALTER TABLE port_stats_1m  ADD COLUMN rx_packets INTEGER;
ALTER TABLE port_stats_1m  ADD COLUMN tx_packets INTEGER;
ALTER TABLE device_minutes ADD COLUMN uptime_at  INTEGER;

-- +goose Down
ALTER TABLE device_minutes DROP COLUMN uptime_at;
ALTER TABLE port_stats_1m  DROP COLUMN tx_packets;
ALTER TABLE port_stats_1m  DROP COLUMN rx_packets;
