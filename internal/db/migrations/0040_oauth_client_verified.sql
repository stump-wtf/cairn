-- Dynamic client registration is anonymous and global (audit finding A14,
-- SPEC-0023 REQ "Closing the Audited Surfaces"): anyone can register a client
-- under any name, so the consent screen must show where tokens will actually
-- go and mark the client unverified. Clients already registered before this
-- migration are unverified — there was no verification path — and the default
-- keeps every dynamically registered client that way.
ALTER TABLE oauth_clients ADD COLUMN verified BOOLEAN NOT NULL DEFAULT false;
