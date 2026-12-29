-- otomo:compat backward
-- +goose Up
-- The matchmaker's party state (design/19-milestone-2-plan.md; 04-loadouts-and-handoff.md §6.2;
-- design/19 MS-3): a matchmade party.
--
-- state gains queued (the Matchmaker holds a live queue entry for the party) and matched
-- (the party is in a match). launching and in_game keep their M1 meaning for a direct
-- launch. Both new states lock the roster and settings exactly as launching does.
--
-- match_id and match_placement are Session's projection of where the Matchmaker placed
-- the party (04 rule 25): the match id and the connection descriptor without its
-- credential (04 rule 28, enforced here as well as in the store). The pair is set and
-- cleared together (04 §6.2), and a matched party always has one. match_address and
-- match_port stay as they are for direct launches; folding them into match_placement is
-- the launch hand-off work.
ALTER TABLE party DROP CONSTRAINT party_state_check;
ALTER TABLE party ADD CONSTRAINT party_state_check
  CHECK (state IN ('forming','launching','in_game','queued','matched'));

ALTER TABLE party ADD COLUMN match_id uuid;
ALTER TABLE party ADD COLUMN match_placement jsonb
  CHECK (match_placement IS NULL OR
         (jsonb_typeof(match_placement) = 'object' AND NOT match_placement ? 'credential'));
ALTER TABLE party ADD CONSTRAINT party_match_pair
  CHECK ((match_id IS NULL) = (match_placement IS NULL));
ALTER TABLE party ADD CONSTRAINT party_matched_has_match
  CHECK (state <> 'matched' OR match_id IS NOT NULL);
CREATE INDEX party_match_idx ON party (match_id) WHERE match_id IS NOT NULL;

-- +goose Down
-- A party the Matchmaker held goes back to forming: the old schema cannot say queued or
-- matched, and forming is where 03 §6.2 returns every matchmade party.
UPDATE party SET state = 'forming', state_changed_at = now() WHERE state IN ('queued','matched');
DROP INDEX party_match_idx;
ALTER TABLE party DROP CONSTRAINT party_matched_has_match;
ALTER TABLE party DROP CONSTRAINT party_match_pair;
ALTER TABLE party DROP COLUMN match_placement;
ALTER TABLE party DROP COLUMN match_id;
ALTER TABLE party DROP CONSTRAINT party_state_check;
ALTER TABLE party ADD CONSTRAINT party_state_check
  CHECK (state IN ('forming','launching','in_game'));
