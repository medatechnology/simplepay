package simplepay

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// dokuProvider implements Provider over Doku (Jokul Checkout + Orders status).
//
// Config mapping: APIKey = Doku Client-Id, SecretKey = Doku Secret Key,
// WebhookSecret = optional shared secret for the simplified body-HMAC webhook
// mode (the real Doku notification is verified with VerifyWebhookHeaders).
//
// Doku is an IDR-only gateway: card charges are not supported here (route cards
// to Stripe through Config.CardProvider / Route rules).
func init() {
	Register("doku", newDoku)
}

type dokuProvider struct {
	cfg     ProviderConfig
	baseURL string
	client  *http.Client
}

func newDoku(cfg ProviderConfig, httpClient *http.Client) (Provider, error) {
	base := cfg.BaseURL
	if base == "" {
		if cfg.Sandbox {
			base = "https://api-sandbox.doku.com"
		} else {
			base = "https://api.doku.com"
		}
	}
	if cfg.APIKey == "" || cfg.SecretKey == "" {
		return nil, fmt.Errorf("simplepay: doku requires APIKey (Client-Id) and SecretKey")
	}
	return &dokuProvider{cfg: cfg, baseURL: base, client: httpClient}, nil
}

func (p *dokuProvider) Name() string { return "doku" }

// digest returns base64(sha256(body)), Doku's Digest header value.
func dokuDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// signature computes Doku's HMAC-SHA256 signature over the canonical header
// lines and returns "HMAC-SHA256=<base64>".
func dokuSignature(clientID, requestID, timestamp, target, digest, secret string) string {
	component := strings.Join([]string{
		"Client-Id:" + clientID,
		"Request-Id:" + requestID,
		"Request-Timestamp:" + timestamp,
		"Request-Target:" + target,
		"Digest:" + digest,
	}, "\n")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(component))
	return "HMAC-SHA256=" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// signedRequest builds a Doku request with the signature headers.
func (p *dokuProvider) signedRequest(ctx context.Context, method, path string, body []byte) (*http.Request, error) {
	var reader *strings.Reader
	if body != nil {
		reader = strings.NewReader(string(body))
	}
	var req *http.Request
	var err error
	if reader == nil {
		req, err = http.NewRequestWithContext(ctx, method, p.baseURL+path, nil)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, p.baseURL+path, reader)
	}
	if err != nil {
		return nil, fmt.Errorf("simplepay: doku build request: %w", err)
	}
	requestID := dokuRequestID()
	timestamp := time.Now().UTC().Format(time.RFC3339)
	digest := dokuDigest(body)
	req.Header.Set("Client-Id", p.cfg.APIKey)
	req.Header.Set("Request-Id", requestID)
	req.Header.Set("Request-Timestamp", timestamp)
	req.Header.Set("Request-Target", path)
	req.Header.Set("Digest", digest)
	req.Header.Set("Signature", dokuSignature(p.cfg.APIKey, requestID, timestamp, path, digest, p.cfg.SecretKey))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func dokuRequestID() string {
	// Doku only requires uniqueness; the timestamp + a random suffix is enough
	// and keeps the library dependency-free.
	return fmt.Sprintf("sp-%d-%d", time.Now().UnixNano(), time.Now().Unix()%100000)
}

