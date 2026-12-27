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
	"strings"
	"time"
)

// stripeProvider implements Provider over the Stripe Checkout Sessions API.
// Config mapping: APIKey = Stripe secret key (sk_...), WebhookSecret =
// endpoint signing secret (whsec_...) used for webhook verification.
// Stripe's currency docs say every currency is two-decimal unless listed as a
// special case, and IDR is not listed (its maximum charge is 12 digits =
// 9,999,999,999.99 IDR). So our IDR amount (rupiah) is sent to Stripe as
// rupiah x 100 and divided by 100 when read back; USD is cents, unchanged.
// This is inferred from the docs and not yet confirmed on a live Stripe
// account (NOT_VERIFIED: run one sandbox IDR charge before production). The
// pre-2026-12 behavior (rupiah as-is) stays available with the provider
// option idr_zero_decimal=true.
func init() {
	Register("stripe", newStripe)
}

type stripeProvider struct {
	cfg     ProviderConfig
	baseURL string
	client  *http.Client
	// idrZeroDecimal is the legacy opt-in: send IDR as whole rupiah.
	idrZeroDecimal bool
}

const stripeIDRFactor = 100

// wireAmount converts our smallest-unit amount to Stripe's integer amount.
func (p *stripeProvider) wireAmount(amount int64, cur Currency) int64 {
	if cur == CurrencyIDR && !p.idrZeroDecimal {
		return amount * stripeIDRFactor
	}
	return amount
}

// localAmount converts a Stripe integer amount back to our smallest unit.
func (p *stripeProvider) localAmount(amount int64, cur Currency) int64 {
	if cur == CurrencyIDR && !p.idrZeroDecimal {
		return amount / stripeIDRFactor
	}
	return amount
}

func newStripe(cfg ProviderConfig, httpClient *http.Client) (Provider, error) {
	base := cfg.BaseURL
	if base == "" {
		base = "https://api.stripe.com"
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("simplepay: stripe requires APIKey (secret key)")
	}
	return &stripeProvider{cfg: cfg, baseURL: base, client: httpClient, idrZeroDecimal: cfg.Options["idr_zero_decimal"] == "true"}, nil
}

func (p *stripeProvider) Name() string { return "stripe" }

func (p *stripeProvider) bearerAuth(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
}

// lineItem builds the checkout line_items payload from a ChargeRequest.
func (p *stripeProvider) lineItem(req *ChargeRequest) []map[string]interface{} {
	return []map[string]interface{}{
		{
			"quantity": 1,
			"price_data": map[string]interface{}{
				"currency":    strings.ToLower(string(req.Currency)),
				"unit_amount": p.wireAmount(req.Amount, req.Currency),
				"product_data": map[string]interface{}{
					"name": req.Description,
				},
			},
		},
	}
}

func (p *stripeProvider) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	body := map[string]interface{}{
		"mode":                 "payment",
		"line_items":           p.lineItem(req),
		"payment_method_types": []string{"card"},
		"client_reference_id":  req.ReferenceID,
		"metadata":             req.Metadata,
	}
	if req.CustomerEmail != "" {
		body["customer_email"] = req.CustomerEmail
	}
	if req.ExpiresIn > 0 {
		body["expires_at"] = time.Now().Add(req.ExpiresIn).Unix()
	}
	// Stripe requires the success_url to contain {CHECKOUT_SESSION_ID}.
	if req.SuccessURL != "" {
		body["success_url"] = req.SuccessURL + placeholderSuffix(req.SuccessURL)
	}
	if req.FailureURL != "" {
		body["cancel_url"] = req.FailureURL
	}

	var out struct {
		ID            string `json:"id"`
		URL           string `json:"url"`
		Status        string `json:"status"`
		PaymentStatus string `json:"payment_status"`
		ExpiresAt     int64  `json:"expires_at"`
	}
	if err := doJSON(ctx, p.client, http.MethodPost, p.baseURL+"/v1/checkout/sessions", body, &out, &map[string]interface{}{}, p.bearerAuth); err != nil {
		return nil, err
	}
	var exp *time.Time
	if out.ExpiresAt > 0 {
		t := time.Unix(out.ExpiresAt, 0)
		exp = &t
	}
	return &ChargeResponse{
		Status:      stripeSessionStatus(out.Status, out.PaymentStatus),
		Provider:    p.Name(),
		ProviderRef: out.ID,
		PaymentURL:  out.URL,
		ExpiresAt:   exp,
	}, nil
}

