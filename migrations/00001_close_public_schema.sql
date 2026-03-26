-- +goose Up
-- Every user may look into the public schema by default. The tables of this
-- service live there, so only the owner of the database keeps access.
REVOKE ALL ON SCHEMA public FROM PUBLIC;
