package postgresql

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/database/goose"
)

var ErrDB = errors.New("ERROR DATABASE")

var DATABASE_URL_ENV = "DATABASE_URL"

const meltRequestColumns = "quote, request, amount, expiry, unit, melted, fee_reserve, state, payment_preimage, seen_at, mpp, fee_paid, checking_id, amount_msat"

type Postgresql struct {
	pool *pgxpool.Pool
}

func databaseError(err error) error {
	return errors.Join(ErrDB, err)
}

func DatabaseSetup(ctx context.Context, migrationDir string) (Postgresql, error) {
	var postgresql Postgresql

	dbUrl := os.Getenv(DATABASE_URL_ENV)
	if dbUrl == "" {
		return postgresql, fmt.Errorf("%v environment variable empty", DATABASE_URL_ENV)
	}

	pool, err := pgxpool.New(ctx, dbUrl)
	if err != nil {
		return postgresql, fmt.Errorf("pgxpool.New: %w", err)
	}

	db := stdlib.OpenDBFromPool(pool)

	err = goose.RunMigration(db, goose.POSTGRES)
	if err := db.Close(); err != nil {
		panic(err)
	}

	if err != nil {
		return postgresql, databaseError(fmt.Errorf("error connecting to database: %w", err))
	}
	postgresql.pool = pool

	return postgresql, nil
}

func (pql Postgresql) GetTx(ctx context.Context) (pgx.Tx, error) {
	return pql.pool.Begin(ctx)
}

func (pql Postgresql) Commit(ctx context.Context, tx pgx.Tx) error {
	return tx.Commit(ctx)
}
func (pql Postgresql) Rollback(ctx context.Context, tx pgx.Tx) error {
	return tx.Rollback(ctx)
}

func (pql Postgresql) GetAllSeeds() ([]cashu.Seed, error) {
	var seeds []cashu.Seed

	rows, err := pql.pool.Query(context.Background(), `SELECT  created_at, active, version, unit, id,  "input_fee_ppk", final_expiry, derivation_path, amounts, legacy, issuer_version FROM seeds ORDER BY version DESC`)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return seeds, fmt.Errorf("no rows found: %w", err)
		}

		return seeds, fmt.Errorf("error checking for seeds: %w", err)
	}
	defer rows.Close()

	seeds_collect, err := pgx.CollectRows(rows, pgx.RowToStructByName[cashu.Seed])

	if err != nil {
		return seeds_collect, fmt.Errorf("collecting rows: %w", err)
	}

	return seeds_collect, nil
}

func (pql Postgresql) GetSeedsByUnit(tx pgx.Tx, unit cashu.Unit) ([]cashu.Seed, error) {
	rows, err := tx.Query(context.Background(), "SELECT  created_at, active, version, unit, id, input_fee_ppk, final_expiry, derivation_path, amounts, legacy, issuer_version FROM seeds WHERE unit = $1", unit.String())
	if err != nil {
		return []cashu.Seed{}, fmt.Errorf("error checking for active seeds: %w", err)
	}
	defer rows.Close()

	seeds, err := pgx.CollectRows(rows, pgx.RowToStructByName[cashu.Seed])

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return seeds, nil
		}
		return seeds, databaseError(fmt.Errorf("pgx.CollectRows(rows, pgx.RowToStructByName[cashu.Seed]): %w", err))
	}

	return seeds, nil
}

func (pql Postgresql) SaveNewSeed(tx pgx.Tx, seed cashu.Seed) error {
	tries := 0

	for {
		tries += 1
		_, err := tx.Exec(context.Background(), "INSERT INTO seeds ( active, created_at, unit, id, version, input_fee_ppk, final_expiry, derivation_path, amounts, legacy, issuer_version) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)", seed.Active, seed.CreatedAt, seed.Unit, seed.Id, seed.Version, seed.InputFeePpk, seed.FinalExpiry, seed.DerivationPath, seed.Amounts, seed.Legacy, seed.IssuerVersion)

		switch {
		case err != nil && tries < 3:
			continue
		case err != nil && tries >= 3:
			return databaseError(fmt.Errorf("inserting to seeds: %w", err))
		case err == nil:
			return nil
		}
	}
}

