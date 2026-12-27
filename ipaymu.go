package simplepay

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ipaymuProvider implements Provider over iPaymu API v2: Redirect Payment
// (POST /payment), Direct Payment (POST /payment/direct) and Check
// Transaction (POST /transaction).
//
// Config mapping: APIKey = API key, SecretKey = merchant VA number.
// Options: "notify_url" (required for charges) and "timestamp_utc_offset_minutes"
// (required for any signed call, no default: the docs do not state the zone).
// The production API base path is undocumented, so BaseURL is mandatory outside
// Sandbox (error at construction). Webhook verification is NOT_VERIFIED
// (fail closed). iPaymu is IDR-only. Live behavior is UNVERIFIED (fakes only).
func init() {
	Register("ipaymu", newIpaymu)
}

const (
	ipaymuBaseSandbox = "https://sandbox.ipaymu.com/api/v2"
	ipaymuPending     = 0
	ipaymuExpired     = -2
)

// ipaymuSuccess lists Check Transaction Data.Status values the docs call successful.
var ipaymuSuccess = []int64{1, 6, 7}

type ipaymuProvider struct {
	cfg           ProviderConfig
	baseURL       string
	client        *http.Client
	notifyURL     string
	offsetMinutes int
	hasOffset     bool
	now           func() time.Time
}

func newIpaymu(cfg ProviderConfig, httpClient *http.Client) (Provider, error) {
	base := cfg.BaseURL
	if base == "" {
		if !cfg.Sandbox {
			return nil, fmt.Errorf("simplepay: ipaymu requires BaseURL outside sandbox (the production API base path is not documented)")
		}
		base = ipaymuBaseSandbox
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("simplepay: ipaymu requires APIKey (API key)")
	}
	if cfg.SecretKey == "" {
		return nil, fmt.Errorf("simplepay: ipaymu requires SecretKey (VA number)")
	}
	p := &ipaymuProvider{cfg: cfg, baseURL: base, client: httpClient, notifyURL: cfg.Options["notify_url"], now: time.Now}
	if v, ok := cfg.Options["timestamp_utc_offset_minutes"]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return nil, fmt.Errorf("simplepay: ipaymu option timestamp_utc_offset_minutes must be an integer")
		}
		p.offsetMinutes, p.hasOffset = n, true
	}
	return p, nil
}

func (p *ipaymuProvider) Name() string { return "ipaymu" }

// ipaymuSignature is lowercase hex HMAC-SHA256(key = apiKey,
// "METHOD:VA:" + lowercase_hex(SHA256(body)) + ":" + apiKey); method upper-case.
func ipaymuSignature(method, va, apiKey string, body []byte) string {
	sum := sha256.Sum256(body)
	toSign := method + ":" + va + ":" + hex.EncodeToString(sum[:]) + ":" + apiKey
	mac := hmac.New(sha256.New, []byte(apiKey))
	mac.Write([]byte(toSign))
	return hex.EncodeToString(mac.Sum(nil))
}

func (p *ipaymuProvider) signedPost(ctx context.Context, path string, payload interface{}) (map[string]interface{}, error) {
	if !p.hasOffset {
		return nil, fmt.Errorf("simplepay: ipaymu requires option timestamp_utc_offset_minutes (time zone of the timestamp header is not documented)")
	}
	body, err := json.Marshal(payload) // hashed and sent from one buffer
	if err != nil {
		return nil, fmt.Errorf("simplepay: ipaymu encode: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("simplepay: ipaymu build request: %w", err)
	}
	ts := p.now().UTC().Add(time.Duration(p.offsetMinutes) * time.Minute).Format("20060102150405")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("va", p.cfg.SecretKey)
	req.Header.Set("signature", ipaymuSignature(http.MethodPost, p.cfg.SecretKey, p.cfg.APIKey, body))
	req.Header.Set("timestamp", ts)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("simplepay: ipaymu request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &apiError{Status: resp.StatusCode, Message: string(raw), Raw: string(raw)}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]interface{}
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("simplepay: ipaymu decode: %w", err)
	}
	if n, ok := out["Status"].(json.Number); !ok || n.String() != "200" {
		return nil, fmt.Errorf("simplepay: ipaymu gateway rejected the request: status %v: %s", out["Status"], ipaymuStr(out["Message"]))
	}
	d, ok := out["Data"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("simplepay: ipaymu response has no Data")
	}
	return d, nil
}

func ipaymuStr(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	}
	return ""
}

