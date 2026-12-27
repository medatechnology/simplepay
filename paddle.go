package simplepay

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// paddleProvider implements Provider over Paddle Billing (Transactions and
// Adjustments). Config mapping: APIKey = Paddle API key, WebhookSecret = the
// notification destination's secret key. Options: "tax_category" (mandatory to
// charge, never defaulted), "checkout_url" (approved checkout domain URL) and
// "webhook_tolerance" (Go duration or whole seconds; default 5s, Paddle's
// documented default).
//
// Amounts are cents (Paddle sends strings in the lowest denomination); only USD
// is supported and IDR is rejected. Live behavior is NOT_VERIFIED: tested
// against canned responses only. See docs/paddle.md.
func init() {
	Register("paddle", newPaddle)
}

const (
	paddleBaseLive          = "https://api.paddle.com"
	paddleBaseSandbox       = "https://sandbox-api.paddle.com"
	paddleDefaultTolerance  = 5 * time.Second
	paddleMaxPriceDescLen   = 500
	paddleMaxProductNameLen = 200
)

var paddleTaxCategories = []string{
	"digital-goods", "ebooks", "implementation-services", "professional-services",
	"saas", "software-programming-services", "standard", "training-services", "website-hosting",
}

type paddleProvider struct {
	cfg         ProviderConfig
	baseURL     string
	client      *http.Client
	taxCategory string
	checkoutURL string
	tolerance   time.Duration
	now         func() time.Time
}

func newPaddle(cfg ProviderConfig, httpClient *http.Client) (Provider, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("simplepay: paddle requires APIKey")
	}
	base := cfg.BaseURL
	if base == "" {
		base = paddleBaseLive
		if cfg.Sandbox {
			base = paddleBaseSandbox
		}
	}
	cat := strings.ToLower(strings.TrimSpace(cfg.Options["tax_category"]))
	if cat != "" {
		found := false
		for _, c := range paddleTaxCategories {
			found = found || c == cat
		}
		if !found {
			return nil, fmt.Errorf("simplepay: paddle option tax_category must be one of: %s", strings.Join(paddleTaxCategories, ", "))
		}
	}
	tol := paddleDefaultTolerance
	if v := strings.TrimSpace(cfg.Options["webhook_tolerance"]); v != "" {
		if secs, err := strconv.ParseInt(v, 10, 64); err == nil && secs >= 0 {
			tol = time.Duration(secs) * time.Second
		} else if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			tol = d
		} else {
			return nil, fmt.Errorf("simplepay: paddle option webhook_tolerance %q is not a duration", v)
		}
	}
	return &paddleProvider{
		cfg: cfg, baseURL: base, client: httpClient, taxCategory: cat,
		checkoutURL: strings.TrimSpace(cfg.Options["checkout_url"]), tolerance: tol, now: time.Now,
	}, nil
}

func (p *paddleProvider) Name() string { return "paddle" }

func (p *paddleProvider) paddleAuth(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
}

func (p *paddleProvider) paddleCall(ctx context.Context, method, path string, body, out interface{}) error {
	return doJSON(ctx, p.client, method, p.baseURL+path, body, out, &map[string]interface{}{}, p.paddleAuth)
}

func paddleTxnPath(id string) string { return "/transactions/" + url.PathEscape(id) }

type paddleTxn struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	CurrencyCode string `json:"currency_code"`
	Checkout     *struct {
		URL string `json:"url"`
	} `json:"checkout"`
	Details struct {
		Totals struct {
			Total json.RawMessage `json:"total"`
		} `json:"totals"`
		LineItems []struct {
			ID string `json:"id"`
		} `json:"line_items"`
	} `json:"details"`
	Payments []struct {
		Status     string `json:"status"`
		CapturedAt string `json:"captured_at"`
	} `json:"payments"`
}

