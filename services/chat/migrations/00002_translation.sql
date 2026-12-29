-- otomo:compat backward
-- otomo:compat-note nullable columns only; the previous code never reads or writes them, so a rollback reads every message as untranslated
-- +goose Up
-- Machine translation of a message, when the instance's chat.rules asks for it.
--
-- translation is the message's state: NULL when the instance does not translate (or the
-- message was stored before it did), 'pending' from the moment the message is stored until
-- the engine answers, then 'done', 'failed' or 'skipped' (nothing to translate: no letters,
-- or an attachment with no text). It is written in the same INSERT as the message, so a
-- reader can never see a message that will be translated without also seeing that it is
-- pending - which is what lets an adapter hold a push back until the text arrives.
--
-- translations holds one text per target language code, {"en": "...", "ja": "..."}. The
-- original body is never replaced: a reader whose language is missing reads it.
ALTER TABLE chat_message
    ADD COLUMN translation text CHECK (translation IN ('pending', 'done', 'failed', 'skipped')),
    ADD COLUMN translations jsonb;

-- The boot-time recovery query: pending messages left behind by a restart.
CREATE INDEX chat_message_translation_pending ON chat_message (sent_at) WHERE translation = 'pending';

-- +goose Down
DROP INDEX chat_message_translation_pending;
ALTER TABLE chat_message DROP COLUMN translations, DROP COLUMN translation;
