-- +goose Up
-- Every webhook that passed its check, exactly as it arrived.
CREATE TABLE webhooks (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    provider text NOT NULL,
    -- A webhook that is sent again has the same body.
    sha256 bytea NOT NULL,
    body bytea NOT NULL,
    event text NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (provider, sha256)
);
