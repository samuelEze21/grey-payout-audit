package service

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"grey-payout-api/internal/events"
	"grey-payout-api/internal/payout"
)

// Errors the HTTP layer maps to status codes. Wrapped errors carry detail;
// match them with errors.Is.
var (
	ErrInvalidInput      = errors.New("invalid input")
	ErrWalletNotFound    = errors.New("wallet not found")
	ErrRecipientNotFound = errors.New("recipient not found")
	ErrInsufficientFunds = errors.New("insufficient funds")
	ErrPayoutRejected    = errors.New("payout rejected by provider; wallet refunded")
	ErrNotPending        = errors.New("transfer is not pending")
)

type Transfer struct {
	ID             string  `json:"id"`
	UserID         string  `json:"user_id"`
	WalletID       string  `json:"wallet_id"`
	RecipientID    string  `json:"recipient_id"`
	Amount         float64 `json:"amount"`
	Fee            float64 `json:"fee"`
	ExchangeRate   float64 `json:"exchange_rate"`
	PayoutAmount   float64 `json:"payout_amount"`
	Status         string  `json:"status"`
	ProviderRef    string  `json:"provider_ref"`
	IdempotencyKey string  `json:"idempotency_key,omitempty"`
}

type TransferInput struct {
	UserID         string
	SenderWalletID string
	RecipientID    string
	QuoteID        string
	Amount         float64
	Fee            float64
	ExchangeRate   float64
	IdempotencyKey string
}

// ValidateRequest checks the client-supplied fields. The handler calls it
// before looking up the quote, so a bad amount is reported as such.
func ValidateRequest(in TransferInput) error {
	// --- Fix 4: Input validation ---
	if in.Amount <= 0 || in.Amount > 1_000_000 {
		return fmt.Errorf("%w: amount must be greater than 0 and at most 1,000,000", ErrInvalidInput)
	}
	if in.SenderWalletID == "" {
		return fmt.Errorf("%w: senderWalletId is required", ErrInvalidInput)
	}
	if in.RecipientID == "" {
		return fmt.Errorf("%w: recipientId is required", ErrInvalidInput)
	}
	if in.QuoteID == "" {
		return fmt.Errorf("%w: quoteId is required", ErrInvalidInput)
	}
	return nil
}

// FindByIdempotencyKey returns the user's transfer made with this key, or
// nil if there is none. Keys are scoped per user.
func FindByIdempotencyKey(db *sql.DB, userID, key string) (*Transfer, error) {
	if key == "" {
		return nil, nil
	}
	var t Transfer
	err := db.QueryRow(`
		SELECT id, user_id, wallet_id, recipient_id, amount, fee, exchange_rate, payout_amount, status, COALESCE(provider_ref, '')
		FROM transfers WHERE user_id = $1 AND idempotency_key = $2`,
		userID, key,
	).Scan(&t.ID, &t.UserID, &t.WalletID, &t.RecipientID,
		&t.Amount, &t.Fee, &t.ExchangeRate, &t.PayoutAmount,
		&t.Status, &t.ProviderRef)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("idempotency check failed: %w", err)
	}
	t.IdempotencyKey = key
	return &t, nil
}

