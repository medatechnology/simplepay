package simplepay

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// polarProvider implements Provider over Polar Checkouts, Orders and Refunds.
// Config mapping: APIKey = organization access token, WebhookSecret = the
// endpoint's whsec_... secret. Options: "product_id" (default Polar product for
// charges; a request may override it with Metadata["polar_product_id"]) and
// "webhook_tolerance" (Go duration or whole seconds; default 300s).
//
// Polar checkouts are product based: for a fixed-price product the product price
// is charged, not ChargeRequest.Amount, so always compare the webhook amount.
// Only USD is supported (IDR rejected: minor-unit convention unverified).
// Live behavior is NOT_VERIFIED: tested against canned responses only.
// See docs/polar.md.
func init() {
	Register("polar", newPolar)
}

const (
	polarBaseLive         = "https://api.polar.sh"
	polarBaseSandbox      = "https://sandbox-api.polar.sh"
	polarDefaultTolerance = 300 * time.Second
	polarProductMetaKey   = "polar_product_id"
	polarMaxMetaKey       = 40
	polarMaxMetaValue     = 500
	polarMaxMetaPairs     = 50
	polarSecretPrefix     = "whsec_"
)

var polarRefundReasons = []string{"duplicate", "fraudulent", "customer_request", "service_disruption", "satisfaction_guarantee", "other"}

type polarProvider struct {
	cfg       ProviderConfig
	baseURL   string
	client    *http.Client
	productID string
	tolerance time.Duration
	now       func() time.Time
}

func newPolar(cfg ProviderConfig, httpClient *http.Client) (Provider, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("simplepay: polar requires APIKey (access token)")
	}
	base := cfg.BaseURL
	if base == "" {
		base = polarBaseLive
		if cfg.Sandbox {
			base = polarBaseSandbox
		}
	}
	tol := polarDefaultTolerance
	if v := strings.TrimSpace(cfg.Options["webhook_tolerance"]); v != "" {
		if secs, err := strconv.ParseInt(v, 10, 64); err == nil && secs >= 0 {
			tol = time.Duration(secs) * time.Second
		} else if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			tol = d
		} else {
			return nil, fmt.Errorf("simplepay: polar option webhook_tolerance %q is not a duration", v)
		}
	}
	return &polarProvider{cfg: cfg, baseURL: base, client: httpClient, productID: strings.TrimSpace(cfg.Options["product_id"]), tolerance: tol, now: time.Now}, nil
}

func (p *polarProvider) Name() string { return "polar" }

func (p *polarProvider) polarAuth(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
}

func (p *polarProvider) polarCall(ctx context.Context, method, path string, body, out interface{}) error {
	return doJSON(ctx, p.client, method, p.baseURL+path, body, out, &map[string]interface{}{}, p.polarAuth)
}

func polarRequireUSD(cur Currency) error {
	if cur != CurrencyUSD {
		return fmt.Errorf("simplepay: polar does not support %s here (minor-unit convention unverified; use USD)", cur)
	}
	return nil
}

