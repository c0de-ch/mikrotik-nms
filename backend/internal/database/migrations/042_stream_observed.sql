-- +goose Up

-- Central's side of the edge link (M2): how recent the picture is that an
-- edge's stream has given central.
--
--   observed_through  when the newest record applied from the stream was read
--                     on the edge (unix seconds; never later than central's
--                     clock when the record arrived). NULL until a record
--                     says — a stream the release before opened.
--
-- applied_seq says how far the stream is applied and updated_at when central
-- last applied something; neither says whether what was applied is news or
-- an hour-old backlog being caught up. Central judges its alert rules only
-- while this is recent.
--
-- A nullable column only, so the previous release runs on the schema.
ALTER TABLE edge_streams ADD COLUMN observed_through INTEGER;

-- +goose Down
ALTER TABLE edge_streams DROP COLUMN observed_through;
