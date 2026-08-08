package simplepay

import (
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// midtransProvider implements Provider over the Midtrans Snap + Core APIs.
// Config mapping: APIKey = Midtrans Server Key, SecretKey = unused (client key),
// WebhookSecret = unused (signature derived from Server Key).
func init() {
	Register("midtrans", newMidtrans)
}

type midtransProvider struct {
	cfg     ProviderConfig
	baseURL string
	client  *http.Client
}

func newMidtrans(cfg ProviderConfig, httpClient *http.Client) (Provider, error) {
	base := cfg.BaseURL
	if base == "" {
		base = "https://app.midtrans.com"
		if cfg.Sandbox {
			base = "https://app.sandbox.midtrans.com"
		}
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("simplepay: midtrans requires APIKey (Server Key)")
	}
	return &midtransProvider{cfg: cfg, baseURL: base, client: httpClient}, nil
}

func (p *midtransProvider) Name() string { return "midtrans" }

func (p *midtransProvider) basicAuth(req *http.Request) {
	req.SetBasicAuth(p.cfg.APIKey, "")
}

// snapPayload builds the Snap /transactions body for the requested method.
func (p *midtransProvider) snapPayload(req *ChargeRequest) (map[string]interface{}, error) {
	channel := strings.ToLower(req.PaymentChannel)
	payload := map[string]interface{}{
		"transaction_details": map[string]interface{}{
			"order_id":     req.ReferenceID,
			"gross_amount": req.Amount,
		},
		"item_details": []map[string]interface{}{
			{
				"id":       req.ReferenceID,
				"price":    req.Amount,
				"quantity": 1,
				"name":     req.Description,
			},
		},
		"customer_details": map[string]interface{}{
			"email": req.CustomerEmail,
			"phone": req.CustomerPhone,
		},
		"expiry": map[string]interface{}{
			"start_time": time.Now().UTC().Format(time.RFC3339),
			"unit":       "minutes",
			"duration":   int(req.ExpiresIn.Minutes()),
		},
	}
	if req.ExpiresIn <= 0 {
		payload["expiry"] = map[string]interface{}{
			"start_time": time.Now().UTC().Format(time.RFC3339),
			"unit":       "hours",
			"duration":   24,
		}
	}
	if req.SuccessURL != "" || req.FailureURL != "" {
		payload["callbacks"] = map[string]string{
			"finish": req.SuccessURL,
			"error":  req.FailureURL,
		}
	}
	if req.CustomerName != "" {
		parts := strings.SplitN(req.CustomerName, " ", 2)
		cd := payload["customer_details"].(map[string]interface{})
		cd["first_name"] = parts[0]
		if len(parts) > 1 {
			cd["last_name"] = parts[1]
		}
	}

	switch req.PaymentMethod {
	case PaymentMethodCard:
		payload["payment_type"] = "credit_card"
		payload["credit_card"] = map[string]interface{}{"secure": true}
	case PaymentMethodVirtualAccount:
		payload["payment_type"] = "bank_transfer"
		if channel == "" {
			channel = "bca"
		}
		payload["bank_transfer"] = map[string]interface{}{"banks": []string{strings.ToUpper(channel)}}
	case PaymentMethodEWallet:
		payload["payment_type"] = "ewallet"
		if channel == "" {
			channel = "gopay"
		}
		payload["ewallet"] = map[string]interface{}{"provider": channel}
	case PaymentMethodQRIS:
		payload["payment_type"] = "qris"
		payload["qris"] = map[string]interface{}{}
	default:
		return nil, fmt.Errorf("simplepay: midtrans unsupported payment method %q", req.PaymentMethod)
	}
	return payload, nil
}

func (p *midtransProvider) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	if req.Currency == CurrencyUSD {
		return nil, fmt.Errorf("simplepay: midtrans only supports IDR; use the stripe provider for USD/card charges")
	}
	payload, err := p.snapPayload(req)
	if err != nil {
		return nil, err
	}
	var out struct {
		Token       string `json:"token"`
		RedirectURL string `json:"redirect_url"`
	}
	if err := doJSON(ctx, p.client, http.MethodPost, p.baseURL+"/snap/v1/transactions", payload, &out, &map[string]interface{}{}, p.basicAuth); err != nil {
		return nil, err
	}
	return &ChargeResponse{
		Status:      "pending",
		Provider:    p.Name(),
		ProviderRef: req.ReferenceID, // Midtrans order_id is the lookup key
		PaymentURL:  out.RedirectURL,
	}, nil
}

