-- +goose Up

-- An edge that takes its configuration from central (M2,
-- MIKROTIK_NMS_EDGE_CONFIG=central): which of central's snapshots — the
-- devices with their logins, the settings, the ping targets, the speed tests,
-- the DNS servers — this database was last brought to.
--
-- edge_config_state: one row, made by the first snapshot that is applied.
--
--   revision    the snapshot's revision (central's hash of its content)
--   applied_at  when it was applied here (unix seconds)
--
-- While the row is missing this database has never followed central, and the
-- first snapshot is a takeover: it is refused while it does not name every
-- device this database holds (a central copied before they were added would
-- otherwise delete them, with their history).
--
-- A new table only, so the previous release runs on the schema.
CREATE TABLE edge_config_state (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    revision   TEXT    NOT NULL,
    applied_at INTEGER NOT NULL
);

-- +goose Down
DROP TABLE IF EXISTS edge_config_state;
