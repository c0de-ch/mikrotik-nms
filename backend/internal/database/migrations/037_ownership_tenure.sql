-- +goose Up

-- Ownership tenure (design 5.5; M1: MIKROTIK_NMS_TENURE): exactly one owner per
-- device. An owner is an edge; until the edges exist (M2) the one owner is the
-- pseudo-edge 'local', this process's pollers. A device's tenure has
-- generations: one is active at a time, and what was read under a generation
-- that is no longer the device's (a transfer, a deleted device) is fenced at
-- ingest instead of written.
--
-- Times are INTEGER unix seconds, as in the alert and flow tables.

CREATE TABLE edges (
    id         TEXT    PRIMARY KEY,
    name       TEXT    NOT NULL,
    created_at INTEGER NOT NULL
);

-- 'local' = the monolith's own pollers (M1–M2 only).
INSERT INTO edges (id, name, created_at) VALUES ('local', 'this NMS''s own pollers', CAST(strftime('%s', 'now') AS INTEGER));

--   subject_kind / subject_id   'device' + devices.id ('exporter' from M2)
--   generation   monotonic per subject
--   state        pending | active | releasing | released | forced
--   granted_at / released_at    central clock
--   release_observed_at          the owner's clock: the last observation read
--                                under this generation (records up to it are
--                                still accepted after the release)
CREATE TABLE ownership_tenure (
    subject_kind        TEXT    NOT NULL CHECK (subject_kind IN ('device', 'exporter')),
    subject_id          TEXT    NOT NULL,
    generation          INTEGER NOT NULL CHECK (generation > 0),
    edge_id             TEXT    NOT NULL REFERENCES edges(id),
    state               TEXT    NOT NULL CHECK (state IN ('pending', 'active', 'releasing', 'released', 'forced')),
    granted_at          INTEGER NOT NULL,
    released_at         INTEGER,
    release_observed_at INTEGER,
    actor               TEXT    NOT NULL,
    reason              TEXT,
    PRIMARY KEY (subject_kind, subject_id, generation)
);
CREATE UNIQUE INDEX one_active_owner ON ownership_tenure (subject_kind, subject_id) WHERE state = 'active';

-- Every device the NMS already has is owned by its own pollers, generation 1.
INSERT INTO ownership_tenure (subject_kind, subject_id, generation, edge_id, state, granted_at, actor, reason)
SELECT 'device', id, 1, 'local', 'active', CAST(strftime('%s', 'now') AS INTEGER), 'migration', 'the monolith''s pollers'
FROM devices;

-- Records fenced at ingest (MIKROTIK_NMS_TENURE=enforce): kept for an admin
-- to inspect, never silently dropped. Retention: 7 days.
CREATE TABLE ingest_quarantine (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    at          INTEGER NOT NULL,
    kind        TEXT    NOT NULL,
    subject     TEXT    NOT NULL,
    device_id   TEXT,
    owner_gen   INTEGER NOT NULL,
    reason      TEXT    NOT NULL,
    body        TEXT
);
CREATE INDEX ingest_quarantine_at ON ingest_quarantine (at);

-- +goose Down
DROP TABLE ingest_quarantine;
DROP INDEX one_active_owner;
DROP TABLE ownership_tenure;
DROP TABLE edges;