func (pql Postgresql) SaveNewSeeds(seeds []cashu.Seed) error {
	tries := 0

	entries := make([][]any, 0, len(seeds))
	columns := []string{"active", "created_at", "unit", "id", "version", "input_fee_ppk", "final_expiry", "derivation_path", "amounts", "legacy", "issuer_version"}
	tableName := "seeds"

	for _, seed := range seeds {
		entries = append(entries, []any{seed.Active, seed.CreatedAt, seed.Unit, seed.Id, seed.Version, seed.InputFeePpk, seed.FinalExpiry, seed.DerivationPath, seed.Amounts, seed.Legacy, seed.IssuerVersion})
	}

	for {
		tries += 1
		_, err := pql.pool.CopyFrom(context.Background(), pgx.Identifier{tableName}, columns, pgx.CopyFromRows(entries))

		switch {
		case err != nil && tries < 3:
			continue
		case err != nil && tries >= 3:
			return databaseError(fmt.Errorf("inserting seeds: %w", err))
		case err == nil:
			return nil
		}
	}
}

func (pql Postgresql) UpdateSeedsActiveStatus(tx pgx.Tx, seeds []cashu.Seed) error {
	// change the paid status of the quote
	var batch pgx.Batch
	for _, seed := range seeds {
		batch.Queue("UPDATE seeds SET active = $1 WHERE id = $2", seed.Active, seed.Id)
	}
	results := tx.SendBatch(context.Background(), &batch)
	defer func() {
		err := results.Close()
		if err != nil {
			slog.Error("failed to close results", slog.Any("error", err))
		}
	}()

	rows, err := results.Query()
	if err != nil {
		return databaseError(fmt.Errorf(" results.Query(): %w", err))
	}
	defer rows.Close()

	return nil
}

func (pql Postgresql) SaveMintRequest(tx pgx.Tx, request cashu.MintRequestDB) error {
	ctx := context.Background()

	_, err := tx.Exec(ctx, "INSERT INTO mint_request (quote, request, expiry, unit, minted, state, seen_at, amount, checking_id, pubkey, description) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)", request.Quote, request.Request, request.Expiry, request.Unit, request.Minted, request.State, request.SeenAt, request.Amount, request.CheckingId, request.Pubkey, request.Description)
	if err != nil {
		return databaseError(fmt.Errorf("inserting to mint_request: %w", err))
	}
	return nil
}

func (pql Postgresql) ChangeMintRequestState(tx pgx.Tx, quote string, state cashu.ACTION_STATE, minted bool) error {
	// change the paid status of the quote
	_, err := tx.Exec(context.Background(), "UPDATE mint_request SET state = $2, minted = $3 WHERE quote = $1", quote, state, minted)
	if err != nil {
		return databaseError(fmt.Errorf("inserting to mint_request: %w", err))
	}
	return nil
}

func (pql Postgresql) GetMintRequestById(tx pgx.Tx, id string) (cashu.MintRequestDB, error) {
	var amount *uint64

	var mintRequest cashu.MintRequestDB
	// Use QueryRow instead of Query
	err := tx.QueryRow(context.Background(), "SELECT quote, request, expiry, unit, minted, state, seen_at, amount, checking_id, pubkey, description FROM mint_request WHERE quote = $1 FOR UPDATE", id).
		Scan(&mintRequest.Quote, &mintRequest.Request, &mintRequest.Expiry, &mintRequest.Unit, &mintRequest.Minted, &mintRequest.State, &mintRequest.SeenAt, &amount, &mintRequest.CheckingId, &mintRequest.Pubkey, &mintRequest.Description)

	if err != nil {
		return cashu.MintRequestDB{}, fmt.Errorf("database error: %w", err)
	}

	mintRequest.Amount = amount
	return mintRequest, nil
}

func (pql Postgresql) GetMintRequestByRequest(tx pgx.Tx, request string) (cashu.MintRequestDB, error) {
	var amount *uint64

	var mintRequest cashu.MintRequestDB
	// Use QueryRow instead of Query
	err := tx.QueryRow(context.Background(), "SELECT quote, request, expiry, unit, minted, state, seen_at, amount, checking_id, pubkey, description FROM mint_request WHERE request = $1 FOR UPDATE", request).
		Scan(&mintRequest.Quote, &mintRequest.Request, &mintRequest.Expiry, &mintRequest.Unit, &mintRequest.Minted, &mintRequest.State, &mintRequest.SeenAt, &amount, &mintRequest.CheckingId, &mintRequest.Pubkey, &mintRequest.Description)

	if err != nil {
		return cashu.MintRequestDB{}, fmt.Errorf("database error: %w", err)
	}

	mintRequest.Amount = amount
	return mintRequest, nil
}