func ipaymuMethod(m PaymentMethod) string {
	switch m {
	case PaymentMethodVirtualAccount:
		return "va"
	case PaymentMethodQRIS:
		return "qris"
	case PaymentMethodCard:
		return "cc"
	}
	return ""
}

// ipaymuHoursCeil is whole hours rounded up, at least 1 (iPaymu's expired is in hours).
func ipaymuHoursCeil(d time.Duration) int64 {
	h := int64((d + time.Hour - 1) / time.Hour)
	if h < 1 {
		h = 1
	}
	return h
}

func (p *ipaymuProvider) payload(req *ChargeRequest, direct bool) (map[string]interface{}, error) {
	if p.notifyURL == "" {
		return nil, fmt.Errorf("simplepay: ipaymu requires option notify_url")
	}
	amount := NewCurrencyAmount(req.Amount, CurrencyIDR).ProviderUnits()
	pl := map[string]interface{}{"referenceId": req.ReferenceID, "notifyUrl": p.notifyURL}
	name, email, phone := req.CustomerName, req.CustomerEmail, req.CustomerPhone
	if direct {
		if name == "" || email == "" || phone == "" {
			return nil, fmt.Errorf("simplepay: ipaymu direct payment requires CustomerName, CustomerEmail and CustomerPhone")
		}
		method := ipaymuMethod(req.PaymentMethod)
		if method == "" {
			return nil, fmt.Errorf("simplepay: %w: ipaymu: no documented direct-payment method for this PaymentMethod", ErrNotVerified)
		}
		pl["name"], pl["email"], pl["phone"] = name, email, phone
		pl["amount"] = amount
		pl["paymentMethod"] = method
		pl["paymentChannel"] = strings.ToLower(strings.TrimSpace(req.PaymentChannel))
		if req.SuccessURL != "" {
			pl["successUrl"] = req.SuccessURL
		}
		if req.FailureURL != "" {
			pl["cancelUrl"] = req.FailureURL
		}
	} else {
		desc := strings.TrimSpace(req.Description)
		if desc == "" {
			desc = req.ReferenceID
		}
		// The vendor's signature example sends qty/price as strings inside arrays.
		pl["product"] = []string{desc}
		pl["qty"] = []string{"1"}
		pl["price"] = []string{strconv.FormatInt(amount, 10)}
		if name != "" {
			pl["buyerName"] = name
		}
		if email != "" {
			pl["buyerEmail"] = email
		}
		if phone != "" {
			pl["buyerPhone"] = phone
		}
		if req.SuccessURL != "" {
			pl["returnUrl"] = req.SuccessURL
		}
		if req.FailureURL != "" {
			pl["cancelUrl"] = req.FailureURL
		}
		if m := ipaymuMethod(req.PaymentMethod); m != "" {
			pl["paymentMethod"] = m
		}
	}
	if req.ExpiresIn > 0 {
		pl["expired"] = ipaymuHoursCeil(req.ExpiresIn)
	}
	return pl, nil
}

