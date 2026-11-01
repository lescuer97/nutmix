package mint

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lescuer97/nutmix/api/cashu"
)

func (m *Mint) verifyClams(ctx context.Context, clams cashu.AuthClams) error {
	if clams.Sub == "" {
		return cashu.ErrInvalidAuthToken
	}
	tx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return fmt.Errorf("m.MintDB.GetTx(ctx). %w", err)
	}
	defer m.rollbackIndependent(ctx, tx)

	now := time.Now()
	authUser, err := m.MintDB.GetAuthUser(tx, clams.Sub)
	if err != nil {
		// if the user doesn't exist we create it
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("m.MintDB.GetAuthUser(tx, clams.Sub). %w", err)
		}
		authUser.Sub = clams.Sub
		authUser.LastLoggedIn = uint64(now.Unix())
		err = m.MintDB.MakeAuthUser(tx, authUser)
		if err != nil {
			return fmt.Errorf("m.MintDB.MakeAuthUser(tx, authUser). %w", err)
		}
	}

	authUser.LastLoggedIn = uint64(now.Unix())
	err = m.MintDB.UpdateLastLoggedIn(tx, authUser.Sub, authUser.LastLoggedIn)
	if err != nil {
		return fmt.Errorf("m.MintDB.UpdateLastLoggedIn(tx,authUser.Sub, authUser.LastLoggedIn). %w", err)
	}

	err = m.MintDB.Commit(ctx, tx)
	if err != nil {
		return fmt.Errorf("mint.MintDB.Commit(ctx tx). %w", err)
	}

	return nil
}

func (m *Mint) VerifyAuthClearToken(ctx context.Context, token string) error {
	verifier := m.OICDClient.Verifier(&oidc.Config{ClientID: m.Config.MINT_AUTH_OICD_CLIENT_ID, Now: time.Now, SkipClientIDCheck: true}) //nolint:exhaustruct_v5

	idToken, err := verifier.Verify(ctx, token)
	if err != nil {
		return fmt.Errorf("verifier.Verify(ctx,token ). %w", err)
	}
	now := time.Now()
	if now.Unix() >= idToken.Expiry.Unix() {
		return cashu.ErrClearTokenExpired
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	err = idToken.Claims(&claims)
	if err != nil {
		return fmt.Errorf("idToken.Claims(&claims). %w", err)
	}
	if len(idToken.Audience) > 0 {
		audienceMatches := false
		for _, audience := range idToken.Audience {
			if audience == m.MintPubkey || audience == m.Config.MINT_AUTH_OICD_CLIENT_ID {
				audienceMatches = true
				break
			}
		}
		if !audienceMatches {
			return cashu.ErrInvalidAuthToken
		}
	}
	if claims.Sub == "" {
		return cashu.ErrInvalidAuthToken
	}
	err = m.verifyClams(ctx, cashu.AuthClams{Sub: claims.Sub}) //nolint:exhaustruct_v5
	if err != nil {
		return fmt.Errorf("m.verifyClams(clams). %w", err)
	}

	return nil
}

func (m *Mint) ReserveAuthBlindToken(ctx context.Context, authProof cashu.AuthProof) (cashu.Proof, error) {
	if m.MintDB == nil || m.Signer == nil || authProof.C.PublicKey == nil || authProof.Id == "" || !utf8.ValidString(authProof.Secret) {
		return cashu.Proof{}, cashu.ErrInvalidAuthToken
	}
	authProof.Amount = 1

	y, err := authProof.Y()
	if err != nil {
		return cashu.Proof{}, fmt.Errorf("authProof.Y(). %w", err)
	}
	// Reject used tokens before contacting the signer. The unique constraint on
	// (secret, y) decides concurrent reservations that both pass this check.
	if err := m.checkAuthBlindTokenUnused(ctx, y); err != nil {
		return cashu.Proof{}, err
	}

	proof := authProof.Proof(y, cashu.PROOF_PENDING)
	proofArray := cashu.Proofs{proof}
	keysets, err := m.Signer.GetAuthKeys()
	if err != nil {
		return cashu.Proof{}, fmt.Errorf("m.Signer.GetAuthKeys(). %w", err)
	}
	unit, err := checkProofsAreSameUnit(proofArray, keysets.Keysets)
	if err != nil {
		return cashu.Proof{}, fmt.Errorf("checkProofsAreSameUnit(proofArray, keysets.Keysets). %w", err)
	}
	if unit != cashu.AUTH {
		return cashu.Proof{}, cashu.ErrUnitNotSupported
	}
	reservationID, err := uuid.NewRandom()
	if err != nil {
		return cashu.Proof{}, fmt.Errorf("uuid.NewRandom(). %w", err)
	}
	reservation := reservationID.String()
	proof.Quote = &reservation
	proofArray[0].Quote = &reservation

	err = m.Signer.VerifyProofs(proofArray)
	if err != nil {
		return cashu.Proof{}, fmt.Errorf("m.Signer.VerifyProofs(proofArray, nil). %w", err)
	}

	tx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return cashu.Proof{}, fmt.Errorf("m.MintDB.GetTx(ctx). %w", err)
	}
	defer m.rollbackIndependent(ctx, tx)
	if err = m.MintDB.SaveProof(ctx, tx, proofArray); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "unique_y" {
			return cashu.Proof{}, errors.New("authProof already used")
		}
		return cashu.Proof{}, fmt.Errorf("m.MintDB.SaveProof(ctx, tx, proofArray). %w", err)
	}
	err = m.MintDB.Commit(ctx, tx)
	if err != nil {
		return cashu.Proof{}, fmt.Errorf("mint.MintDB.Commit(ctx tx). %w", err)
	}
	return proof, nil
}

