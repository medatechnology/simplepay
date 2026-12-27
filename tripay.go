package simplepay

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// tripayProvider implements Provider over Tripay closed-payment transactions
// (POST /transaction/create, GET /transaction/detail).
//
// Config mapping: APIKey = API key, SecretKey = private key (create signature
// and callback key), WebhookSecret = optional callback key override (default:
// private key). Options: "merchant_code" (required for charges),
// "callback_url" (optional). Tripay is IDR-only and has no refund/cancel API.
// Live vendor behavior is UNVERIFIED (fakes only); see docs/tripay.md.
func init() {
	Register("tripay", newTripay)
}

const (
	tripayBaseProd      = "https://tripay.co.id/api"
	tripayBaseSandbox   = "https://tripay.co.id/api-sandbox"
	tripayCallbackEvent = "payment_status"
	tripayMaxItemName   = 255
)

type tripayProvider struct {
	cfg          ProviderConfig
	baseURL      string
	client       *http.Client
	merchantCode string
	callbackURL  string
	now          func() time.Time
}

func newTripay(cfg ProviderConfig, httpClient *http.Client) (Provider, error) {
	base := cfg.BaseURL
	if base == "" {
		if cfg.Sandbox {
			base = tripayBaseSandbox
		} else {
			base = tripayBaseProd
		}
	}
	return &tripayProvider{
		cfg:          cfg,
		baseURL:      base,
		client:       httpClient,
		merchantCode: cfg.Options["merchant_code"],
		callbackURL:  cfg.Options["callback_url"],
		now:          time.Now,
	}, nil
}

func (p *tripayProvider) Name() string { return "tripay" }