func (pql Postgresql) GetMeltRequestById(tx pgx.Tx, id string) (cashu.MeltRequestDB, error) {
	rows, err := tx.Query(context.Background(), "SELECT "+meltRequestColumns+" FROM melt_request WHERE quote = $1 FOR UPDATE NOWAIT", id)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("could not find melt request from id %w", err)
	}
	defer rows.Close()

	quote, err := pgx.CollectOneRow(rows, pgx.RowToStructByName[cashu.MeltRequestDB])

	if err != nil {
		return quote, databaseError(fmt.Errorf("pgx.CollectOneRow(rows, pgx.RowToStructByName[cashu.MeltRequestDB]): %w", err))
	}

	return quote, nil
}

func (pql Postgresql) GetMeltQuotesByState(state cashu.ACTION_STATE) ([]cashu.MeltRequestDB, error) {
	rows, err := pql.pool.Query(context.Background(), "SELECT "+meltRequestColumns+" FROM melt_request WHERE state = $1", state)
	if err != nil {
		return nil, fmt.Errorf("could not find melt requests from state %w", err)
	}
	defer rows.Close()

	quote, err := pgx.CollectRows(rows, pgx.RowToStructByName[cashu.MeltRequestDB])

	if err != nil {
		return quote, databaseError(fmt.Errorf("pgx.CollectOneRow(rows, pgx.RowToStructByName[cashu.MeltRequestDB]): %w", err))
	}

	return quote, nil
}

func (pql Postgresql) SaveMeltRequest(tx pgx.Tx, request cashu.MeltRequestDB) error {
	_, err := tx.Exec(context.Background(),
		"INSERT INTO melt_request (quote, request, fee_reserve, expiry, unit, amount, melted, state, payment_preimage, seen_at, mpp, fee_paid, checking_id, amount_msat) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)",
		request.Quote, request.Request, request.FeeReserve, request.Expiry, request.Unit, request.Amount, request.Melted, request.State, request.PaymentPreimage, request.SeenAt, request.Mpp, request.FeePaid, request.CheckingId, request.AmountMsat)
	if err != nil {
		return databaseError(fmt.Errorf("inserting to mint_request: %w", err))
	}
	return nil
}

func (pql Postgresql) AddPreimageMeltRequest(tx pgx.Tx, quote string, preimage string) error {
	// change the paid status of the quote
	_, err := tx.Exec(context.Background(), "UPDATE melt_request SET payment_preimage = $1 WHERE quote = $2", preimage, quote)
	if err != nil {
		return databaseError(fmt.Errorf("updating melt_request with preimage: %w", err))
	}
	return nil
}
func (pql Postgresql) ChangeMeltRequestState(tx pgx.Tx, quote string, state cashu.ACTION_STATE, melted bool, fee_paid uint64) error {
	// change the paid status of the quote
	_, err := tx.Exec(context.Background(), "UPDATE melt_request SET state = $2, melted = $3, fee_paid = $4 WHERE quote = $1", quote, state, melted, fee_paid)
	if err != nil {
		return databaseError(fmt.Errorf("updating mint_request: %w", err))
	}
	return nil
}
func (pql Postgresql) ChangeCheckingId(tx pgx.Tx, quote string, checking_id string) error {
	// change the paid status of the quote
	_, err := tx.Exec(context.Background(), "UPDATE melt_request SET checking_id = $1 WHERE quote = $2", checking_id, quote)
	if err != nil {
		return databaseError(fmt.Errorf("updating mint_request: %w", err))
	}
	return nil
}

func (pql Postgresql) GetProofsFromSecret(tx pgx.Tx, SecretList []string) (cashu.Proofs, error) {
	var proofList cashu.Proofs

	ctx := context.Background()
	rows, err := tx.Query(ctx, "SELECT amount, id, secret, c, y, witness, seen_at, state, quote FROM proofs WHERE secret = ANY($1) FOR UPDATE NOWAIT", SecretList)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return proofList, nil
		}
		return proofList, databaseError(fmt.Errorf("query error: %w", err))
	}
	defer rows.Close()

	proof, err := pgx.CollectRows(rows, pgx.RowToStructByName[cashu.Proof])

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return proofList, nil
		}
		return proofList, databaseError(fmt.Errorf("pgx.CollectRows(rows, pgx.RowToStructByName[cashu.Proof]): %w", err))
	}

	proofList = proof

	return proofList, nil
}

