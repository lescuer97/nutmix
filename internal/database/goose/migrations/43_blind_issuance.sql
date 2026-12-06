-- +goose Up
-- Goose runs this migration in one transaction. Freeze the source rows before
-- validating them so a legacy writer cannot slip past the backfill.
LOCK TABLE mint_request, melt_request, recovery_signature, melt_change_message IN ACCESS EXCLUSIVE MODE;

CREATE TYPE blind_issuance_state AS ENUM ('PENDING', 'SIGNED', 'UNUSED');

CREATE TABLE blind_signatures (
    "C_" bytea PRIMARY KEY,
    id text NOT NULL,
    amount bigint NOT NULL,
    UNIQUE ("C_", amount),
    dleq_e bytea,
    dleq_s bytea,
    created_at bigint NOT NULL,
    state blind_issuance_state NOT NULL CHECK (state = 'SIGNED')
);

CREATE TABLE blind_messages (
    "B_" bytea PRIMARY KEY,
    id text NOT NULL,
    amount bigint,
    witness text,
    created_at bigint NOT NULL,
    state blind_issuance_state NOT NULL,
    blind_sig_id bytea UNIQUE,
    CHECK ((state = 'SIGNED') = (blind_sig_id IS NOT NULL)),
    CHECK (blind_sig_id IS NULL OR amount IS NOT NULL),
        FOREIGN KEY (blind_sig_id, amount) REFERENCES blind_signatures ("C_", amount)
);

-- +goose StatementBegin
CREATE FUNCTION valid_output_b_refs(refs text[]) RETURNS boolean
LANGUAGE sql IMMUTABLE STRICT AS $$
    SELECT (cardinality(refs) = 0 OR (array_ndims(refs) = 1 AND array_lower(refs, 1) = 1))
       AND NOT EXISTS (SELECT FROM unnest(refs) AS r WHERE r IS NULL OR r COLLATE "C" !~ '^([0-9a-f]{2})+$');
$$;
-- +goose StatementEnd

ALTER TABLE mint_request ADD output_b_refs text[] CHECK (valid_output_b_refs(output_b_refs));
ALTER TABLE melt_request ADD output_b_refs text[] CHECK (valid_output_b_refs(output_b_refs));

-- +goose StatementBegin
DO $$
DECLARE
    bad_quote text;
    unknown_b text;
BEGIN
    SELECT encode("B_", 'hex') INTO unknown_b FROM recovery_signature WHERE amount IS NULL LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'Unknown amount for legacy recovery signature B_=%', unknown_b;
    END IF;
    SELECT c.quote INTO bad_quote FROM melt_change_message c
    LEFT JOIN melt_request q USING (quote) WHERE q.state IS DISTINCT FROM 'PENDING' LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'Legacy change has no pending melt quote: %', bad_quote
                    USING HINT = 'Run legacy_change_preflight.sql on schema 42 and follow the README reconciliation steps for nonpending or orphan change.';
    END IF;
    SELECT quote INTO bad_quote FROM melt_change_message GROUP BY quote HAVING count(*) > 1 ORDER BY quote LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'Reconcile pending melt quote % on the old mint before upgrading: legacy change output order is unknown', bad_quote
                    USING HINT = 'See the schema 42 to 43 upgrade steps in README.md to list all affected quotes. If the payment is still pending, wait.';
    END IF;
END;
$$;
-- +goose StatementEnd

-- Preserve historical denominations and DLEQ bytes verbatim. PK/unique
-- violations (including a pending B_ already signed) must abort, not merge.
INSERT INTO blind_signatures ("C_", id, amount, dleq_e, dleq_s, created_at, state)
SELECT "C_", id, amount, dleq_e, dleq_s, created_at, 'SIGNED' FROM recovery_signature;
INSERT INTO blind_messages ("B_", id, amount, created_at, state, blind_sig_id)
SELECT "B_", id, amount, created_at, 'SIGNED', "C_" FROM recovery_signature;
INSERT INTO blind_messages ("B_", id, amount, created_at, state)
SELECT "B_", id, NULL, created_at, 'PENDING' FROM melt_change_message;
UPDATE melt_request q SET output_b_refs = ARRAY[encode(c."B_", 'hex')]
FROM melt_change_message c WHERE q.quote = c.quote;
-- Legacy recovery signatures carry no quote association. Leave unknown refs NULL.