// tripaySignature is the lowercase-hex create signature:
// HMAC-SHA256(privateKey, merchantCode + merchantRef + amount).
func tripaySignature(privateKey, merchantCode, merchantRef string, amount int64) string {
	mac := hmac.New(sha256.New, []byte(privateKey))
	mac.Write([]byte(merchantCode + merchantRef + strconv.FormatInt(amount, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// tripayCallbackSignature is the lowercase-hex HMAC-SHA256(key, raw body).
func tripayCallbackSignature(key string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func tripayMapStatus(s string) string {
	switch strings.ToUpper(s) {
	case "PAID":
		return "success"
	case "FAILED", "REFUND": // a refunded payment must never read as paid
		return "failed"
	case "EXPIRED":
		return "expired"
	default:
		return "pending"
	}
}

func (p *tripayProvider) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	if strings.TrimSpace(req.ReferenceID) == "" {
		return nil, fmt.Errorf("simplepay: tripay requires ReferenceID (merchant_ref)")
	}
	if req.Amount <= 0 {
		return nil, fmt.Errorf("simplepay: tripay amount must be > 0")
	}
	if req.Currency != "" && req.Currency != CurrencyIDR {
		return nil, fmt.Errorf("simplepay: tripay only supports IDR")
	}
	if p.cfg.APIKey == "" {
		return nil, fmt.Errorf("simplepay: tripay requires APIKey")
	}
	if p.cfg.SecretKey == "" {
		return nil, fmt.Errorf("simplepay: tripay requires SecretKey (private key)")
	}
	if p.merchantCode == "" {
		return nil, fmt.Errorf("simplepay: tripay requires option merchant_code")
	}
	method := strings.TrimSpace(req.PaymentChannel)
	if method == "" {
		return nil, fmt.Errorf("simplepay: tripay requires ChargeRequest.PaymentChannel = Tripay channel code (e.g. BRIVA)")
	}
	name := strings.TrimSpace(req.CustomerName)
	email := strings.TrimSpace(req.CustomerEmail)
	if name == "" || email == "" {
		return nil, fmt.Errorf("simplepay: tripay requires CustomerName and CustomerEmail")
	}
	amount := NewCurrencyAmount(req.Amount, CurrencyIDR).ProviderUnits()
	itemName := truncate(req.Description, tripayMaxItemName)
	if itemName == "" {
		itemName = req.ReferenceID
	}
	amountS := strconv.FormatInt(amount, 10)
	form := url.Values{}
	form.Set("method", method)
	form.Set("merchant_ref", req.ReferenceID)
	form.Set("amount", amountS)
	form.Set("customer_name", name)
	form.Set("customer_email", email)
	form.Set("order_items[0][name]", itemName)
	form.Set("order_items[0][price]", amountS)
	form.Set("order_items[0][quantity]", "1")
	form.Set("signature", tripaySignature(p.cfg.SecretKey, p.merchantCode, req.ReferenceID, amount))
	if req.CustomerPhone != "" {
		form.Set("customer_phone", req.CustomerPhone)
	}
	if p.callbackURL != "" {
		form.Set("callback_url", p.callbackURL)
	}
	if req.SuccessURL != "" {
		form.Set("return_url", req.SuccessURL)
	}
	if req.ExpiresIn > 0 {
		form.Set("expired_time", strconv.FormatInt(p.now().Unix()+int64(req.ExpiresIn.Seconds()), 10))
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/transaction/create", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("simplepay: tripay build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	d, err := p.send(httpReq)
	if err != nil {
		return nil, err
	}
	reference := tripayStr(d["reference"])
	if reference == "" {
		return nil, fmt.Errorf("simplepay: tripay response has no reference")
	}
	res := &ChargeResponse{
		Status:      tripayMapStatus(tripayStr(d["status"])),
		Provider:    "tripay",
		ProviderRef: reference,
		PaymentURL:  tripayStr(d["checkout_url"]),
		QRCodeURL:   tripayStr(d["qr_string"]),
	}
	if payCode := tripayStr(d["pay_code"]); payCode != "" && req.PaymentMethod == PaymentMethodVirtualAccount {
		res.VirtualAccount = payCode
	}
	if exp, ok := tripayInt(d["expired_time"]); ok && exp > 0 {
		t := time.Unix(exp, 0).UTC()
		res.ExpiresAt = &t
	}
	return res, nil
}

// send performs the request with the API key and returns the envelope's data
// object, failing when success != true.
func (p *tripayProvider) send(httpReq *http.Request) (map[string]interface{}, error) {
	httpReq.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	httpReq.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("simplepay: tripay request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &apiError{Status: resp.StatusCode, Message: string(raw), Raw: string(raw)}
	}
	out, err := tripayDecode(raw)
	if err != nil {
		return nil, fmt.Errorf("simplepay: tripay decode: %w", err)
	}
	if ok, _ := out["success"].(bool); !ok {
		return nil, fmt.Errorf("simplepay: tripay gateway rejected the request: %s", tripayStr(out["message"]))
	}
	d, ok := out["data"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("simplepay: tripay response has no data")
	}
	return d, nil
}

func tripayDecode(raw []byte) (map[string]interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]interface{}
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func tripayStr(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	}
	return ""
}

func tripayInt(v interface{}) (int64, bool) {
	switch t := v.(type) {
	case json.Number:
		n, err := t.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n, err == nil
	}
	return 0, false
}

func (p *tripayProvider) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	if strings.TrimSpace(providerRef) == "" {
		return nil, fmt.Errorf("simplepay: tripay status requires a reference")
	}
	if p.cfg.APIKey == "" {
		return nil, fmt.Errorf("simplepay: tripay requires APIKey")
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/transaction/detail?reference="+url.QueryEscape(providerRef), nil)
	if err != nil {
		return nil, fmt.Errorf("simplepay: tripay build request: %w", err)
	}
	d, err := p.send(httpReq)
	if err != nil {
		return nil, err
	}
	st := &PaymentStatus{
		ProviderRef: providerRef,
		Status:      tripayMapStatus(tripayStr(d["status"])),
		Currency:    CurrencyIDR,
	}
	if a, ok := tripayInt(d["amount"]); ok {
		st.Amount = a
	}
	if t, ok := tripayInt(d["paid_at"]); ok && t > 0 {
		pt := time.Unix(t, 0).UTC()
		st.PaidAt = &pt
	}
	return st, nil
}

func (p *tripayProvider) Refund(context.Context, *RefundRequest) (*RefundResponse, error) {
	return nil, ErrNotSupported
}

func (p *tripayProvider) CancelPayment(context.Context, string) (*CancelResponse, error) {
	return nil, ErrNotSupported
}

func (p *tripayProvider) CreateCustomer(context.Context, *CustomerRequest) (*CustomerResponse, error) {
	return nil, ErrNotSupported
}

func (p *tripayProvider) CreatePaymentLink(context.Context, *ChargeRequest) (*ChargeResponse, error) {
	return nil, ErrNotSupported
}

func (p *tripayProvider) callbackKey() string {
	if p.cfg.WebhookSecret != "" {
		return p.cfg.WebhookSecret
	}
	return p.cfg.SecretKey
}

func (p *tripayProvider) verify(body []byte, signature string) (*WebhookEvent, error) {
	key := p.callbackKey()
	if key == "" {
		return nil, fmt.Errorf("simplepay: tripay webhook needs the private key (SecretKey/WebhookSecret)")
	}
	signature = strings.ToLower(strings.TrimSpace(signature))
	expected := tripayCallbackSignature(key, body)
	if signature == "" || subtle.ConstantTimeCompare([]byte(expected), []byte(signature)) != 1 {
		return nil, fmt.Errorf("simplepay: tripay webhook signature mismatch")
	}
	return tripayWebhookEvent(body)
}

// VerifyWebhook verifies the X-Callback-Signature value against the raw body.
func (p *tripayProvider) VerifyWebhook(body []byte, signature string) (*WebhookEvent, error) {
	return p.verify(body, signature)
}

// VerifyWebhookHeaders reads X-Callback-Signature; when X-Callback-Event is
// present it must be "payment_status" (the only documented event).
func (p *tripayProvider) VerifyWebhookHeaders(headers map[string]string, body []byte) (*WebhookEvent, error) {
	get := func(name string) string {
		for k, v := range headers {
			if strings.EqualFold(k, name) {
				return v
			}
		}
		return ""
	}
	ev, err := p.verify(body, get("X-Callback-Signature"))
	if err != nil {
		return nil, err
	}
	if e := get("X-Callback-Event"); e != "" && e != tripayCallbackEvent {
		return nil, fmt.Errorf("simplepay: tripay webhook: unsupported X-Callback-Event")
	}
	return ev, nil
}

func tripayWebhookEvent(body []byte) (*WebhookEvent, error) {
	pl, err := tripayDecode(body)
	if err != nil {
		return nil, fmt.Errorf("simplepay: tripay webhook: body is not valid JSON")
	}
	reference := tripayStr(pl["reference"])
	if reference == "" {
		return nil, fmt.Errorf("simplepay: tripay webhook: missing reference")
	}
	status := tripayStr(pl["status"])
	eventType := "payment.pending"
	switch strings.ToUpper(status) {
	case "PAID":
		eventType = "payment.success"
	case "FAILED":
		eventType = "payment.failed"
	case "EXPIRED":
		eventType = "payment.expired"
	case "REFUND":
		eventType = "payment.refunded"
	}
	data := map[string]interface{}{
		"reference":           reference,
		"merchant_ref":        tripayStr(pl["merchant_ref"]),
		"order_id":            reference,
		"payment_method_code": tripayStr(pl["payment_method_code"]),
		"status":              status,
		"event_id":            reference + ":" + strings.ToUpper(status),
		"currency":            string(CurrencyIDR),
		"paid_at":             pl["paid_at"],
	}
	// total_amount is what the customer paid; it includes fee_customer, so a
	// customer-paid fee makes it differ from the order amount (see docs).
	if a, ok := tripayInt(pl["total_amount"]); ok {
		data["amount"] = a
	}
	data["total_amount"] = pl["total_amount"]
	data["fee_customer"] = pl["fee_customer"]
	data["amount_received"] = pl["amount_received"]
	return &WebhookEvent{Type: eventType, ID: reference, Data: data, Raw: body}, nil
}
