-- +goose Up
-- Client presence. ARP entries and DHCP leases outlive a client that left —
-- RouterOS keeps them for days — and every read of one refreshes the
-- client's mac_lookup.updated_at. A bridge table or a wifi registration
-- lists only what is there, so these record when either last listed the
-- client, and which device's did. NULL = never: nothing is concluded from
-- such a client's absence. Strictly additive (N-1 rule): the previous
-- release reads and writes these tables by column name and never sees them.
ALTER TABLE mac_lookup ADD COLUMN l2_seen_at DATETIME;
ALTER TABLE mac_lookup ADD COLUMN l2_seen_by TEXT;

-- A watch's sample taken while its client was away: nothing was pinged, and
-- this is when the client was last on the network. NULL = a probe sample.
ALTER TABLE ping_samples ADD COLUMN away_since DATETIME;

-- The bridge tables still stored say when a client that has already left was
-- last there. port_hosts MACs are uppercase.
UPDATE mac_lookup SET (l2_seen_at, l2_seen_by) = (
    SELECT p.last_seen, p.device_id FROM port_hosts p
    WHERE p.mac_address = upper(mac_lookup.mac_address)
    ORDER BY p.last_seen DESC, p.device_id LIMIT 1
);

-- +goose Down
ALTER TABLE ping_samples DROP COLUMN away_since;
ALTER TABLE mac_lookup DROP COLUMN l2_seen_by;
ALTER TABLE mac_lookup DROP COLUMN l2_seen_at;
