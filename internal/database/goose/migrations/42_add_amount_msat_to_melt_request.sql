-- +goose Up
-- Exact NUT-15 MPP partial amount in millisatoshis. numeric(20, 0) holds the
-- full uint64 range (bigint cannot). Default 0 marks non-MPP and pre-existing
-- legacy MPP quotes; those keep their original Amount in the quote Unit and are
-- resolved through the execution fallback, never by inferring a fraction that
-- was not stored.
ALTER TABLE melt_request ADD amount_msat numeric(20, 0) NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE melt_request DROP COLUMN amount_msat;
