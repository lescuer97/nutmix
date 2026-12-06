package routes

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	m "github.com/lescuer97/nutmix/internal/mint"
	"github.com/lescuer97/nutmix/internal/utils"
)

func AuthActivatedMiddleware(mint *m.Mint) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !mint.Config.MINT_REQUIRE_AUTH {
			slog.Warn(fmt.Errorf("tried using route that does not exist because auth not being active").Error())
			c.JSON(404, "route does not exists")
			c.Abort()
			return
		}
		c.Next()
	}
}

func v1AuthRoutes(r *gin.Engine, mint *m.Mint) {
	v1 := r.Group("/v1")
	auth := v1.Group("/auth")
	auth.Use(AuthActivatedMiddleware(mint))

	auth.GET("/blind/keys", func(c *gin.Context) {
		keys, err := mint.Signer.GetAuthActiveKeys()
		if err != nil {
			slog.Warn("mint.Signer.GetAuthActiveKeys()", slog.Any("error", err))
			c.JSON(400, cashu.ErrorCodeToResponse(cashu.KEYSET_NOT_KNOW, nil))
			return
		}

		c.JSON(200, keys)
	})

	auth.GET("/blind/keys/:id", func(c *gin.Context) {
		id := c.Param("id")

		keysets, err := mint.Signer.GetAuthKeysById(id)

		if err != nil {
			slog.Warn("mint.Signer.GetAuthKeysById(id)", slog.Any("error", err))
			c.JSON(400, cashu.ErrorCodeToResponse(cashu.KEYSET_NOT_KNOW, nil))
			return
		}

		c.JSON(200, keysets)
	})

	auth.GET("/blind/keysets", func(c *gin.Context) {
		keys, err := mint.Signer.GetAuthKeys()
		if err != nil {
			slog.Error("mint.Signer.GetAuthKeys()", slog.Any("error", err))
			c.JSON(400, cashu.ErrorCodeToResponse(cashu.KEYSET_NOT_KNOW, nil))
			return
		}

		c.JSON(200, keys)
	})

	auth.POST("/blind/mint", func(c *gin.Context) {
		var mintRequest cashu.PostMintBolt11Request
		err := c.BindJSON(&mintRequest)
		if err != nil {
			slog.Info("Incorrect body", slog.Any("error", err))
			c.JSON(400, "Malformed body request")
			return
		}

		amountBlindMessages, amountErr := mintRequest.Outputs.Amount()
		if amountErr != nil || amountBlindMessages > mint.Config.MINT_AUTH_MAX_BLIND_TOKENS {
			slog.Warn("Trying to mint auth tokens over the limit")
			c.JSON(400, cashu.ErrorCodeToResponse(cashu.MAXIMUM_BAT_MINT_LIMIT_EXCEEDED, nil))
			return
		}
		tx, err := mint.MintDB.GetTx(c.Request.Context())
		if err != nil {
			_ = c.Error(fmt.Errorf("m.MintDB.GetTx(ctx). %w", err))
			c.JSON(500, cashu.ErrorCodeToResponse(cashu.UNKNOWN, nil))
			return
		}
		defer func() {
			rollbackErr := mint.MintDB.Rollback(c.Request.Context(), tx)
			if rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
				slog.Warn("rollback error", slog.Any("error", rollbackErr))
			}
		}()

		keysets, err := mint.Signer.GetAuthKeys()
		if err != nil {
			slog.Error("mint.Signer.GetKeys()", slog.Any("error", err))
			errorCode, details := utils.ParseErrorToCashuErrorCode(err)
			c.JSON(400, cashu.ErrorCodeToResponse(errorCode, details))
			return
		}
		unit, err := mint.VerifyOutputs(mintRequest.Outputs, keysets.Keysets)
		if err != nil {
			slog.Warn("mint.VerifyOutputs(mintRequest.Outputs)", slog.Any("error", err))
			errorCode, details := utils.ParseErrorToCashuErrorCode(err)
			c.JSON(400, cashu.ErrorCodeToResponse(errorCode, details))
			return
		}

		err = mint.ValidateOutputsNotSpent(tx, mintRequest.Outputs)
		if err != nil {
			slog.Warn("mint.VerifyOutputs(mintRequest.Outputs)", slog.Any("error", err))
			errorCode, details := utils.ParseErrorToCashuErrorCode(err)
			c.JSON(400, cashu.ErrorCodeToResponse(errorCode, details))
			return
		}

		if unit != cashu.AUTH {
			details := `You can only use "auth" tokens in this endpoint`
			c.JSON(400, cashu.ErrorCodeToResponse(cashu.UNIT_NOT_SUPPORTED, &details))
			return
		}

		if err := mint.MintDB.ReserveBlindMessages(tx, mintRequest.Outputs); err != nil {
			if errors.Is(err, cashu.ErrBlindMessageAlreadySigned) {
				errorCode, details := utils.ParseErrorToCashuErrorCode(err)
				c.JSON(400, cashu.ErrorCodeToResponse(errorCode, details))
			} else {
				_ = c.Error(fmt.Errorf("reserve blind auth outputs: %w", err))
				c.JSON(500, cashu.ErrorCodeToResponse(cashu.UNKNOWN, nil))
			}
			return
		}

		blindedSignatures, recoverySigsDb, err := mint.Signer.SignBlindMessages(mintRequest.Outputs)
		if err != nil {
			slog.Warn("mint.Signer.SignBlindMessages(mintRequest.Outputs)", slog.Any("error", err))
			errorCode, details := utils.ParseErrorToCashuErrorCode(err)
			c.JSON(400, cashu.ErrorCodeToResponse(errorCode, details))
			return
		}

		err = mint.MintDB.SaveRestoreSigs(tx, recoverySigsDb)
		if err != nil {
			slog.Error("SetRecoverySigs on minting", slog.Any("error", err))
			slog.Error("recoverySigsDb", slog.Any("recovery_sigs", recoverySigsDb))
			_ = c.Error(fmt.Errorf("mint.MintDB.SaveRestoreSigs(tx). %w", err))
			c.JSON(500, cashu.ErrorCodeToResponse(cashu.UNKNOWN, nil))
			return
		}

		err = mint.MintDB.Commit(c.Request.Context(), tx)
		if err != nil {
			_ = c.Error(fmt.Errorf("mint.MintDB.Commit(ctx tx). %w", err))
			c.JSON(500, cashu.ErrorCodeToResponse(cashu.UNKNOWN, nil))
			return
		}

		c.JSON(200, cashu.PostMintBolt11Response{
			Signatures: blindedSignatures,
		})
	})
}