func polarWhole(raw json.RawMessage) (int64, bool) {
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

func polarCheckoutState(status string) string {
	switch status {
	case "succeeded":
		return "success"
	case "expired":
		return "expired"
	case "failed":
		return "failed"
	default: // open, confirmed
		return "pending"
	}
}

func polarMetadata(req *ChargeRequest) (map[string]string, error) {
	m := map[string]string{"reference_id": req.ReferenceID}
	for k, v := range req.Metadata {
		if k == polarProductMetaKey || v == "" {
			continue
		}
		if k == "" || len([]rune(k)) > polarMaxMetaKey || len([]rune(v)) > polarMaxMetaValue {
			return nil, fmt.Errorf("simplepay: polar metadata keys must be 1-%d chars and values 1-%d chars", polarMaxMetaKey, polarMaxMetaValue)
		}
		m[k] = v
	}
	if len(m) > polarMaxMetaPairs {
		return nil, fmt.Errorf("simplepay: polar allows at most %d metadata pairs", polarMaxMetaPairs)
	}
	return m, nil
}

func (p *polarProvider) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	if req.Amount <= 0 {
		return nil, fmt.Errorf("simplepay: polar: amount must be positive")
	}
	if req.ReferenceID == "" {
		return nil, fmt.Errorf("simplepay: polar: ReferenceID is required")
	}
	if err := polarRequireUSD(req.Currency); err != nil {
		return nil, err
	}
	product := strings.TrimSpace(req.Metadata[polarProductMetaKey])
	if product == "" {
		product = p.productID
	}
	if product == "" {
		return nil, fmt.Errorf("simplepay: polar needs a product: set option product_id or request metadata polar_product_id")
	}
	meta, err := polarMetadata(req)
	if err != nil {
		return nil, err
	}
	body := map[string]interface{}{
		"products": []string{product},
		"amount":   req.Amount,
		"currency": strings.ToLower(string(req.Currency)),
		"metadata": meta,
	}
	for key, v := range map[string]string{
		"success_url": req.SuccessURL, "return_url": req.FailureURL,
		"customer_email": req.CustomerEmail, "customer_name": req.CustomerName,
	} {
		if v != "" {
			body[key] = v
		}
	}
	var out struct {
		ID        string `json:"id"`
		URL       string `json:"url"`
		Status    string `json:"status"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := p.polarCall(ctx, http.MethodPost, "/v1/checkouts/", body, &out); err != nil {
		return nil, err
	}
	resp := &ChargeResponse{Status: polarCheckoutState(out.Status), Provider: p.Name(), ProviderRef: out.ID, PaymentURL: out.URL}
	if t, err := time.Parse(time.RFC3339, out.ExpiresAt); err == nil {
		resp.ExpiresAt = &t
	}
	return resp, nil
}

func (p *polarProvider) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	var out struct {
		ID          string          `json:"id"`
		Status      string          `json:"status"`
		Currency    string          `json:"currency"`
		TotalAmount json.RawMessage `json:"total_amount"`
	}
	if err := p.polarCall(ctx, http.MethodGet, "/v1/checkouts/"+url.PathEscape(providerRef), nil, &out); err != nil {
		return nil, err
	}
	ps := &PaymentStatus{ProviderRef: out.ID, Status: polarCheckoutState(out.Status)}
	if ps.ProviderRef == "" {
		ps.ProviderRef = providerRef
	}
	if cur := Currency(strings.ToUpper(out.Currency)); cur == CurrencyUSD {
		if n, ok := polarWhole(out.TotalAmount); ok {
			ps.Amount, ps.Currency = n, cur
		}
	}
	// A checkout has no payment timestamp; PaidAt stays nil.
	return ps, nil
}

// Refund: ProviderRef is the checkout id returned by Charge; the order is looked
// up via GET /v1/orders/?checkout_id=. Amount 0 refunds the order's
// refundable_amount.
func (p *polarProvider) Refund(ctx context.Context, req *RefundRequest) (*RefundResponse, error) {
	var orders struct {
		Items []struct {
			ID               string          `json:"id"`
			RefundableAmount json.RawMessage `json:"refundable_amount"`
		} `json:"items"`
	}
	path := "/v1/orders/?checkout_id=" + url.QueryEscape(req.ProviderRef) + "&limit=1"
	if err := p.polarCall(ctx, http.MethodGet, path, nil, &orders); err != nil {
		return nil, err
	}
	if len(orders.Items) == 0 {
		return nil, fmt.Errorf("simplepay: polar: no order exists for this checkout (not paid yet?)")
	}
	order := orders.Items[0]
	units := req.Amount
	if units > 0 {
		cur := req.Currency
		if cur == "" {
			cur = CurrencyUSD
		}
		if err := polarRequireUSD(cur); err != nil {
			return nil, err
		}
	} else {
		n, ok := polarWhole(order.RefundableAmount)
		if !ok {
			return nil, fmt.Errorf("simplepay: polar: order reports no refundable_amount")
		}
		units = n
	}
	reason := strings.TrimSpace(req.Reason)
	body := map[string]interface{}{"order_id": order.ID, "amount": units}
	known := false
	for _, r := range polarRefundReasons {
		known = known || r == reason
	}
	if known {
		body["reason"] = reason
	} else {
		body["reason"] = "other"
		if reason != "" {
			body["comment"] = reason
		}
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := p.polarCall(ctx, http.MethodPost, "/v1/refunds/", body, &out); err != nil {
		return nil, err
	}
	status := "pending"
	switch out.Status {
	case "succeeded":
		status = "success"
	case "failed", "canceled":
		status = "failed"
	}
	return &RefundResponse{RefundID: out.ID, Status: status}, nil
}

func (p *polarProvider) CancelPayment(ctx context.Context, providerRef string) (*CancelResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: polar has no API to cancel an open checkout", ErrNotSupported)
}

func (p *polarProvider) CreateCustomer(ctx context.Context, req *CustomerRequest) (*CustomerResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: polar customers are created by checkout", ErrNotSupported)
}

func (p *polarProvider) CreatePaymentLink(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: polar has no payment-link API here (use Charge)", ErrNotSupported)
}

// VerifyWebhook is not supported: the Standard Webhooks signature spans the
// webhook-id, webhook-timestamp and webhook-signature headers.
func (p *polarProvider) VerifyWebhook(body []byte, signature string) (*WebhookEvent, error) {
	return nil, fmt.Errorf("simplepay: %w: polar signatures span three headers: use VerifyWebhookHeaders", ErrNotSupported)
}

// polarSigningKeys returns the candidate HMAC keys for a whsec_ secret: the
// base64-decoded remainder (Standard Webhooks) and the raw secret bytes (older
// endpoints). Polar documents both.
func polarSigningKeys(secret string) [][]byte {
	var keys [][]byte
	if rest, ok := strings.CutPrefix(secret, polarSecretPrefix); ok {
		if dec, err := base64.StdEncoding.DecodeString(rest); err == nil && len(dec) > 0 {
			keys = append(keys, dec)
		}
	}
	return append(keys, []byte(secret))
}

// VerifyWebhookHeaders verifies Standard Webhooks headers webhook-id,
// webhook-timestamp and webhook-signature ("v1,<b64>" list). Every candidate
// signature is compared against every candidate key in constant time without
// early exit, then the timestamp tolerance (default 300s) applies. No secret
// fails closed.
func (p *polarProvider) VerifyWebhookHeaders(headers map[string]string, body []byte) (*WebhookEvent, error) {
	secret := p.cfg.WebhookSecret
	if secret == "" {
		return nil, fmt.Errorf("simplepay: polar: WebhookSecret required for webhook verification")
	}
	get := func(name string) (string, error) {
		for k, v := range headers {
			if strings.EqualFold(k, name) && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v), nil
			}
		}
		return "", fmt.Errorf("simplepay: polar webhook: missing %s", name)
	}
	id, err := get("webhook-id")
	if err != nil {
		return nil, err
	}
	tsRaw, err := get("webhook-timestamp")
	if err != nil {
		return nil, err
	}
	sigHeader, err := get("webhook-signature")
	if err != nil {
		return nil, err
	}
	ts, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("simplepay: polar webhook: malformed webhook-timestamp")
	}
	signed := []byte(id + "." + tsRaw + ".")
	signed = append(signed, body...)
	var expected [][]byte
	for _, key := range polarSigningKeys(secret) {
		mac := hmac.New(sha256.New, key)
		mac.Write(signed)
		expected = append(expected, []byte(base64.StdEncoding.EncodeToString(mac.Sum(nil))))
	}
	ok := 0
	for _, part := range strings.Fields(sigHeader) {
		cand, found := strings.CutPrefix(part, "v1,")
		if !found {
			continue
		}
		for _, exp := range expected {
			ok |= subtle.ConstantTimeCompare(exp, []byte(cand))
		}
	}
	if ok != 1 {
		return nil, fmt.Errorf("simplepay: polar webhook signature mismatch")
	}
	skew := p.now().Sub(time.Unix(ts, 0))
	if skew < 0 {
		skew = -skew
	}
	if skew > p.tolerance {
		return nil, fmt.Errorf("simplepay: polar webhook: timestamp outside the allowed tolerance")
	}
	return polarParseEvent(id, body)
}

func polarParseEvent(webhookID string, body []byte) (*WebhookEvent, error) {
	var payload struct {
		Type string                 `json:"type"`
		Data map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("simplepay: polar webhook: %w", err)
	}
	if payload.Data == nil {
		payload.Data = map[string]interface{}{}
	}
	data := payload.Data
	str := func(k string) string { s, _ := data[k].(string); return s }
	kind, status := payload.Type, str("status")
	eventType := "payment.pending"
	switch {
	case kind == "order.paid":
		eventType = "payment.success"
	case kind == "order.refunded":
		eventType = "payment.refunded"
	case (kind == "refund.created" || kind == "refund.updated") && status == "succeeded":
		eventType = "payment.refunded"
	case kind == "checkout.expired":
		eventType = "payment.expired"
	case kind == "checkout.created" || kind == "checkout.updated":
		switch polarCheckoutState(status) {
		case "expired":
			eventType = "payment.expired"
		case "failed":
			eventType = "payment.failed"
		}
	}
	id := str("id")
	switch {
	case strings.HasPrefix(kind, "order.") && str("checkout_id") != "":
		id = str("checkout_id")
	case strings.HasPrefix(kind, "refund."):
		id = str("order_id")
	}
	amountKey := "total_amount"
	if strings.HasPrefix(kind, "refund.") {
		amountKey = "amount"
	}
	meta := map[string]interface{}{"subtype": kind, "event_id": webhookID}
	if cur := Currency(strings.ToUpper(str("currency"))); cur == CurrencyUSD {
		if raw, err := json.Marshal(data[amountKey]); err == nil {
			if n, ok := polarWhole(raw); ok {
				meta["amount"], meta["currency"] = n, string(cur)
			}
		}
	}
	data["simplepay"] = meta
	return &WebhookEvent{Type: eventType, ID: id, Data: data, Raw: body}, nil
}
