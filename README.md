# Grey — Payout Audit & Hardening

## Overview

This project is a cross-border payout system built with **Go** (backend API), **React + TypeScript** (frontend), and **PostgreSQL** (database), with a mock payout provider simulating external bank transfers.

An audit of the original PR #42 codebase identified **20 bugs and security vulnerabilities** across the stack. This repository contains the **hardened version** with all critical and high-priority fixes applied.

## Architecture

```
┌──────────────┐     ┌──────────────┐     ┌──────────────────┐
│  React App   │────▶│   Go API     │────▶│  Mock Payout     │
│  :3000       │     │  :4000       │     │  Provider :4005  │
└──────────────┘     └──────┬───────┘     └──────────────────┘
                            │
                     ┌──────▼───────┐
                     │  PostgreSQL  │
                     │  :5432       │
                     └──────────────┘
```

## Local Setup

### Prerequisites
- Go 1.22+
- Node.js v20+
- Docker & Docker Compose

### Quick Start
```bash
# 1. Start PostgreSQL and the Mock Payout Provider
docker compose up -d

# 2. Start the Go API server (runs migrations & seeds on startup)
cd apps/api
go mod tidy
go run ./cmd/server

# 3. In a second terminal, start the React + TypeScript frontend
cd apps/web
npm install
npm run dev
```

### Verification
- Web App: http://localhost:3000
- Go API Health: http://localhost:4000/health
- Mock Payout Provider: http://localhost:4005/health

---

## Audit Findings & Fixes

File and line references in the first three tables point at the original PR #42 code.

### Critical (P0) — Data Loss / Financial Integrity

