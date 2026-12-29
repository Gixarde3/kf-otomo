-- otomo:compat backward
-- Tags on a recording: the open index a replay screen's per-subject tabs are keyed by.
--
-- A tag is an opaque string the producer chooses at upload ("mode-b", "season:3",
-- "player-1"). The platform stores it, indexes it and never interprets it, which is the
-- whole point: which subjects exist is the instance's business, and adding one must not be
-- a platform change. The CHECK the column carries is a budget (at most MaxTags = 16 values
-- per recording), because the array is stored on the row and the element shape is
-- validated by the writer against the same pattern the id has.
--
-- The default is an empty array rather than NULL so a producer that uploads no tags and a
-- producer that sends an empty list store the same row, and so the column needs no
-- COALESCE anywhere it is read.
--
-- GIN over the array is what makes "the newest N tagged X" a lookup instead of a scan of
-- every recording ever made. @> is the operator that uses it, which is why the query in
-- internal/recording/repo.go is written as tags @> ARRAY[$1] rather than $1 = ANY(tags).

-- +goose Up
ALTER TABLE recording
    ADD COLUMN tags text[] NOT NULL DEFAULT '{}'::text[];

ALTER TABLE recording
    ADD CONSTRAINT recording_tags_count_check CHECK (coalesce(array_length(tags, 1), 0) <= 16);

CREATE INDEX recording_tags_idx ON recording USING GIN (tags);

-- +goose Down
DROP INDEX recording_tags_idx;
ALTER TABLE recording DROP CONSTRAINT recording_tags_count_check;
ALTER TABLE recording DROP COLUMN tags;
