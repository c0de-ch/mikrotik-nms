-- +goose Up

-- device_addresses: the IP addresses configured on each managed device, as
-- the last address read of it found them (/ip/address and /ipv6/address,
-- with the VLAN id of a VLAN interface). Written by the apply half of the
-- address reads (addresses.seen), which replaces a device's rows whole with
-- every read; read by the central job that builds the flow address plan
-- (flow_prefixes), which so needs no device: an instance that reads no
-- device builds the plan from the rows the one that does has stored.
--
--   address   as configured, with its prefix length: 192.168.88.1/24
--   vlan_id   the VLAN id when the interface is a VLAN, else ''
--   family    ip | ipv6
--   seen_at   when the device was read (unix seconds)
--
-- A new table, so the previous release runs on the schema.
CREATE TABLE device_addresses (
    device_id TEXT    NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    address   TEXT    NOT NULL,
    interface TEXT    NOT NULL DEFAULT '',
    vlan_id   TEXT    NOT NULL DEFAULT '',
    family    TEXT    NOT NULL DEFAULT 'ip',
    seen_at   INTEGER NOT NULL,
    PRIMARY KEY (device_id, address, interface)
) WITHOUT ROWID;

-- +goose Down
DROP TABLE IF EXISTS device_addresses;