func (pql Postgresql) SaveProof(ctx context.Context, tx pgx.Tx, proofs []cashu.Proof) error {
	for _, proof := range proofs {
		tag, err := tx.Exec(ctx, `INSERT INTO proofs (c, secret, amount, id, y, witness, seen_at, state, quote)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			ON CONFLICT (secret, y) DO UPDATE SET c = EXCLUDED.c, amount = EXCLUDED.amount,
			id = EXCLUDED.id, witness = EXCLUDED.witness, seen_at = EXCLUDED.seen_at,
			state = EXCLUDED.state, quote = EXCLUDED.quote
			WHERE proofs.state = 'UNSPENT' AND EXCLUDED.state = 'PENDING'`,
			proof.C, proof.Secret, proof.Amount, proof.Id, proof.Y, proof.Witness, proof.SeenAt, proof.State, proof.Quote)
		if err != nil {
			return databaseError(err)
		}
		if tag.RowsAffected() == 0 {
			// ON CONFLICT locked the row even though its WHERE clause rejected it.
			var state cashu.ProofState
			if err := tx.QueryRow(ctx, `SELECT state FROM proofs WHERE secret = $1 AND y = $2`, proof.Secret, proof.Y).Scan(&state); err != nil {
				return databaseError(err)
			}
			if state == cashu.PROOF_PENDING {
				return cashu.ErrProofPending
			}
			return cashu.ErrProofSpent
		}
	}
	return nil
}

func (pql Postgresql) GetProofsFromSecretCurve(tx pgx.Tx, Ys []cashu.WrappedPublicKey) (cashu.Proofs, error) {
	proofList := make(cashu.Proofs, 0)

	rows, err := tx.Query(context.Background(), `SELECT amount, id, secret, c, y, witness, seen_at, state, quote FROM proofs WHERE y = ANY($1) FOR UPDATE NOWAIT`, Ys)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return proofList, nil
		}
		return proofList, databaseError(fmt.Errorf("query error could not get prrofs: %w", err))
	}
	defer rows.Close()

	proof, err := pgx.CollectRows(rows, pgx.RowToStructByName[cashu.Proof])

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return proofList, nil
		}
		return proofList, fmt.Errorf("pgx.CollectRows(rows, pgx.RowToStructByName[cashu.Proof]): %w", err)
	}

	proofList = proof

	return proofList, nil
}

func (pql Postgresql) GetProofsFromQuote(tx pgx.Tx, quote string) (cashu.Proofs, error) {
	var proofList cashu.Proofs

	rows, err := tx.Query(context.Background(), `SELECT amount, id, secret, c, y, witness, seen_at, state, quote FROM proofs WHERE quote = $1 FOR UPDATE NOWAIT`, quote)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return proofList, nil
		}
		return proofList, databaseError(fmt.Errorf("query error could not get prrofs: %w", err))
	}
	defer rows.Close()

	proof, err := pgx.CollectRows(rows, pgx.RowToStructByName[cashu.Proof])
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return proofList, nil
		}
		return proofList, databaseError(fmt.Errorf("query error could not get prrofs: %w", err))
	}

	proofList = proof

	return proofList, nil
}
func (pql Postgresql) SetProofsState(tx pgx.Tx, proofs cashu.Proofs, state cashu.ProofState) error {
	// change the paid status of the quote
	var batch pgx.Batch
	for _, proof := range proofs {
		batch.Queue(`UPDATE proofs SET state = $1  WHERE y = $2`, state, proof.Y)
	}

	results := tx.SendBatch(context.Background(), &batch)
	defer func() {
		err := results.Close()
		if err != nil {
			slog.Error("failed to close results", slog.Any("error", err))
		}
	}()

	rows, err := results.Query()
	if err != nil {
		return databaseError(fmt.Errorf(" could not set proofs state: %w", err))
	}
	defer rows.Close()

	return nil
}

