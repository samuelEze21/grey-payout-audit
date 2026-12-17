package payout

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

type PayoutRequest struct {
	Reference     string  `json:"reference"`
	Amount        float64 `json:"amount"`
	Currency      string  `json:"currency"`
	AccountNumber string  `json:"accountNumber"`
}

type PayoutResponse struct {
	ProviderRef string `json:"providerRef"`
	Status      string `json:"status"`
}

// RejectedError means the provider definitely did NOT accept the payout
// (a 4xx answer other than 408/429), so no money left. Every other error
// (timeout, connection reset, 5xx, unreadable body) is ambiguous: the
// provider may already have sent the money, so callers must not treat it
// as a failure.
type RejectedError struct {
	StatusCode int
	Body       string
}

func (e *RejectedError) Error() string {
	return fmt.Sprintf("payout rejected by provider (%d): %s", e.StatusCode, e.Body)
}

// Fix 8: HTTP client with explicit timeout instead of http.DefaultClient
var httpClient = &http.Client{
	Timeout: 10 * time.Second,
}

func SendPayout(req PayoutRequest) (*PayoutResponse, error) {
	baseURL := os.Getenv("PAYOUT_PROVIDER_URL")
	if baseURL == "" {
		baseURL = "http://localhost:4005"
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	resp, err := httpClient.Post(baseURL+"/v1/payouts", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err // ambiguous: timeout or network error
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 &&
			resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
			return nil, &RejectedError{StatusCode: resp.StatusCode, Body: string(raw)}
		}
		// 5xx (e.g. 504 gateway timeout), 408, 429: outcome unknown
		return nil, fmt.Errorf("payout provider error (%d): %s", resp.StatusCode, string(raw))
	}

	var out PayoutResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}
