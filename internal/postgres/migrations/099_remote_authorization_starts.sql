-- +goose Up
-- Counts the starts of a pending connect request still waiting for the central
-- server, and whether any of them may have been accepted. Only the last start to
-- finish clears the request, and only when every start was refused. Requests saved
-- by older releases have no count and are never cleared this way.
ALTER TABLE remote_workspace_authorizations ADD COLUMN IF NOT EXISTS pending_starts INTEGER;
ALTER TABLE remote_workspace_authorizations ADD COLUMN IF NOT EXISTS kept BOOLEAN NOT NULL DEFAULT FALSE;
-- +goose Down
ALTER TABLE remote_workspace_authorizations DROP COLUMN IF EXISTS kept;
ALTER TABLE remote_workspace_authorizations DROP COLUMN IF EXISTS pending_starts;