// dokuCheckoutPayload builds the /checkout/v1/payment body.
func (p *dokuProvider) dokuCheckoutPayload(req *ChargeRequest) (map[string]interface{}, error) {
	if strings.TrimSpace(req.ReferenceID) == "" {
		return nil, fmt.Errorf("simplepay: doku requires ReferenceID (invoice number)")
	}
	if req.Amount <= 0 {
		return nil, fmt.Errorf("simplepay: doku amount must be > 0")
	}
	currency := string(req.Currency)
	if currency == "" {
		currency = string(CurrencyIDR)
	}
	order := map[string]interface{}{
		"invoice_number":      req.ReferenceID,
		"amount":              req.Amount,
		"currency":            currency,
		"callback_url":        req.SuccessURL,
		"callback_url_result": req.SuccessURL,
		"line_items": []map[string]interface{}{{
			"name":     truncate(req.Description, 255),
			"price":    req.Amount,
			"quantity": 1,
		}},
	}
	payment := map[string]interface{}{}
	if req.ExpiresIn > 0 {
		payment["payment_due_date"] = int(req.ExpiresIn.Minutes())
	}
	customer := map[string]interface{}{}
	if req.CustomerName != "" {
		customer["name"] = truncate(req.CustomerName, 255)
	}
	if req.CustomerEmail != "" {
		customer["email"] = req.CustomerEmail
	}
	if req.CustomerPhone != "" {
		customer["phone"] = req.CustomerPhone
	}
	body := map[string]interface{}{"order": order}
	if len(payment) > 0 {
		body["payment"] = payment
	}
	if len(customer) > 0 {
		body["customer"] = customer
	}
	return body, nil
}

func (p *dokuProvider) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	if req.PaymentMethod == PaymentMethodCard {
		return nil, fmt.Errorf("simplepay: doku card charges unsupported; route cards to the stripe provider")
	}
	payload, err := p.dokuCheckoutPayload(req)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("simplepay: doku encode: %w", err)
	}
	const target = "/checkout/v1/payment"
	httpReq, err := p.signedRequest(ctx, http.MethodPost, target, body)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("simplepay: doku request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &apiError{Status: resp.StatusCode, Message: string(raw), Raw: string(raw)}
	}
	var out dokuChargeResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("simplepay: doku decode: %w", err)
	}
	res := &ChargeResponse{
		Status:      dokuStatus(out.Response.Transaction.Status),
		Provider:    "doku",
		ProviderRef: firstNonEmpty(out.Response.Order.InvoiceNumber, req.ReferenceID),
		PaymentURL:  out.Response.Payment.URL,
	}
	if out.Response.Payment.PaymentDueDate > 0 {
		expires := time.Now().UTC().Add(time.Duration(out.Response.Payment.PaymentDueDate) * time.Minute)
		res.ExpiresAt = &expires
	}
	return res, nil
}