func (p *midtransProvider) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	var out struct {
		TransactionStatus string  `json:"transaction_status"`
		StatusCode        string  `json:"status_code"`
		GrossAmount       string  `json:"gross_amount"`
		TransactionTime   string  `json:"transaction_time"`
		PaymentType       string  `json:"payment_type"`
	}
	if err := doJSON(ctx, p.client, http.MethodGet, p.baseURL+"/v2/"+providerRef+"/status", nil, &out, &map[string]interface{}{}, p.basicAuth); err != nil {
		return nil, err
	}
	return p.mapStatus(providerRef, out.TransactionStatus, out.StatusCode, out.GrossAmount, out.TransactionTime), nil
}

// mapStatus normalizes Midtrans transaction_status/status_code.
func (p *midtransProvider) mapStatus(providerRef, txnStatus, statusCode, grossAmount, txnTime string) *PaymentStatus {
	status := "pending"
	switch txnStatus {
	case "capture", "settlement", "success":
		status = "success"
	case "deny", "cancel", "failure":
		status = "failed"
	case "expire":
		status = "expired"
	default: // pending, challenge
		status = "pending"
	}
	amount, _ := strconv.ParseInt(strings.TrimSpace(grossAmount), 10, 64)
	var paidAt *time.Time
	if t := parseProviderTime(txnTime); t != nil {
		paidAt = t
	}
	return &PaymentStatus{
		ProviderRef: providerRef,
		Status:      status,
		Amount:      amount,
		Currency:    CurrencyIDR,
		PaidAt:      paidAt,
	}
}

func (p *midtransProvider) Refund(ctx context.Context, req *RefundRequest) (*RefundResponse, error) {
	body := map[string]interface{}{
		"refund_key": "refund-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		"amount":     req.Amount,
		"reason":     req.Reason,
	}
	var out struct {
		StatusCode    string `json:"status_code"`
		StatusMessage string `json:"status_message"`
		RefundID      string `json:"refund_id"`
	}
	if err := doJSON(ctx, p.client, http.MethodPost, p.baseURL+"/v2/"+req.ProviderRef+"/refund", body, &out, &map[string]interface{}{}, p.basicAuth); err != nil {
		return nil, err
	}
	status := "pending"
	if out.StatusCode == "200" || out.StatusCode == "201" {
		status = "success"
	}
	return &RefundResponse{RefundID: out.RefundID, Status: status}, nil
}

func (p *midtransProvider) CancelPayment(ctx context.Context, providerRef string) (*CancelResponse, error) {
	var out struct {
		StatusCode    string `json:"status_code"`
		StatusMessage string `json:"status_message"`
	}
	if err := doJSON(ctx, p.client, http.MethodPost, p.baseURL+"/v2/"+providerRef+"/cancel", nil, &out, &map[string]interface{}{}, p.basicAuth); err != nil {
		return nil, err
	}
	status := "canceled"
	if out.StatusCode == "407" { // already expired
		status = "expired"
	}
	return &CancelResponse{Status: status}, nil
}

func (p *midtransProvider) CreateCustomer(context.Context, *CustomerRequest) (*CustomerResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: midtrans has no standalone customer API", ErrNotSupported)
}

func (p *midtransProvider) CreatePaymentLink(context.Context, *ChargeRequest) (*ChargeResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: midtrans has no standalone payment-link API", ErrNotSupported)
}

// VerifyWebhook validates X-Midtrans-Signature = SHA512(order_id + status_code
// + gross_amount + ServerKey) and normalizes the event.
func (p *midtransProvider) VerifyWebhook(body []byte, signature string) (*WebhookEvent, error) {
	var payload map[string]interface{}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("simplepay: midtrans webhook: %w", err)
	}
	orderID, _ := payload["order_id"].(string)
	statusCode, _ := payload["status_code"].(string)
	grossAmount, _ := payload["gross_amount"].(string)
	expected := sha512.Sum512([]byte(orderID + statusCode + grossAmount + p.cfg.APIKey))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(expected[:])), []byte(signature)) != 1 {
		return nil, fmt.Errorf("simplepay: midtrans webhook signature mismatch")
	}

	txnStatus, _ := payload["transaction_status"].(string)
	eventType := "payment.pending"
	switch txnStatus {
	case "capture":
		eventType = "payment.capture"
	case "settlement":
		eventType = "payment.settlement"
	case "success":
		eventType = "payment.success"
	case "deny", "cancel", "failure":
		eventType = "payment.failed"
	case "expire":
		eventType = "payment.expired"
	}
	if eventType == "payment.pending" && statusCode == "200" {
		eventType = "payment.success"
	}
	return &WebhookEvent{
		Type: eventType,
		ID:   orderID, // engine matches stored provider_ref (order_id) via this
		Data: payload,
		Raw:  body,
	}, nil
}

// parseProviderTime accepts RFC3339 or Midtrans "2006-01-02 15:04:05".
func parseProviderTime(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05Z07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return &t
		}
	}
	return nil
}