func (m *Mint) checkAuthBlindTokenUnused(ctx context.Context, y cashu.WrappedPublicKey) error {
	tx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return err
	}
	defer m.rollbackIndependent(ctx, tx)
	proofs, err := m.MintDB.GetProofsFromSecretCurve(ctx, tx, []cashu.WrappedPublicKey{y})
	if err != nil {
		return err
	}
	if len(proofs) != 0 {
		return errors.New("authProof already used")
	}
	return nil
}

// FinishAuthBlindToken spends an owned reservation on success and releases it on failure.
func (m *Mint) FinishAuthBlindToken(ctx context.Context, proof cashu.Proof, success bool) error {
	if proof.Quote == nil || *proof.Quote == "" {
		return cashu.ErrInvalidAuthToken
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("finalize auth blind token reservation: %w", err)
		}

		tx, err := m.MintDB.GetTx(ctx)
		if err != nil {
			if attempt == 2 || ctx.Err() != nil {
				return fmt.Errorf("m.MintDB.GetTx(ctx). %w", err)
			}
			if err := waitForAuthFinalizationRetry(ctx); err != nil {
				return fmt.Errorf("finalize auth blind token reservation: %w", err)
			}
			continue
		}
		stored, err := m.MintDB.GetProofsFromSecretCurve(ctx, tx, []cashu.WrappedPublicKey{proof.Y})
		if err == nil {
			owned := len(stored) == 1 && stored[0].Quote != nil && *stored[0].Quote == *proof.Quote
			if !owned {
				m.rollbackIndependent(ctx, tx)
				if success {
					return errors.New("auth proof reservation ownership changed")
				}
				return nil
			}
			if success && stored[0].State == cashu.PROOF_SPENT {
				m.rollbackIndependent(ctx, tx)
				return nil
			}
			if stored[0].State != cashu.PROOF_PENDING {
				m.rollbackIndependent(ctx, tx)
				if success {
					return errors.New("auth proof reservation is not pending")
				}
				return nil
			}
			if success {
				stored.SetProofsState(cashu.PROOF_SPENT)
				err = m.MintDB.SetProofsState(ctx, tx, stored, cashu.PROOF_SPENT)
			} else {
				err = m.MintDB.DeleteProofs(ctx, tx, stored)
			}
		}
		if err == nil {
			err = m.MintDB.Commit(ctx, tx)
		}
		if err == nil {
			return nil
		}
		m.rollbackIndependent(ctx, tx)
		if attempt == 2 || ctx.Err() != nil {
			return fmt.Errorf("finalize auth blind token reservation: %w", err)
		}
		if err := waitForAuthFinalizationRetry(ctx); err != nil {
			return fmt.Errorf("finalize auth blind token reservation: %w", err)
		}
	}
	return errors.New("finalize auth blind token reservation failed")
}

func waitForAuthFinalizationRetry(ctx context.Context) error {
	timer := time.NewTimer(5 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (m *Mint) VerifyAuthBlindToken(ctx context.Context, authProof cashu.AuthProof) error {
	proof, err := m.ReserveAuthBlindToken(ctx, authProof)
	if err != nil {
		return err
	}
	return m.FinishAuthBlindToken(ctx, proof, true)
}
