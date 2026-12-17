package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"
	"grey-payout-api/internal/cache"
	"grey-payout-api/internal/db"
	"grey-payout-api/internal/service"
)

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// TODO: In production, restrict to actual frontend origin
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-User-Id, Idempotency-Key")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func getUserID(r *http.Request) string {
	if id := r.Header.Get("X-User-Id"); id != "" {
		return id
	}
	return "11111111-1111-1111-1111-111111111111"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeTransferError maps service errors to HTTP status codes. Anything
// unrecognised is a 500 with a generic message, so DB details don't leak.
func writeTransferError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, service.ErrInvalidInput):
		status = http.StatusBadRequest
	case errors.Is(err, service.ErrWalletNotFound), errors.Is(err, service.ErrRecipientNotFound):
		status = http.StatusNotFound
	case errors.Is(err, service.ErrInsufficientFunds):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, service.ErrPayoutRejected):
		status = http.StatusBadGateway
	}
	msg := err.Error()
	if status == http.StatusInternalServerError {
		log.Printf("transfer error: %v", err)
		msg = "internal error"
	}
	writeJSON(w, status, map[string]string{"error": msg})
}

// Fix 6: HMAC signature verification helper
func verifyWebhookSignature(body []byte, signature string) bool {
	secret := os.Getenv("WEBHOOK_SECRET")
	if secret == "" {
		secret = "test-secret" // Dev default
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(signature))
}