func (p *ipaymuProvider) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	if strings.TrimSpace(req.ReferenceID) == "" {
		return nil, fmt.Errorf("simplepay: ipaymu requires ReferenceID")
	}
	if req.Amount <= 0 {
		return nil, fmt.Errorf("simplepay: ipaymu amount must be > 0")
	}
	if req.Currency != "" && req.Currency != CurrencyIDR {
		return nil, fmt.Errorf("simplepay: ipaymu only supports IDR")
	}
	direct := strings.TrimSpace(req.PaymentChannel) != ""
	path := "/payment"
	if direct {
		path = "/payment/direct"
	}
	pl, err := p.payload(req, direct)
	if err != nil {
		return nil, err
	}
	d, err := p.signedPost(ctx, path, pl)
	if err != nil {
		return nil, err
	}
	if !direct {
		session, u := ipaymuStr(d["SessionID"]), ipaymuStr(d["Url"])
		if session == "" || u == "" {
			return nil, fmt.Errorf("simplepay: ipaymu response has no Url")
		}
		return &ChargeResponse{Status: "pending", Provider: "ipaymu", ProviderRef: session, PaymentURL: u}, nil
	}
	trx := ipaymuStr(d["TransactionId"])
	if trx == "" {
		return nil, fmt.Errorf("simplepay: ipaymu response has no TransactionId")
	}
	res := &ChargeResponse{Status: "pending", Provider: "ipaymu", ProviderRef: trx, QRCodeURL: ipaymuStr(d["QrString"])}
	if no := ipaymuStr(d["PaymentNo"]); req.PaymentMethod == PaymentMethodVirtualAccount && no != "" {
		res.VirtualAccount = no
	}
	// Expired is vendor-local time with an undocumented zone: not converted to ExpiresAt.
	return res, nil
}

// GetPaymentStatus needs the numeric transaction id (TransactionId of a direct
// payment, or trx_id of a notification). A redirect SessionID cannot be queried
// with the documented endpoint (ErrNotVerified).
func (p *ipaymuProvider) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(providerRef), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("simplepay: %w: ipaymu status check needs the numeric transaction id; a redirect SessionID cannot be queried with the documented endpoint", ErrNotVerified)
	}
	d, err := p.signedPost(ctx, "/transaction", map[string]interface{}{"transactionId": id, "account": p.cfg.SecretKey})
	if err != nil {
		return nil, err
	}
	n, ok := d["Status"].(json.Number)
	if !ok {
		return nil, fmt.Errorf("simplepay: ipaymu response has no Data.Status")
	}
	code, err := n.Int64()
	if err != nil {
		return nil, fmt.Errorf("simplepay: ipaymu response has no Data.Status")
	}
	status := ""
	switch {
	case ipaymuIsSuccess(code):
		status = "success"
	case code == ipaymuPending:
		status = "pending"
	case code == ipaymuExpired:
		status = "expired"
	default:
		return nil, fmt.Errorf("simplepay: %w: ipaymu returned a transaction Status code the docs do not define (%d)", ErrNotVerified, code)
	}
	// Data.Amount (fee-inclusive or not) and SuccessDate (zone) are unspecified,
	// so neither Amount nor PaidAt is surfaced.
	return &PaymentStatus{ProviderRef: providerRef, Status: status, Currency: CurrencyIDR}, nil
}

func ipaymuIsSuccess(code int64) bool {
	for _, c := range ipaymuSuccess {
		if c == code {
			return true
		}
	}
	return false
}

func (p *ipaymuProvider) Refund(context.Context, *RefundRequest) (*RefundResponse, error) {
	return nil, ErrNotSupported
}

func (p *ipaymuProvider) CancelPayment(context.Context, string) (*CancelResponse, error) {
	return nil, ErrNotSupported
}

func (p *ipaymuProvider) CreateCustomer(context.Context, *CustomerRequest) (*CustomerResponse, error) {
	return nil, ErrNotSupported
}

func (p *ipaymuProvider) CreatePaymentLink(context.Context, *ChargeRequest) (*ChargeResponse, error) {
	return nil, ErrNotSupported
}

func ipaymuWebhookNotVerified() error {
	return fmt.Errorf("simplepay: %w: ipaymu webhook verification is not implemented: the documented procedure (drop `signature`, ksort, PHP json_encode, HMAC-SHA256 keyed with the VA) leaves JSON canonicalisation (slash/unicode escaping, field types for form payloads) ambiguous", ErrNotVerified)
}

// VerifyWebhook always fails closed (ErrNotVerified).
func (p *ipaymuProvider) VerifyWebhook([]byte, string) (*WebhookEvent, error) {
	return nil, ipaymuWebhookNotVerified()
}

// VerifyWebhookHeaders always fails closed (ErrNotVerified).
func (p *ipaymuProvider) VerifyWebhookHeaders(map[string]string, []byte) (*WebhookEvent, error) {
	return nil, ipaymuWebhookNotVerified()
}