func (p *paddleProvider) paddleGetTxn(ctx context.Context, id string) (*paddleTxn, error) {
	var out struct {
		Data paddleTxn `json:"data"`
	}
	if err := p.paddleCall(ctx, http.MethodGet, paddleTxnPath(id), nil, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

func paddleRequireUSD(cur Currency) error {
	if cur != CurrencyUSD {
		return fmt.Errorf("simplepay: paddle does not support %s (use USD, or route to another provider)", cur)
	}
	return nil
}

// paddleWhole parses a JSON number or string holding a whole amount.
func paddleWhole(raw json.RawMessage) (int64, bool) {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if s == "" || s == "null" {
		return 0, false
	}
	intPart, frac, _ := strings.Cut(s, ".")
	if strings.Trim(frac, "0") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(intPart, 10, 64)
	return n, err == nil
}

func paddleState(status string) string {
	switch status {
	case "paid", "completed":
		return "success"
	case "past_due":
		return "failed"
	case "canceled":
		return "expired"
	default: // draft, ready, billed
		return "pending"
	}
}

func paddleAmount(t *paddleTxn) (int64, Currency) {
	cur := Currency(strings.ToUpper(t.CurrencyCode))
	if cur != CurrencyUSD {
		return 0, ""
	}
	n, ok := paddleWhole(t.Details.Totals.Total)
	if !ok {
		return 0, ""
	}
	return n, cur
}

func paddleTruncate(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > max {
		r = r[:max]
	}
	return string(r)
}

func (p *paddleProvider) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	if req.Amount <= 0 {
		return nil, fmt.Errorf("simplepay: paddle: amount must be positive")
	}
	if req.ReferenceID == "" {
		return nil, fmt.Errorf("simplepay: paddle: ReferenceID is required")
	}
	if err := paddleRequireUSD(req.Currency); err != nil {
		return nil, err
	}
	if p.taxCategory == "" {
		return nil, fmt.Errorf("simplepay: paddle requires option tax_category for charges")
	}
	label := req.Description
	if strings.TrimSpace(label) == "" {
		label = "Charge " + req.ReferenceID
	}
	custom := map[string]string{}
	for k, v := range req.Metadata {
		custom[k] = v
	}
	custom["reference_id"] = req.ReferenceID
	body := map[string]interface{}{
		"items": []interface{}{map[string]interface{}{
			"quantity": 1,
			"price": map[string]interface{}{
				"description":   paddleTruncate(label, paddleMaxPriceDescLen),
				"billing_cycle": nil,
				"unit_price":    map[string]string{"amount": strconv.FormatInt(req.Amount, 10), "currency_code": string(req.Currency)},
				"product":       map[string]string{"name": paddleTruncate(label, paddleMaxProductNameLen), "tax_category": p.taxCategory},
			},
		}},
		"currency_code":   string(req.Currency),
		"collection_mode": "automatic",
		"custom_data":     custom,
	}
	if p.checkoutURL != "" {
		body["checkout"] = map[string]string{"url": p.checkoutURL}
	}
	var out struct {
		Data paddleTxn `json:"data"`
	}
	if err := p.paddleCall(ctx, http.MethodPost, "/transactions", body, &out); err != nil {
		return nil, err
	}
	resp := &ChargeResponse{Status: paddleState(out.Data.Status), Provider: p.Name(), ProviderRef: out.Data.ID}
	if out.Data.Checkout != nil {
		resp.PaymentURL = out.Data.Checkout.URL
	}
	return resp, nil
}

func (p *paddleProvider) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	t, err := p.paddleGetTxn(ctx, providerRef)
	if err != nil {
		return nil, err
	}
	ps := &PaymentStatus{ProviderRef: t.ID, Status: paddleState(t.Status)}
	if ps.ProviderRef == "" {
		ps.ProviderRef = providerRef
	}
	ps.Amount, ps.Currency = paddleAmount(t)
	if ps.Status == "success" {
		for _, pay := range t.Payments {
			if pay.Status != "captured" {
				continue
			}
			if at, err := time.Parse(time.RFC3339, pay.CapturedAt); err == nil {
				ps.PaidAt = &at
				break
			}
		}
	}
	return ps, nil
}

// Refund creates a refund adjustment. A non-empty Reason is mandatory (Paddle
// requires one). Amount 0 = full refund; a partial refund works only for
// single-line-item transactions (otherwise ErrNotSupported).
func (p *paddleProvider) Refund(ctx context.Context, req *RefundRequest) (*RefundResponse, error) {
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return nil, fmt.Errorf("simplepay: paddle refunds require a non-empty reason")
	}
	body := map[string]interface{}{"action": "refund", "transaction_id": req.ProviderRef, "reason": reason}
	if req.Amount <= 0 {
		body["type"] = "full"
	} else {
		cur := req.Currency
		if cur == "" {
			cur = CurrencyUSD
		}
		if err := paddleRequireUSD(cur); err != nil {
			return nil, err
		}
		t, err := p.paddleGetTxn(ctx, req.ProviderRef)
		if err != nil {
			return nil, err
		}
		if len(t.Details.LineItems) != 1 || t.Details.LineItems[0].ID == "" {
			return nil, fmt.Errorf("simplepay: %w: paddle partial refunds are implemented for single-line-item transactions only", ErrNotSupported)
		}
		body["type"] = "partial"
		body["items"] = []interface{}{map[string]string{
			"item_id": t.Details.LineItems[0].ID, "type": "partial", "amount": strconv.FormatInt(req.Amount, 10),
		}}
	}
	var out struct {
		Data struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := p.paddleCall(ctx, http.MethodPost, "/adjustments", body, &out); err != nil {
		return nil, err
	}
	status := "pending"
	switch out.Data.Status {
	case "approved":
		status = "success"
	case "rejected", "reversed":
		status = "failed"
	}
	return &RefundResponse{RefundID: out.Data.ID, Status: status}, nil
}

