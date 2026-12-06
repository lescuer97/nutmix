package postgresql

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
)

func (pql Postgresql) ReserveBlindMessages(tx pgx.Tx, outputs []cashu.BlindedMessage) error {
	return reserveBlindMessages(tx, outputs, false)
}

func reserveBlindMessages(tx pgx.Tx, outputs []cashu.BlindedMessage, meltBlanks bool) error {
	now := time.Now().Unix()
	for _, o := range outputs {
		var amount *uint64
		if !meltBlanks {
			amount = &o.Amount
		}
		tag, err := tx.Exec(context.Background(), `INSERT INTO blind_messages ("B_", id, amount, witness, created_at, state)
			VALUES ($1, $2, $3, NULLIF($4, ''), $5, 'PENDING') ON CONFLICT ("B_") DO UPDATE
						SET id = EXCLUDED.id, amount = EXCLUDED.amount, witness = EXCLUDED.witness,
						    created_at = EXCLUDED.created_at, state = 'PENDING'
						WHERE blind_messages.state = 'UNUSED'`, o.B_, o.Id, amount, o.Witness, now)
		if err != nil {
			return databaseError(fmt.Errorf("reserve blind message: %w", err))
		}
		if tag.RowsAffected() == 0 {
			return databaseError(fmt.Errorf("output %s already reserved: %w", o.B_, cashu.ErrBlindMessageAlreadySigned))
		}
	}
	return nil
}

// ReleaseBlindMessages releases outputs previously reserved by a definitively failed swap.
func (pql Postgresql) ReleaseBlindMessages(tx pgx.Tx, outputs []cashu.BlindedMessage) error {
	if len(outputs) == 0 {
		return nil
	}
	keys := make([]cashu.WrappedPublicKey, len(outputs))
	for i, output := range outputs {
		keys[i] = output.B_
	}
	_, err := tx.Exec(context.Background(), `DELETE FROM blind_messages WHERE state = 'PENDING' AND "B_" = ANY($1::bytea[])`, keys)
	if err != nil {
		return databaseError(fmt.Errorf("release swap outputs: %w", err))
	}
	return nil
}

func saveOutputRefs(tx pgx.Tx, query, quote string, outputs []cashu.BlindedMessage) error {
	refs := make([]string, len(outputs))
	for i, o := range outputs {
		refs[i] = o.B_.ToHex()
	}
	tag, err := tx.Exec(context.Background(), query, quote, refs)
	if err != nil {
		return databaseError(fmt.Errorf("save output refs: %w", err))
	}
	if tag.RowsAffected() != 1 {
		return databaseError(fmt.Errorf("save output refs for %s: missing quote or conflicting references", quote))
	}
	return nil
}

func (pql Postgresql) SaveMintOutputRefs(tx pgx.Tx, quote string, outputs []cashu.BlindedMessage) error {
	return saveOutputRefs(tx, `UPDATE mint_request SET output_b_refs = $2 WHERE quote = $1 AND (output_b_refs IS NULL OR output_b_refs = $2)`, quote, outputs)
}

func (pql Postgresql) SaveMeltChange(tx pgx.Tx, change []cashu.BlindedMessage, quote string) error {
	if err := reserveBlindMessages(tx, change, true); err != nil {
		return err
	}
	return saveOutputRefs(tx, `UPDATE melt_request SET output_b_refs = $2 WHERE quote = $1 AND (output_b_refs IS NULL OR output_b_refs = $2)`, quote, change)
}

func (pql Postgresql) GetMeltChangeByQuote(tx pgx.Tx, quote string) ([]cashu.MeltChange, error) {
	rows, err := tx.Query(context.Background(), `SELECT m."B_", m.id, q.quote, m.created_at
		FROM melt_request q CROSS JOIN LATERAL unnest(q.output_b_refs) WITH ORDINALITY AS r(b, pos)
		JOIN blind_messages m ON m."B_" = decode(r.b, 'hex')
		WHERE q.quote = $1 ORDER BY r.pos FOR UPDATE OF q, m NOWAIT`, quote)
	if err != nil {
		return nil, databaseError(fmt.Errorf("get melt change: %w", err))
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[cashu.MeltChange])
}

func (pql Postgresql) DeleteChangeByQuote(tx pgx.Tx, quote string) error {
	_, err := tx.Exec(context.Background(), `WITH released AS (
		SELECT quote, output_b_refs FROM melt_request WHERE quote = $1 FOR UPDATE
	), cleared AS (
		UPDATE melt_request q SET output_b_refs = NULL FROM released WHERE q.quote = released.quote
	)
	DELETE FROM blind_messages WHERE state = 'PENDING' AND "B_" IN (
		SELECT decode(unnest(output_b_refs), 'hex') FROM released
	)`, quote)
	if err != nil {
		return databaseError(fmt.Errorf("release melt change: %w", err))
	}
	return nil
}

func (pql Postgresql) FinishMeltChange(tx pgx.Tx, quote string) error {
	_, err := tx.Exec(context.Background(), `UPDATE blind_messages SET state = 'UNUSED'
		WHERE state = 'PENDING' AND "B_" IN (
			SELECT decode(unnest(output_b_refs), 'hex') FROM melt_request WHERE quote = $1
		)`, quote)
	if err != nil {
		return databaseError(fmt.Errorf("finish melt change: %w", err))
	}
	return nil
}
