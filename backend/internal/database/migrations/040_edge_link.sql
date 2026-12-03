-- +goose Up

-- The link between the instance that reads the devices (the edge) and the
-- one that holds the database of record (central), M2.
--
-- edge_outbox: what an edge has read and not yet let go of — every
-- observation of an Emit, in its wire form (edgeproto.Record as JSON,
-- gzip-compressed), appended in the transaction that applied it locally. seq
-- only ever grows (AUTOINCREMENT: a deleted row's number is not given out
-- again), so it orders the stream and names a point in it. Because the
-- outbox is in the database, a copy of the database carries the exact point
-- in the stream it was taken at.
--
--   seq         the record's place in the stream
--   record      gzip(JSON of edgeproto.Record)
--   created_at  when it was appended (unix seconds); retention goes by it
--
-- edge_outbox_meta: one row. edge_id is who this outbox belongs to, epoch a
-- random name for this run of sequence numbers (a new outbox, a new epoch),
-- acked_seq how far central has confirmed it.
--
-- edge_streams (central): per edge and epoch, how far its stream is applied.
-- A record at or below applied_seq has been applied (or quarantined) and is
-- skipped when it arrives again: each record counts once.
--
-- New tables only, so the previous release runs on the schema.
CREATE TABLE edge_outbox (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    record     BLOB    NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE INDEX idx_edge_outbox_created ON edge_outbox(created_at);

CREATE TABLE edge_outbox_meta (
    id        INTEGER PRIMARY KEY CHECK (id = 1),
    edge_id   TEXT    NOT NULL,
    epoch     TEXT    NOT NULL,
    acked_seq INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE edge_streams (
    edge_id     TEXT    NOT NULL,
    epoch       TEXT    NOT NULL,
    applied_seq INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL,
    PRIMARY KEY (edge_id, epoch)
) WITHOUT ROWID;

-- +goose Down
DROP TABLE IF EXISTS edge_streams;
DROP TABLE IF EXISTS edge_outbox_meta;
DROP TABLE IF EXISTS edge_outbox;
