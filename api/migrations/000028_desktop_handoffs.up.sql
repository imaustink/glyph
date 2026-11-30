-- Redeemed desktop sign-in handoff tokens (see api/internal/auth/desktop.go).
--
-- A handoff token is single-use. Its ID is recorded here when it is redeemed,
-- so a second redemption fails on every API replica, not just the one that
-- saw the first. Rows are only needed until the token expires (2 minutes);
-- expired rows are deleted on the next redemption.
CREATE TABLE desktop_handoffs_used (
    id         TEXT        PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX desktop_handoffs_used_expires_at_idx ON desktop_handoffs_used (expires_at);