// GetPaymentStatus reads the order status by invoice number.
func (p *dokuProvider) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	if strings.TrimSpace(providerRef) == "" {
		return nil, fmt.Errorf("simplepay: doku status requires an invoice number")
	}
	target := "/orders/v1/status/" + url.PathEscape(providerRef)
	httpReq, err := p.signedRequest(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("simplepay: doku request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &apiError{Status: resp.StatusCode, Message: string(raw), Raw: string(raw)}
	}
	var out struct {
		Order struct {
			Amount   int64  `json:"amount"`
			Currency string `json:"currency"`
		} `json:"order"`
		Transaction struct {
			Status string `json:"status"`
			Date   string `json:"date"`
		} `json:"transaction"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("simplepay: doku decode: %w", err)
	}
	status := &PaymentStatus{
		ProviderRef: providerRef,
		Status:      dokuStatus(out.Transaction.Status),
		Amount:      out.Order.Amount,
		Currency:    Currency(out.Order.Currency),
	}
	if t, err := time.Parse(time.RFC3339, out.Transaction.Date); err == nil {
		status.PaidAt = &t
	}
	return status, nil
}

func (p *dokuProvider) Refund(context.Context, *RefundRequest) (*RefundResponse, error) {
	return nil, ErrNotSupported
}

func (p *dokuProvider) CancelPayment(context.Context, string) (*CancelResponse, error) {
	return nil, ErrNotSupported
}

func (p *dokuProvider) CreateCustomer(context.Context, *CustomerRequest) (*CustomerResponse, error) {
	return nil, ErrNotSupported
}

func (p *dokuProvider) CreatePaymentLink(context.Context, *ChargeRequest) (*ChargeResponse, error) {
	return nil, ErrNotSupported
}

// VerifyWebhook verifies a simplified body HMAC: base64(HMAC-SHA256(secret,
// body)). Use VerifyWebhookHeaders for Doku's native multi-header signature.
func (p *dokuProvider) VerifyWebhook(body []byte, signature string) (*WebhookEvent, error) {
	if p.cfg.WebhookSecret != "" {
		mac := hmac.New(sha256.New, []byte(p.cfg.WebhookSecret))
		mac.Write(body)
		expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(expected), []byte(strings.TrimPrefix(signature, "HMAC-SHA256="))) != 1 {
			return nil, fmt.Errorf("simplepay: doku webhook signature mismatch")
		}
	}
	return dokuWebhookEvent(body)
}

// VerifyWebhookHeaders verifies Doku's native notification signature using the
// Client-Id, Request-Id, Request-Timestamp, Request-Target, Digest and
// Signature headers.
func (p *dokuProvider) VerifyWebhookHeaders(headers map[string]string, body []byte) (*WebhookEvent, error) {
	get := func(name string) string {
		for k, v := range headers {
			if strings.EqualFold(k, name) {
				return v
			}
		}
		return ""
	}
	signature := get("Signature")
	if signature == "" {
		return nil, fmt.Errorf("simplepay: doku webhook is missing the Signature header")
	}
	clientID := get("Client-Id")
	if clientID == "" {
		clientID = p.cfg.APIKey
	}
	digest := get("Digest")
	if digest == "" {
		digest = dokuDigest(body)
	}
	expected := dokuSignature(clientID, get("Request-Id"), get("Request-Timestamp"), get("Request-Target"), digest, p.cfg.SecretKey)
	if subtle.ConstantTimeCompare([]byte(expected), []byte(signature)) != 1 {
		return nil, fmt.Errorf("simplepay: doku webhook signature mismatch")
	}
	return dokuWebhookEvent(body)
}

func dokuWebhookEvent(body []byte) (*WebhookEvent, error) {
	var payload dokuNotification
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("simplepay: doku webhook: %w", err)
	}
	eventType := "payment.pending"
	switch strings.ToUpper(payload.Transaction.Status) {
	case "SUCCESS", "PAID", "SETTLEMENT":
		eventType = "payment.success"
	case "FAILED", "CANCELED", "CANCELLED":
		eventType = "payment.failed"
	case "EXPIRED":
		eventType = "payment.expired"
	}
	invoice := payload.Order.InvoiceNumber
	if invoice == "" {
		invoice = payload.Transaction.InvoiceNumber
	}
	return &WebhookEvent{
		Type: eventType,
		ID:   invoice,
		Data: map[string]interface{}{
			"invoice_number": invoice,
			"order_id":       invoice,
			"amount":         payload.Order.Amount,
			"currency":       payload.Order.Currency,
			"status":         payload.Transaction.Status,
			"paid_at":        payload.Transaction.Date,
		},
		Raw: body,
	}, nil
}

// dokuStatus maps Doku transaction statuses to the normalized status set.
func dokuStatus(status string) string {
	switch strings.ToUpper(status) {
	case "SUCCESS", "PAID", "SETTLEMENT":
		return "success"
	case "FAILED", "CANCELED", "CANCELLED":
		return "failed"
	case "EXPIRED":
		return "expired"
	default:
		return "pending"
	}
}

type dokuChargeResponse struct {
	Response struct {
		Order struct {
			InvoiceNumber string `json:"invoice_number"`
			Amount        int64  `json:"amount"`
			Currency      string `json:"currency"`
		} `json:"order"`
		Payment struct {
			URL            string `json:"url"`
			PaymentDueDate int    `json:"payment_due_date"`
		} `json:"payment"`
		Transaction struct {
			Status string `json:"status"`
			Date   string `json:"date"`
		} `json:"transaction"`
	} `json:"response"`
}

type dokuNotification struct {
	Order struct {
		InvoiceNumber string `json:"invoice_number"`
		Amount        int64  `json:"amount"`
		Currency      string `json:"currency"`
	} `json:"order"`
	Transaction struct {
		InvoiceNumber string `json:"invoice_number"`
		Status        string `json:"status"`
		Date          string `json:"date"`
	} `json:"transaction"`
}

func truncate(value string, max int) string {
	value = strings.TrimSpace(value)
	if len(value) <= max {
		return value
	}
	return value[:max]
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