| # | Bug | File | Fix |
|---|-----|------|-----|
| 1 | **Race condition on wallet balance** — no row-level lock allows concurrent transfers to overdraw | `transfer.go:60` | Added `SELECT ... FOR UPDATE` to acquire row lock before balance check |
| 2 | **External HTTP call inside DB transaction** — if provider succeeds but commit fails, money is sent with no record; holds DB connection for full round-trip | `transfer.go:84-89` | Restructured to **saga pattern**: Phase 1 (atomic tx: lock, debit, INSERT as PENDING), Phase 2 (payout call outside tx), Phase 3 (settle: COMPLETED on success, FAILED + refund on a definite rejection, left PENDING when the outcome is unknown — see #15) |
| 3 | **Client-supplied fee and exchangeRate trusted** — attacker can POST zero fee and manipulated rate | `main.go:184-206` | Server re-fetches quote from DB by `quoteId`, validates expiry, recalculates fee server-side |

### High (P1) — Security Vulnerabilities

| # | Bug | File | Fix |
|---|-----|------|-----|
| 4 | **No input validation** — negative amounts, zero amounts, excessive decimals all accepted | `transfer.go` | Added validation: amount > 0 and ≤ 1,000,000; non-empty IDs; rate > 0; fee ≥ 0. Runs before the quote lookup and returns 400 (see #18) |
| 5 | **No wallet ownership check** — any user can transfer from any wallet | `transfer.go:60` | Added `AND user_id = $2` to the wallet SELECT, and to the recipient SELECT (see #17) |
| 6 | **No webhook signature verification** — anyone can POST and mark transfers as completed | `main.go:216-235` | Added HMAC-SHA256 signature verification using `X-Webhook-Signature` header with `hmac.Equal()` to prevent timing attacks |
| 7 | **No status state machine** — COMPLETED transfers can be set back to PENDING | `main.go:226-228` | Only PENDING → COMPLETED or PENDING → FAILED; terminal states reject updates with 409. The transition is a single `UPDATE ... WHERE status = 'PENDING'`, so concurrent webhooks can't both apply. A FAILED webhook refunds the wallet in the same transaction |

### Medium (P2) — Reliability & Correctness

| # | Bug | File | Fix |
|---|-----|------|-----|
| 8 | **No HTTP client timeout** — default Go client with no timeout; hanging provider holds goroutine and DB connection forever | `client.go:35` | Created `http.Client{Timeout: 10 * time.Second}` replacing `http.Post()` |
| 9 | **In-memory idempotency** — `sync.Mutex` + map doesn't survive restarts, doesn't work across replicas | `transfer.go:37-39` | Replaced with DB-backed idempotency: `idempotency_key` column, UNIQUE per `(user_id, idempotency_key)`, catches `pq.Error` code 23505 (see #16) |
| 10 | **Frontend double-submit** — no loading state on send button, no idempotency key sent | `SendMoneyPage.tsx` | Added `submitting` state, disabled button during send, `crypto.randomUUID()` as `Idempotency-Key` header |
| 11 | **DOUBLE PRECISION for money** — IEEE 754 floating point: 0.1 + 0.2 ≠ 0.3 | `db.go` | Changed all money columns to `NUMERIC(18,4)`, exchange rates to `NUMERIC(18,8)` |
| 12 | **toFixed(2) for money display** — JavaScript floating point rounding in UI | `SendMoneyPage.tsx` | Replaced with `Intl.NumberFormat` for locale-aware currency formatting |

### Additional Fixes (Bonus)

| # | Bug | File | Fix |
|---|-----|------|-----|
| 13 | **N+1 query** on GET /api/transfers — per-transfer query to fetch recipient | `main.go:130-141` | Replaced with single `LEFT JOIN recipients` query |
| 14 | **No DB indexes** on transfers.user_id and transfers.wallet_id | `db.go` | Added `CREATE INDEX` statements |

### Second Pass — Found by Testing the Hardened Build

| # | Bug | File | Fix |
|---|-----|------|-----|
| 15 | **Provider timeout treated as failure** — on a 504 the transfer was marked FAILED, but the provider had already queued the payout: money sent, record says failed | `service/transfer.go`, `payout/client.go` | The client now tells a definite rejection (4xx other than 408/429, returned as `RejectedError`) from an unknown outcome (timeout, network error, 5xx). Definite rejection → FAILED + wallet refunded atomically, HTTP 502. Unknown outcome → transfer stays **PENDING**, HTTP 202; the payout webhook settles it |
| 16 | **Idempotent retry broke after 30s** — the quote expiry check ran before the idempotency lookup, so retrying a transfer that already succeeded returned "quote has expired" | `cmd/server/main.go` | Idempotency lookup now runs before the quote check. Replays return the original transfer with 200. Reusing a key for a different wallet, recipient or amount returns 422. Keys are scoped per user |
| 17 | **No recipient ownership check** — a user could pay out to another user's saved recipient | `service/transfer.go` | Added `AND user_id = $2` to the recipient SELECT |
| 18 | **Every error returned 500** — validation, insufficient funds and ownership errors were all `500 Internal Server Error`, and DB errors leaked to clients | `cmd/server/main.go` | Service returns typed errors; `writeTransferError` maps them (see table below). Unexpected errors are logged and returned as a generic 500 |
| 19 | **UI said "sent" for unconfirmed payouts** | `SendMoneyPage.tsx` | A PENDING result shows "Transfer submitted — the payout is being confirmed." |

### `POST /api/transfers` responses

| Status | When |
|---|---|
| 201 | Transfer created and the provider confirmed the payout (`COMPLETED`) |
| 202 | Transfer created, provider outcome unknown (`PENDING`, settled by webhook) |
| 200 | Replay of an earlier request with the same `Idempotency-Key` |
| 400 | Invalid input, unknown quote, or expired quote |
| 404 | Wallet or recipient not found, or not owned by the user |
| 422 | Insufficient funds, or `Idempotency-Key` reused for a different transfer |
| 502 | Provider rejected the payout; the wallet was refunded |

### Noted But Not Fixed (would mention in architecture discussion)

| Bug | Location | Recommended Fix |
|-----|----------|----------------|
| CORS wildcard `*` | `main.go:20` | Whitelist frontend origin |
| No real auth — hardcoded fallback UUID | `main.go:31-36` | JWT middleware |
| Quote cache has no TTL eviction | `quote_cache.go` | Background goroutine to sweep expired entries |
| PostgreSQL trust auth in Docker | `docker-compose.yml` | Set `POSTGRES_PASSWORD` |
| No graceful shutdown | `main.go` | `context.WithCancel` + `http.Server.Shutdown` |
| float64 for money in Go structs (balances show as `830.8999999999999`) | `transfer.go` | Use `shopspring/decimal` or integer cents |
| Quotes are reusable and not tied to an amount, currency pair, or user | `main.go` (quotes) | Store amount + user on the quote; mark it used inside the transfer transaction |
| Transfers can stay PENDING if the webhook never arrives | `service/transfer.go` | Reconciliation worker that queries the provider by `reference` and settles stale PENDING transfers |
| Frontend makes a new `Idempotency-Key` per click, so a retry after a network error is a new transfer | `SendMoneyPage.tsx` | Create the key once per quote and reuse it until the transfer succeeds |

---

## Files Changed

```
apps/api/internal/service/transfer.go  — Saga pattern, FOR UPDATE, input validation, wallet + recipient ownership,
                                         DB idempotency, typed errors, PENDING on unknown outcome, atomic fail + refund
apps/api/cmd/server/main.go            — Server-side quote validation, idempotent replay before quote check,
                                         error → status mapping, webhook HMAC, atomic state machine, N+1 fix
apps/api/internal/db/db.go             — NUMERIC precision, per-user idempotency index, indexes
apps/api/internal/payout/client.go     — HTTP client timeout, definite rejection vs unknown outcome
apps/web/src/pages/SendMoneyPage.tsx   — Double-submit guard, idempotency key, Intl.NumberFormat, PENDING message
apps/web/src/api/client.ts             — Header passthrough (unchanged structure)
```

## Testing

Run with `docker compose up -d` and the API on :4000. Each request below lists the expected status.

```bash
W=aaaa1111-1111-1111-1111-111111111111   # Ada's USD wallet
R=cccc1111-1111-1111-1111-111111111111   # Ada's NGN recipient

# Health — 200
curl http://localhost:4000/health
curl http://localhost:4005/health

# Quote (valid for 30 seconds)
QUOTE_ID=$(curl -s -X POST http://localhost:4000/api/quotes \
  -H 'Content-Type: application/json' \
  -d '{"fromCurrency":"USD","toCurrency":"NGN","amount":50}' | jq -r .quoteId)

# Transfer — 201 COMPLETED. fee/exchangeRate in the body are ignored; the server uses the quote.
curl -s -X POST http://localhost:4000/api/transfers \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: test-001' \
  -d "{\"senderWalletId\":\"$W\",\"recipientId\":\"$R\",\"quoteId\":\"$QUOTE_ID\",\"amount\":50}" | jq

# Same request again (even after the quote expires) — 200, same transfer id, no second debit
# Same key with a different amount — 422

# Payout landed at the mock provider
curl -s http://localhost:4005/__payouts | jq

# Negative amount — 400
curl -s -X POST http://localhost:4000/api/transfers -H 'Content-Type: application/json' \
  -d "{\"senderWalletId\":\"$W\",\"recipientId\":\"$R\",\"quoteId\":\"fake\",\"amount\":-100}" | jq

# Another user's wallet — 404
curl -s -X POST http://localhost:4000/api/transfers -H 'Content-Type: application/json' \
  -H 'X-User-Id: 22222222-2222-2222-2222-222222222222' \
  -d "{\"senderWalletId\":\"$W\",\"recipientId\":\"$R\",\"quoteId\":\"$QUOTE_ID\",\"amount\":5}" | jq

# Race condition — concurrent transfers never overdraw (later ones get 422 insufficient funds)
QUOTE_ID=$(curl -s -X POST http://localhost:4000/api/quotes -H 'Content-Type: application/json' \
  -d '{"fromCurrency":"USD","toCurrency":"NGN","amount":100}' | jq -r .quoteId)
for i in $(seq 1 12); do
  curl -s -o /dev/null -w '%{http_code}\n' -X POST http://localhost:4000/api/transfers \
    -H 'Content-Type: application/json' -H "Idempotency-Key: race-$i-$RANDOM" \
    -d "{\"senderWalletId\":\"$W\",\"recipientId\":\"$R\",\"quoteId\":\"$QUOTE_ID\",\"amount\":100}" &
done; wait
curl -s http://localhost:4000/api/wallets | jq

# Provider timeouts — the field is failRate504 (0..1); POST the full config each time
curl -X POST http://localhost:4005/__config \
  -H 'Content-Type: application/json' \
  -d '{"failRate504":1,"delayMs":150}'
# A transfer now returns 202 PENDING: the mock records the payout before answering 504,
# so the money may have gone out and the wallet must NOT be refunded.
# Reset afterwards:
curl -X POST http://localhost:4005/__config \
  -H 'Content-Type: application/json' \
  -d '{"failRate504":0,"delayMs":150}'

# Webhook — signature is hex HMAC-SHA256 of the raw body with WEBHOOK_SECRET (dev default: test-secret)
BODY='{"transferId":"<PENDING_TRANSFER_ID>","status":"COMPLETED","providerRef":"PRV-1"}'
SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac test-secret | awk '{print $NF}')
curl -s -X POST http://localhost:4000/webhooks/payout -H "X-Webhook-Signature: $SIG" -d "$BODY"
# 200 the first time, 409 after that. No/bad signature — 401. status FAILED refunds the wallet once.

# Expired quote — wait 31 seconds after getting a quote, then use it with a new key — 400
```