// MarkFailedAndRefund moves a PENDING transfer to FAILED and credits the
// debit back to the wallet, in one transaction. It returns ErrNotPending if
// the transfer has already reached a terminal state, so a refund can never
// happen twice.
func MarkFailedAndRefund(db *sql.DB, transferID string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var walletID string
	var refund float64
	err = tx.QueryRow(`
		UPDATE transfers SET status = 'FAILED'
		WHERE id = $1 AND status = 'PENDING'
		RETURNING wallet_id, amount + fee`,
		transferID,
	).Scan(&walletID, &refund)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotPending
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE wallets SET balance = balance + $1 WHERE id = $2", refund, walletID); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkCompleted moves a PENDING transfer to COMPLETED. It returns
// ErrNotPending if the transfer is already terminal.
func MarkCompleted(db *sql.DB, transferID, providerRef string) error {
	res, err := db.Exec(`
		UPDATE transfers SET status = 'COMPLETED', provider_ref = COALESCE(NULLIF($1, ''), provider_ref)
		WHERE id = $2 AND status = 'PENDING'`,
		providerRef, transferID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotPending
	}
	return nil
}

// ExecuteTransfer debits the wallet, records the transfer and calls the
// payout provider. On success the transfer is COMPLETED, or PENDING when the
// provider's answer was ambiguous (timeout, 5xx); a PENDING transfer is
// settled later by the payout webhook. If the provider definitely rejected
// the payout, the wallet is refunded and ErrPayoutRejected is returned.
func ExecuteTransfer(db *sql.DB, in TransferInput) (*Transfer, error) {
	if err := ValidateRequest(in); err != nil {
		return nil, err
	}
	if in.ExchangeRate <= 0 {
		return nil, fmt.Errorf("%w: exchange rate must be positive", ErrInvalidInput)
	}
	if in.Fee < 0 {
		return nil, fmt.Errorf("%w: fee cannot be negative", ErrInvalidInput)
	}

	// ============================================================
	// PHASE 1: Atomic DB transaction — lock wallet, debit, insert PENDING
	// ============================================================
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Fix 1: SELECT FOR UPDATE to prevent race condition on balance
	// Fix 5: AND user_id = $2 to enforce wallet ownership
	var balance float64
	err = tx.QueryRow(
		"SELECT balance FROM wallets WHERE id = $1 AND user_id = $2 FOR UPDATE",
		in.SenderWalletID, in.UserID,
	).Scan(&balance)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrWalletNotFound
	}
	if err != nil {
		return nil, err
	}

	totalDebit := in.Amount + in.Fee
	if balance < totalDebit {
		return nil, ErrInsufficientFunds
	}

	// Recipient must belong to the same user
	var recCurrency, recAccount string
	err = tx.QueryRow(
		"SELECT currency, account_number FROM recipients WHERE id = $1 AND user_id = $2",
		in.RecipientID, in.UserID,
	).Scan(&recCurrency, &recAccount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRecipientNotFound
	}
	if err != nil {
		return nil, err
	}

	// Debit wallet
	_, err = tx.Exec(
		"UPDATE wallets SET balance = balance - $1 WHERE id = $2",
		totalDebit, in.SenderWalletID,
	)
	if err != nil {
		return nil, err
	}

	transferID := uuid.NewString()
	payoutAmount := in.Amount * in.ExchangeRate

	// Fix 2 (Saga): Insert transfer as PENDING with empty provider_ref BEFORE calling provider
	// Fix 9: Include idempotency_key, UNIQUE per user
	_, err = tx.Exec(`
		INSERT INTO transfers (
			id, user_id, wallet_id, recipient_id, amount, fee, exchange_rate,
			payout_amount, status, provider_ref, idempotency_key
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'PENDING','',NULLIF($9, ''))`,
		transferID, in.UserID, in.SenderWalletID, in.RecipientID,
		in.Amount, in.Fee, in.ExchangeRate, payoutAmount, in.IdempotencyKey,
	)
	if err != nil {
		// A concurrent request with the same key won the insert: roll back
		// our debit and return the transfer it created.
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			_ = tx.Rollback()
			existing, ferr := FindByIdempotencyKey(db, in.UserID, in.IdempotencyKey)
			if ferr != nil {
				return nil, ferr
			}
			if existing == nil {
				return nil, fmt.Errorf("idempotency conflict for key %q", in.IdempotencyKey)
			}
			return existing, nil
		}
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	t := &Transfer{
		ID:             transferID,
		UserID:         in.UserID,
		WalletID:       in.SenderWalletID,
		RecipientID:    in.RecipientID,
		Amount:         in.Amount,
		Fee:            in.Fee,
		ExchangeRate:   in.ExchangeRate,
		PayoutAmount:   payoutAmount,
		Status:         "PENDING",
		IdempotencyKey: in.IdempotencyKey,
	}

	// ============================================================
	// PHASE 2: Call payout provider OUTSIDE the DB transaction
	// ============================================================
	payoutRes, err := payout.SendPayout(payout.PayoutRequest{
		Reference:     transferID,
		Amount:        payoutAmount,
		Currency:      recCurrency,
		AccountNumber: recAccount,
	})

	// ============================================================
	// PHASE 3: Settle based on the provider's answer
	// ============================================================
	if err != nil {
		var rejected *payout.RejectedError
		if errors.As(err, &rejected) {
			// Provider definitely did not send the money: fail and refund.
			log.Printf("payout rejected for transfer %s: %v", transferID, err)
			if rerr := MarkFailedAndRefund(db, transferID); rerr != nil && !errors.Is(rerr, ErrNotPending) {
				log.Printf("refund failed for transfer %s: %v", transferID, rerr)
				return nil, fmt.Errorf("payout rejected and refund failed: %w", rerr)
			}
			return nil, ErrPayoutRejected
		}
		// Ambiguous (timeout, 5xx): the money may have gone out. Keep the
		// transfer PENDING and let the webhook or reconciliation settle it.
		log.Printf("payout outcome unknown for transfer %s, left PENDING: %v", transferID, err)
		return t, nil
	}

	if payoutRes.Status == "COMPLETED" {
		err := MarkCompleted(db, transferID, payoutRes.ProviderRef)
		switch {
		case err == nil:
			t.Status = "COMPLETED"
			events.GetBus().Publish("transfer.completed", t)
		case errors.Is(err, ErrNotPending):
			// A webhook settled it first; report what is stored.
			_ = db.QueryRow("SELECT status FROM transfers WHERE id = $1", transferID).Scan(&t.Status)
		default:
			log.Printf("failed to mark transfer %s completed, left PENDING: %v", transferID, err)
		}
	} else {
		// Accepted but not final yet (e.g. QUEUED): record the ref, stay PENDING.
		_, _ = db.Exec("UPDATE transfers SET provider_ref = $1 WHERE id = $2 AND status = 'PENDING'",
			payoutRes.ProviderRef, transferID)
	}
	t.ProviderRef = payoutRes.ProviderRef
	return t, nil
}