func (p *paddleProvider) CancelPayment(ctx context.Context, providerRef string) (*CancelResponse, error) {
	if err := p.paddleCall(ctx, http.MethodPatch, paddleTxnPath(providerRef), map[string]string{"status": "canceled"}, nil); err != nil {
		return nil, err
	}
	return &CancelResponse{Status: "canceled"}, nil
}

func (p *paddleProvider) CreateCustomer(ctx context.Context, req *CustomerRequest) (*CustomerResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: paddle customers are collected in checkout", ErrNotSupported)
}

func (p *paddleProvider) CreatePaymentLink(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: paddle has no payment-link API here (use Charge)", ErrNotSupported)
}

// VerifyWebhook verifies the Paddle-Signature header value
// "ts=<unix>;h1=<hex>[;h1=<hex>]" where h1 = HMAC-SHA256(secret, "{ts}:{body}").
// Any h1 may match; every candidate is compared in constant time. The timestamp
// must be within the tolerance (default 5s). No secret fails closed.
func (p *paddleProvider) VerifyWebhook(body []byte, signature string) (*WebhookEvent, error) {
	secret := p.cfg.WebhookSecret
	if secret == "" {
		return nil, fmt.Errorf("simplepay: paddle: WebhookSecret required for webhook verification")
	}
	var ts int64
	haveTS := false
	var h1s []string
	for _, part := range strings.Split(signature, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "ts":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				ts, haveTS = n, true
			} else {
				haveTS = false
			}
		case "h1":
			h1s = append(h1s, v)
		}
	}
	if !haveTS || len(h1s) == 0 {
		return nil, fmt.Errorf("simplepay: paddle webhook: malformed Paddle-Signature header")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ts, 10) + ":"))
	mac.Write(body)
	expected := []byte(hex.EncodeToString(mac.Sum(nil)))
	ok := 0
	for _, h := range h1s { // no early exit
		ok |= subtle.ConstantTimeCompare(expected, []byte(h))
	}
	if ok != 1 {
		return nil, fmt.Errorf("simplepay: paddle webhook signature mismatch")
	}
	skew := p.now().Sub(time.Unix(ts, 0))
	if skew < 0 {
		skew = -skew
	}
	if skew > p.tolerance {
		return nil, fmt.Errorf("simplepay: paddle webhook: timestamp outside the allowed tolerance")
	}
	return paddleParseEvent(body)
}

// VerifyWebhookHeaders reads the Paddle-Signature header (case-insensitive).
func (p *paddleProvider) VerifyWebhookHeaders(headers map[string]string, body []byte) (*WebhookEvent, error) {
	sig := ""
	for k, v := range headers {
		if strings.EqualFold(k, "Paddle-Signature") {
			sig = v
		}
	}
	return p.VerifyWebhook(body, sig)
}

func paddleParseEvent(body []byte) (*WebhookEvent, error) {
	var payload struct {
		EventID   string                 `json:"event_id"`
		EventType string                 `json:"event_type"`
		Data      map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("simplepay: paddle webhook: %w", err)
	}
	str := func(m map[string]interface{}, k string) string { s, _ := m[k].(string); return s }
	if payload.Data == nil {
		payload.Data = map[string]interface{}{}
	}
	data := payload.Data
	meta := map[string]interface{}{"subtype": payload.EventType, "event_id": payload.EventID}
	var eventType, id string
	var total interface{}
	if strings.HasPrefix(payload.EventType, "adjustment.") {
		eventType = "payment.pending"
		if str(data, "action") == "refund" && str(data, "status") == "approved" {
			eventType = "payment.refunded"
		}
		id = str(data, "transaction_id")
		if t, ok := data["totals"].(map[string]interface{}); ok {
			total = t["total"]
		}
	} else {
		switch payload.EventType {
		case "transaction.completed", "transaction.paid":
			eventType = "payment.success"
		case "transaction.payment_failed", "transaction.past_due":
			eventType = "payment.failed"
		case "transaction.canceled":
			eventType = "payment.expired"
		default:
			eventType = "payment.pending"
		}
		id = str(data, "id")
		if d, ok := data["details"].(map[string]interface{}); ok {
			if t, ok := d["totals"].(map[string]interface{}); ok {
				total = t["total"]
			}
		}
	}
	if total != nil && strings.EqualFold(str(data, "currency_code"), string(CurrencyUSD)) {
		raw, _ := json.Marshal(total)
		if n, ok := paddleWhole(raw); ok {
			meta["amount"], meta["currency"] = n, string(CurrencyUSD)
		}
	}
	data["simplepay"] = meta
	return &WebhookEvent{Type: eventType, ID: id, Data: data, Raw: body}, nil
}