func (pql Postgresql) DeleteProofs(tx pgx.Tx, proofs cashu.Proofs) error {
	// change the paid status of the quote
	var batch pgx.Batch
	for _, proof := range proofs {
		batch.Queue(`DELETE FROM proofs WHERE y = $1`, proof.Y)
	}

	results := tx.SendBatch(context.Background(), &batch)
	defer func() {
		err := results.Close()
		if err != nil {
			slog.Error("failed to close results", slog.Any("error", err))
		}
	}()

	rows, err := results.Query()
	if err != nil {
		return databaseError(fmt.Errorf(" could not delete proofs: %w", err))
	}
	defer rows.Close()

	return nil
}

func privateKeysToDleq(s_key []byte, e_key []byte, sig *cashu.RecoverSigDB) {
	if s_key == nil || e_key == nil {
		return
	}

	dleqTmp := &cashu.BlindSignatureDLEQ{
		S: nil,
		E: nil,
	}

	dleqTmp.S = secp256k1.PrivKeyFromBytes(s_key)
	dleqTmp.E = secp256k1.PrivKeyFromBytes(e_key)

	sig.Dleq = dleqTmp
}

func (pql Postgresql) GetRestoreSigsFromBlindedMessages(tx pgx.Tx, B_ []cashu.WrappedPublicKey) ([]cashu.RecoverSigDB, error) {
	signaturesList := make([]cashu.RecoverSigDB, 0)

	rows, err := tx.Query(context.Background(), `SELECT s.id, s.amount, s."C_", m."B_", s.created_at, s.dleq_e, s.dleq_s
			FROM blind_messages m JOIN blind_signatures s ON s."C_" = m.blind_sig_id
			WHERE m."B_" = ANY($1) AND m.state = 'SIGNED' AND s.state = 'SIGNED'`, B_)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return signaturesList, nil
		}
		return signaturesList, databaseError(fmt.Errorf("error reading signed blind messages: %w", err))
	}
	defer rows.Close()

	signatures := make([]cashu.RecoverSigDB, 0)
	for rows.Next() {
		var sig cashu.RecoverSigDB
		sig.Dleq = nil

		var dleq_s_bytes []byte
		var dleq_e_bytes []byte
		err := rows.Scan(&sig.Id, &sig.Amount, &sig.C_, &sig.B_, &sig.CreatedAt, &dleq_e_bytes, &dleq_s_bytes)
		if err != nil {
			return nil, databaseError(fmt.Errorf("row.Scan(&sig.Amount, &sig.Id, &sig.B_, &sig.C_, &sig.CreatedAt, &sig.Dleq.E, &sig.Dleq.S): %w", err))
		}

		privateKeysToDleq(dleq_s_bytes, dleq_e_bytes, &sig)

		signatures = append(signatures, sig)
	}

	if err := rows.Err(); err != nil {
		return nil, databaseError(fmt.Errorf("read restore signatures: %w", err))
	}
	return signatures, nil
}

func (pql Postgresql) SaveRestoreSigs(tx pgx.Tx, recover_sigs []cashu.RecoverSigDB) error {
	for _, sig := range recover_sigs {
		var dleq_e_bytes, dleq_s_bytes []byte
		if sig.Dleq != nil {
			dleq_e := sig.Dleq.E.Key.Bytes()
			dleq_s := sig.Dleq.S.Key.Bytes()
			dleq_e_bytes = dleq_e[:]
			dleq_s_bytes = dleq_s[:]
		}
		tag, err := tx.Exec(context.Background(), `WITH signed AS (
			UPDATE blind_messages SET state = 'SIGNED', blind_sig_id = $1, amount = $4
			WHERE "B_" = $2 AND id = $3 AND state = 'PENDING'
			AND (amount IS NULL OR amount = $4) RETURNING id
		) INSERT INTO blind_signatures ("C_", id, amount, created_at, dleq_e, dleq_s, state)
		SELECT $1, id, $4, $5, $6, $7, 'SIGNED' FROM signed`, sig.C_, sig.B_, sig.Id, sig.Amount, sig.CreatedAt, dleq_e_bytes, dleq_s_bytes)
		if err != nil {
			return databaseError(fmt.Errorf("save restore signature: %w", err))
		}
		if tag.RowsAffected() != 1 {
			return databaseError(fmt.Errorf("no matching pending reservation for %s in keyset %s with amount %d", sig.B_, sig.Id, sig.Amount))
		}
	}
	return nil
}

func (pql Postgresql) Close() {
	pql.pool.Close()
}