func (p *stripeProvider) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	var out struct {
		ID            string `json:"id"`
		Status        string `json:"status"`
		PaymentStatus string `json:"payment_status"`
		AmountTotal   int64  `json:"amount_total"`
		Currency      string `json:"currency"`
		PaymentIntent string `json:"payment_intent"`
		Created       int64  `json:"created"`
	}
	if err := doJSON(ctx, p.client, http.MethodGet, p.baseURL+"/v1/checkout/sessions/"+url.PathEscape(providerRef), nil, &out, &map[string]interface{}{}, p.bearerAuth); err != nil {
		return nil, err
	}
	cur := Currency(strings.ToUpper(out.Currency))
	var paidAt *time.Time
	if out.PaymentStatus == "paid" && out.Created > 0 {
		t := time.Unix(out.Created, 0)
		paidAt = &t
	}
	return &PaymentStatus{
		ProviderRef: out.ID,
		Status:      stripeSessionStatus(out.Status, out.PaymentStatus),
		Amount:      p.localAmount(out.AmountTotal, cur),
		Currency:    cur,
		PaidAt:      paidAt,
	}, nil
}

func (p *stripeProvider) Refund(ctx context.Context, req *RefundRequest) (*RefundResponse, error) {
	// Resolve the payment_intent from the checkout session first.
	var sess struct {
		PaymentIntent string `json:"payment_intent"`
		Currency      string `json:"currency"`
	}
	if err := doJSON(ctx, p.client, http.MethodGet, p.baseURL+"/v1/checkout/sessions/"+url.PathEscape(req.ProviderRef), nil, &sess, &map[string]interface{}{}, p.bearerAuth); err != nil {
		return nil, err
	}
	if sess.PaymentIntent == "" {
		return nil, fmt.Errorf("simplepay: stripe: no payment_intent on session %q", req.ProviderRef)
	}
	form := url.Values{}
	form.Set("payment_intent", sess.PaymentIntent)
	form.Set("amount", fmt.Sprintf("%d", p.wireAmount(req.Amount, Currency(strings.ToUpper(sess.Currency)))))
	if req.Reason != "" {
		form.Set("reason", req.Reason)
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := p.doForm(ctx, http.MethodPost, "/v1/refunds", form, &out); err != nil {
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

func (p *stripeProvider) CancelPayment(ctx context.Context, providerRef string) (*CancelResponse, error) {
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := p.doForm(ctx, http.MethodPost, "/v1/checkout/sessions/"+url.PathEscape(providerRef)+"/expire", nil, &out); err != nil {
		return nil, err
	}
	status := "expired"
	if out.Status == "complete" {
		status = "canceled"
	}
	return &CancelResponse{Status: status}, nil
}

func (p *stripeProvider) CreateCustomer(ctx context.Context, req *CustomerRequest) (*CustomerResponse, error) {
	form := url.Values{}
	if req.Email != "" {
		form.Set("email", req.Email)
	}
	if req.Name != "" {
		form.Set("name", req.Name)
	}
	if req.Phone != "" {
		form.Set("phone", req.Phone)
	}
	if req.ReferenceID != "" {
		form.Set("metadata[reference_id]", req.ReferenceID)
	}
	for k, v := range req.Metadata {
		form.Set("metadata["+k+"]", v)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := p.doForm(ctx, http.MethodPost, "/v1/customers", form, &out); err != nil {
		return nil, err
	}
	return &CustomerResponse{CustomerID: out.ID}, nil
}

func (p *stripeProvider) CreatePaymentLink(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	body := map[string]interface{}{
		"line_items": p.lineItem(req),
		"metadata":   req.Metadata,
	}
	if req.SuccessURL != "" {
		body["after_completion"] = map[string]interface{}{
			"type": "redirect",
			"redirect": map[string]interface{}{
				"url": req.SuccessURL + placeholderSuffix(req.SuccessURL),
			},
		}
	}
	var out struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := doJSON(ctx, p.client, http.MethodPost, p.baseURL+"/v1/payment_links", body, &out, &map[string]interface{}{}, p.bearerAuth); err != nil {
		return nil, err
	}
	return &ChargeResponse{
		Status:      "pending",
		Provider:    p.Name(),
		ProviderRef: out.ID,
		PaymentURL:  out.URL,
	}, nil
}

// VerifyWebhook validates the Stripe-Signature header (t=...,v1=...) with the
// endpoint secret and normalizes the event type.
func (p *stripeProvider) VerifyWebhook(body []byte, signature string) (*WebhookEvent, error) {
	if p.cfg.WebhookSecret == "" {
		return nil, fmt.Errorf("simplepay: stripe: WebhookSecret required for webhook verification")
	}
	parts := map[string]string{}
	for _, kv := range strings.Split(signature, ",") {
		seg := strings.SplitN(kv, "=", 2)
		if len(seg) == 2 {
			parts[seg[0]] = seg[1]
		}
	}
	ts, ok1 := parts["t"]
	v1, ok2 := parts["v1"]
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("simplepay: stripe: malformed signature header")
	}
	mac := hmac.New(sha256.New, []byte(p.cfg.WebhookSecret))
	mac.Write([]byte(ts + "." + string(body)))
	expected := hex.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(expected), []byte(v1)) != 1 {
		return nil, fmt.Errorf("simplepay: stripe: webhook signature mismatch")
	}

	var payload struct {
		ID     string                 `json:"id"`
		Type   string                 `json:"type"`
		Object map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("simplepay: stripe webhook: %w", err)
	}
	obj, _ := payload.Object["object"].(map[string]interface{})

	eventType := "payment.pending"
	switch payload.Type {
	case "checkout.session.completed", "payment_intent.succeeded", "charge.succeeded", "invoice.paid":
		eventType = "payment.success"
	case "payment_intent.payment_failed", "charge.failed", "invoice.payment_failed":
		eventType = "payment.failed"
	case "checkout.session.expired", "payment_intent.canceled", "invoice.expired":
		eventType = "payment.expired"
	}
	id := payload.ID
	if obj != nil {
		if oid, ok := obj["id"].(string); ok {
			id = oid // engine matches stored provider_ref (session id) via this
		}
	}
	return &WebhookEvent{Type: eventType, ID: id, Data: obj, Raw: body}, nil
}

// doForm sends a form-encoded Stripe API request.
func (p *stripeProvider) doForm(ctx context.Context, method, path string, form url.Values, out interface{}) error {
	body := strings.NewReader("")
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, p.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	p.bearerAuth(req)
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("simplepay: stripe request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				return fmt.Errorf("simplepay: stripe decode: %w", err)
			}
		}
		return nil
	}
	return &apiError{Status: resp.StatusCode, Message: resp.Status}
}

func stripeSessionStatus(status, paymentStatus string) string {
	switch status {
	case "complete":
		if paymentStatus == "paid" {
			return "success"
		}
		return "pending"
	case "expired":
		return "expired"
	default: // open
		return "pending"
	}
}

// placeholderSuffix ensures success URLs contain Stripe's
// {CHECKOUT_SESSION_ID} template.
func placeholderSuffix(u string) string {
	if strings.Contains(u, "{CHECKOUT_SESSION_ID}") {
		return ""
	}
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	return sep + "session_id={CHECKOUT_SESSION_ID}"
}
