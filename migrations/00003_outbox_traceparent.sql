-- +goose Up
-- Ties an event to the trace of the request that wrote it.
ALTER TABLE outbox ADD COLUMN traceparent text NOT NULL;