-- Keep the source tables as readable snapshots, not live issuance data.
-- +goose StatementBegin
CREATE FUNCTION reject_legacy_issuance_write() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is a read-only archive; use blind_messages and blind_signatures', TG_TABLE_NAME
        USING ERRCODE = '55000';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER legacy_issuance_read_only BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE
    ON recovery_signature FOR EACH STATEMENT EXECUTE FUNCTION reject_legacy_issuance_write();
CREATE TRIGGER legacy_issuance_read_only BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE
    ON melt_change_message FOR EACH STATEMENT EXECUTE FUNCTION reject_legacy_issuance_write();

CREATE INDEX idx_blind_signatures_created_at ON blind_signatures (created_at)
    INCLUDE (id, amount) WHERE state = 'SIGNED';

-- +goose Down
LOCK TABLE mint_request, melt_request, blind_messages, blind_signatures, recovery_signature, melt_change_message IN ACCESS EXCLUSIVE MODE;

-- Accept only states whose legacy projection would recreate the same rows
-- and refs on Up, including the distinction between absent and empty refs.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT FROM mint_request WHERE output_b_refs IS NOT NULL) THEN
        RAISE EXCEPTION 'Legacy mint quotes cannot store output references';
    END IF;
    IF EXISTS (SELECT FROM melt_request q LEFT JOIN blind_messages m
               ON m."B_" = decode(q.output_b_refs[1], 'hex')
               WHERE q.output_b_refs IS NOT NULL AND
                     (cardinality(q.output_b_refs) <> 1 OR q.state IS DISTINCT FROM 'PENDING'
                      OR m.state IS DISTINCT FROM 'PENDING')) THEN
        RAISE EXCEPTION 'Legacy melt change requires exactly one pending output per referenced quote';
    END IF;
    IF EXISTS (SELECT FROM blind_messages m LEFT JOIN melt_request q
               ON q.output_b_refs = ARRAY[encode(m."B_", 'hex')]
               WHERE m.state = 'PENDING' GROUP BY m."B_" HAVING count(q.quote) <> 1) THEN
        RAISE EXCEPTION 'Pending output has no unique legacy melt quote';
    END IF;
    IF EXISTS (SELECT FROM blind_messages WHERE witness IS NOT NULL OR state = 'UNUSED'
               OR (state = 'PENDING' AND amount IS NOT NULL)) THEN
        RAISE EXCEPTION 'Legacy schema cannot preserve message witness, unused state or nonblank pending amount';
    END IF;
    IF EXISTS (SELECT FROM blind_signatures s LEFT JOIN blind_messages m ON m.blind_sig_id = s."C_"
               WHERE m."B_" IS NULL OR m.id <> s.id OR m.created_at <> s.created_at
                  OR m.amount IS DISTINCT FROM s.amount) THEN
        RAISE EXCEPTION 'Legacy recovery requires a matching message for every signature';
    END IF;
END;
$$;
-- +goose StatementEnd

-- Replace the frozen snapshots: they do not include changes made since Up.
DROP TRIGGER legacy_issuance_read_only ON recovery_signature;
DROP TRIGGER legacy_issuance_read_only ON melt_change_message;
DROP FUNCTION reject_legacy_issuance_write();
TRUNCATE recovery_signature, melt_change_message;

-- Assignment to int4 also rejects out-of-range amounts without truncation.
INSERT INTO recovery_signature (amount, id, "B_", "C_", created_at, dleq_e, dleq_s)
SELECT s.amount, s.id, m."B_", s."C_", s.created_at, s.dleq_e, s.dleq_s
FROM blind_messages m JOIN blind_signatures s ON s."C_" = m.blind_sig_id;
INSERT INTO melt_change_message ("B_", created_at, quote, id)
SELECT m."B_", m.created_at, q.quote, m.id FROM melt_request q
JOIN blind_messages m ON m."B_" = decode(q.output_b_refs[1], 'hex');

ALTER TABLE mint_request DROP COLUMN output_b_refs;
ALTER TABLE melt_request DROP COLUMN output_b_refs;
DROP FUNCTION valid_output_b_refs(text[]);
DROP TABLE blind_messages, blind_signatures;
DROP TYPE blind_issuance_state;