func main() {
	conn := db.Connect()
	defer conn.Close()
	db.MigrateAndSeed(conn)

	quoteCache := cache.NewQuoteCache()
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("GET /api/wallets", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query("SELECT id, user_id, currency, balance FROM wallets WHERE user_id = $1", getUserID(r))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()

		type Wallet struct {
			ID       string  `json:"id"`
			UserID   string  `json:"user_id"`
			Currency string  `json:"currency"`
			Balance  float64 `json:"balance"`
		}
		wallets := []Wallet{}
		for rows.Next() {
			var wl Wallet
			_ = rows.Scan(&wl.ID, &wl.UserID, &wl.Currency, &wl.Balance)
			wallets = append(wallets, wl)
		}
		writeJSON(w, http.StatusOK, map[string]any{"wallets": wallets})
	})

	mux.HandleFunc("GET /api/recipients", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query("SELECT id, bank_name, account_number, currency FROM recipients WHERE user_id = $1", getUserID(r))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()

		type Recipient struct {
			ID            string `json:"id"`
			BankName      string `json:"bank_name"`
			AccountNumber string `json:"account_number"`
			Currency      string `json:"currency"`
		}
		recs := []Recipient{}
		for rows.Next() {
			var rec Recipient
			_ = rows.Scan(&rec.ID, &rec.BankName, &rec.AccountNumber, &rec.Currency)
			recs = append(recs, rec)
		}
		writeJSON(w, http.StatusOK, map[string]any{"recipients": recs})
	})

	// Fixed: JOIN instead of N+1 query
	mux.HandleFunc("GET /api/transfers", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query(`
			SELECT t.id, t.recipient_id, t.amount, t.fee, t.exchange_rate, t.payout_amount, t.status, COALESCE(t.provider_ref, ''),
			       r.bank_name, r.account_number, r.currency
			FROM transfers t
			LEFT JOIN recipients r ON r.id = t.recipient_id
			WHERE t.user_id = $1
			ORDER BY t.created_at DESC LIMIT 25`, getUserID(r))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()

		type TransferRow struct {
			ID           string            `json:"id"`
			RecipientID  string            `json:"recipient_id"`
			Amount       float64           `json:"amount"`
			Fee          float64           `json:"fee"`
			ExchangeRate float64           `json:"exchange_rate"`
			PayoutAmount float64           `json:"payout_amount"`
			Status       string            `json:"status"`
			ProviderRef  string            `json:"provider_ref"`
			Recipient    map[string]string `json:"recipient,omitempty"`
		}
		list := []TransferRow{}
		for rows.Next() {
			var t TransferRow
			var bankName, accNum, curr sql.NullString
			_ = rows.Scan(&t.ID, &t.RecipientID, &t.Amount, &t.Fee, &t.ExchangeRate,
				&t.PayoutAmount, &t.Status, &t.ProviderRef,
				&bankName, &accNum, &curr)
			if bankName.Valid {
				t.Recipient = map[string]string{
					"bank_name":      bankName.String,
					"account_number": accNum.String,
					"currency":       curr.String,
				}
			}
			list = append(list, t)
		}

		writeJSON(w, http.StatusOK, map[string]any{"transfers": list})
	})

	mux.HandleFunc("POST /api/quotes", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			FromCurrency string  `json:"fromCurrency"`
			ToCurrency   string  `json:"toCurrency"`
			Amount       float64 `json:"amount"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		rate, ok := quoteCache.Get(req.FromCurrency + ":" + req.ToCurrency)
		if !ok {
			rate = 1500.0
		}
		fee := math.Min(req.Amount*0.01, 6.0) + 1.5
		payoutAmount := req.Amount * rate
		quoteID := uuid.NewString()
		expiresAt := time.Now().UTC().Add(30 * time.Second)

		_, err := conn.Exec(
			"INSERT INTO fx_quotes (id, from_currency, to_currency, rate, expires_at) VALUES ($1,$2,$3,$4,$5)",
			quoteID, req.FromCurrency, req.ToCurrency, rate, expiresAt,
		)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"quoteId":      quoteID,
			"rate":         rate,
			"fee":          fee,
			"payoutAmount": payoutAmount,
			"expiresAt":    expiresAt,
		})
	})

	mux.HandleFunc("POST /api/transfers", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SenderWalletID string  `json:"senderWalletId"`
			RecipientID    string  `json:"recipientId"`
			QuoteID        string  `json:"quoteId"`
			Amount         float64 `json:"amount"`
			Fee            float64 `json:"fee"`
			ExchangeRate   float64 `json:"exchangeRate"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		userID := getUserID(r)
		idemKey := r.Header.Get("Idempotency-Key")

		// Validate the request itself before anything else, so a bad amount
		// is reported as a bad amount.
		if err := service.ValidateRequest(service.TransferInput{
			SenderWalletID: req.SenderWalletID,
			RecipientID:    req.RecipientID,
			QuoteID:        req.QuoteID,
			Amount:         req.Amount,
		}); err != nil {
			writeTransferError(w, err)
			return
		}

		// Idempotent replay comes BEFORE the quote check: a retry of a
		// transfer that already went through must return it even after its
		// quote has expired.
		existing, err := service.FindByIdempotencyKey(conn, userID, idemKey)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if existing != nil {
			if existing.WalletID != req.SenderWalletID || existing.RecipientID != req.RecipientID ||
				math.Abs(existing.Amount-req.Amount) > 0.00005 {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
					"error": "Idempotency-Key was already used for a different transfer",
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"transfer": existing})
			return
		}

		// --- Fix 3: Server-side quote validation ---
		// Don't trust client-supplied fee and exchangeRate — re-fetch from DB
		var dbRate float64
		var dbExpiresAt time.Time
		err = conn.QueryRow(
			"SELECT rate, expires_at FROM fx_quotes WHERE id = $1",
			req.QuoteID,
		).Scan(&dbRate, &dbExpiresAt)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid or unknown quote ID"})
			return
		}
		if time.Now().After(dbExpiresAt) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "quote has expired, please request a new one"})
			return
		}

		// Recalculate fee server-side using the same formula as POST /api/quotes
		serverFee := math.Min(req.Amount*0.01, 6.0) + 1.5

		transfer, err := service.ExecuteTransfer(conn, service.TransferInput{
			UserID:         userID,
			SenderWalletID: req.SenderWalletID,
			RecipientID:    req.RecipientID,
			QuoteID:        req.QuoteID,
			Amount:         req.Amount,
			Fee:            serverFee, // Server-calculated, not client-supplied
			ExchangeRate:   dbRate,    // From DB, not client-supplied
			IdempotencyKey: idemKey,
		})
		if err != nil {
			writeTransferError(w, err)
			return
		}

		// 201: payout confirmed. 202: accepted, outcome not yet known
		// (provider timed out); the webhook will settle it.
		status := http.StatusCreated
		if transfer.Status == "PENDING" {
			status = http.StatusAccepted
		}
		writeJSON(w, status, map[string]any{"transfer": transfer})
	})

	mux.HandleFunc("POST /webhooks/payout", func(w http.ResponseWriter, r *http.Request) {
		// --- Fix 6: HMAC signature verification ---
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read body"})
			return
		}

		signature := r.Header.Get("X-Webhook-Signature")
		if signature == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing webhook signature"})
			return
		}
		if !verifyWebhookSignature(body, signature) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid webhook signature"})
			return
		}

		var req struct {
			TransferID  string `json:"transferId"`
			ProviderRef string `json:"providerRef"`
			Status      string `json:"status"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		// --- Fix 7: Status state machine — validate transition ---
		// Only allow PENDING -> COMPLETED or PENDING -> FAILED
		if req.Status != "COMPLETED" && req.Status != "FAILED" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid target status: " + req.Status,
			})
			return
		}

		var currentStatus string
		err = conn.QueryRow("SELECT status FROM transfers WHERE id = $1", req.TransferID).Scan(&currentStatus)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "transfer not found"})
			return
		}

		// The transition itself is conditional on status = 'PENDING' in SQL,
		// so two concurrent webhooks cannot both apply (or refund twice).
		if req.Status == "COMPLETED" {
			err = service.MarkCompleted(conn, req.TransferID, req.ProviderRef)
		} else {
			err = service.MarkFailedAndRefund(conn, req.TransferID)
		}
		if errors.Is(err, service.ErrNotPending) {
			_ = conn.QueryRow("SELECT status FROM transfers WHERE id = $1", req.TransferID).Scan(&currentStatus)
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "transfer is in terminal state: " + currentStatus,
			})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"received": true})
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "4000"
	}
	log.Printf("Grey Go API listening on http://localhost:%s", port)
	log.Fatal(http.ListenAndServe(":"+port, withCORS(mux)))
}
