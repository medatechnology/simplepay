package simplepay

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// paypalProvider implements Provider over PayPal Orders v2 + Payments v2.
//
// Config mapping: APIKey = REST client id, SecretKey = client secret,
// WebhookSecret = the webhook ID from the PayPal developer dashboard (needed by
// the verify-webhook-signature postback). Options: "auto_capture" (default
// true: capture an APPROVED order when its status is read) and
// "webhook_tolerance" (Go duration such as "5m", or whole seconds; default off
// because PayPal retries deliveries for up to 3 days).
//
// Only USD is supported (IDR is rejected before any network call). Live and
// sandbox behavior is NOT_VERIFIED: everything is tested against canned
// responses only. See docs/paypal.md.
func init() {
	Register("paypal", newPayPal)
}

const (
	paypalBaseLive         = "https://api-m.paypal.com"
	paypalBaseSandbox      = "https://api-m.sandbox.paypal.com"
	paypalTokenMarginSecs  = 60
	paypalMaxDescription   = 127
	paypalMaxNote          = 255
	paypalUSDExponent      = 2
	paypalWebhookHTTPLimit = 30 * time.Second
)

type paypalProvider struct {
	cfg           ProviderConfig
	baseURL       string
	client        *http.Client
	autoCapture   bool
	tolerance     time.Duration // 0 = off
	now           func() time.Time
	mu            sync.Mutex
	token         string
	tokenExpireAt time.Time
}

func newPayPal(cfg ProviderConfig, httpClient *http.Client) (Provider, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("simplepay: paypal requires APIKey (client id)")
	}
	if cfg.SecretKey == "" {
		return nil, fmt.Errorf("simplepay: paypal requires SecretKey (client secret)")
	}
	base := cfg.BaseURL
	if base == "" {
		base = paypalBaseLive
		if cfg.Sandbox {
			base = paypalBaseSandbox
		}
	}
	auto := true
	if v, ok := cfg.Options["auto_capture"]; ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes":
			auto = true
		default:
			auto = false
		}
	}
	tol, err := paypalParseTolerance(cfg.Options["webhook_tolerance"])
	if err != nil {
		return nil, err
	}
	return &paypalProvider{cfg: cfg, baseURL: base, client: httpClient, autoCapture: auto, tolerance: tol, now: time.Now}, nil
}

func paypalParseTolerance(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, nil
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("simplepay: paypal option webhook_tolerance %q is not a duration", v)
	}
	return d, nil
}

func (p *paypalProvider) Name() string { return "paypal" }

// paypalSend performs one request and decodes a 2xx JSON body into out.
func (p *paypalProvider) paypalSend(ctx context.Context, method, target string, body []byte, contentType string, headers map[string]string, out interface{}) error {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("simplepay: paypal build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("simplepay: paypal request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("simplepay: paypal read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &apiError{Status: resp.StatusCode, Message: resp.Status}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("simplepay: paypal decode: %w", err)
		}
	}
	return nil
}

func (p *paypalProvider) paypalCachedToken() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.token != "" && p.now().Before(p.tokenExpireAt) {
		return p.token
	}
	return ""
}

func (p *paypalProvider) paypalStoreToken(tok string, expireAt time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.token, p.tokenExpireAt = tok, expireAt
}

func (p *paypalProvider) paypalFetchToken(ctx context.Context) (string, error) {
	form := url.Values{"grant_type": {"client_credentials"}}
	basic := map[string]string{}
	// Basic auth is set through the header map to keep one send path.
	basic["Authorization"] = "Basic " + paypalBasic(p.cfg.APIKey, p.cfg.SecretKey)
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := p.paypalSend(ctx, http.MethodPost, p.baseURL+"/v1/oauth2/token", []byte(form.Encode()), "application/x-www-form-urlencoded", basic, &out); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("simplepay: paypal returned no access_token")
	}
	if out.ExpiresIn > paypalTokenMarginSecs {
		p.paypalStoreToken(out.AccessToken, p.now().Add(time.Duration(out.ExpiresIn-paypalTokenMarginSecs)*time.Second))
	}
	return out.AccessToken, nil
}

func (p *paypalProvider) paypalAccessToken(ctx context.Context) (string, error) {
	if t := p.paypalCachedToken(); t != "" {
		return t, nil
	}
	return p.paypalFetchToken(ctx)
}

// paypalCall sends an authorized request; on one 401 it drops the cached token,
// fetches a fresh one and retries once.
func (p *paypalProvider) paypalCall(ctx context.Context, method, path string, body []byte, contentType string, headers map[string]string, out interface{}) error {
	tok, err := p.paypalAccessToken(ctx)
	if err != nil {
		return err
	}
	send := func(t string) error {
		h := map[string]string{"Authorization": "Bearer " + t}
		for k, v := range headers {
			h[k] = v
		}
		return p.paypalSend(ctx, method, p.baseURL+path, body, contentType, h, out)
	}
	err = send(tok)
	var ae *apiError
	if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
		p.paypalStoreToken("", time.Time{})
		fresh, ferr := p.paypalFetchToken(ctx)
		if ferr != nil {
			return ferr
		}
		return send(fresh)
	}
	return err
}

func (p *paypalProvider) paypalJSONCall(ctx context.Context, method, path string, body interface{}, headers map[string]string, out interface{}) error {
	var raw []byte
	ct := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("simplepay: paypal encode request: %w", err)
		}
		raw, ct = b, "application/json"
	}
	return p.paypalCall(ctx, method, path, raw, ct, headers, out)
}

// paypalDecimal converts minor units to PayPal's decimal string value.
func paypalDecimal(amount int64, cur Currency) (string, error) {
	if cur != CurrencyUSD {
		return "", fmt.Errorf("simplepay: paypal does not support %s (use USD, or route to another provider)", cur)
	}
	factor := int64(1)
	for i := 0; i < paypalUSDExponent; i++ {
		factor *= 10
	}
	return fmt.Sprintf("%d.%0*d", amount/factor, paypalUSDExponent, amount%factor), nil
}

// paypalMoney parses {currency_code, value} to minor units; ok=false when the
// currency is unsupported or the value is not exactly representable.
func paypalMoney(currencyCode, value string) (int64, Currency, bool) {
	if Currency(strings.ToUpper(currencyCode)) != CurrencyUSD {
		return 0, "", false
	}
	intPart, frac, _ := strings.Cut(value, ".")
	if intPart == "" || !paypalDigits(intPart) || !paypalDigits(frac) {
		return 0, "", false
	}
	if len(frac) > paypalUSDExponent && strings.Trim(frac[paypalUSDExponent:], "0") != "" {
		return 0, "", false
	}
	if len(frac) > paypalUSDExponent {
		frac = frac[:paypalUSDExponent]
	}
	frac += strings.Repeat("0", paypalUSDExponent-len(frac))
	n, err := strconv.ParseInt(intPart+frac, 10, 64)
	if err != nil {
		return 0, "", false
	}
	return n, CurrencyUSD, true
}

func paypalDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

type paypalMoneyJSON struct {
	CurrencyCode string `json:"currency_code"`
	Value        string `json:"value"`
}

type paypalCapture struct {
	ID         string          `json:"id"`
	Status     string          `json:"status"`
	CreateTime string          `json:"create_time"`
	Amount     paypalMoneyJSON `json:"amount"`
}

type paypalOrder struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	PurchaseUnits []struct {
		Amount   paypalMoneyJSON `json:"amount"`
		Payments struct {
			Captures []paypalCapture `json:"captures"`
		} `json:"payments"`
	} `json:"purchase_units"`
	Links []struct {
		Rel  string `json:"rel"`
		Href string `json:"href"`
	} `json:"links"`
}

func (o *paypalOrder) captures() []paypalCapture {
	var caps []paypalCapture
	for _, u := range o.PurchaseUnits {
		caps = append(caps, u.Payments.Captures...)
	}
	return caps
}

func (o *paypalOrder) state() string {
	switch o.Status {
	case "VOIDED":
		return "expired"
	case "COMPLETED":
		caps := o.captures()
		any := func(set ...string) bool {
			for _, c := range caps {
				for _, s := range set {
					if c.Status == s {
						return true
					}
				}
			}
			return false
		}
		switch {
		case any("COMPLETED", "PARTIALLY_REFUNDED", "REFUNDED"):
			return "success"
		case any("PENDING") || len(caps) == 0:
			return "pending"
		default:
			return "failed"
		}
	default: // CREATED, SAVED, APPROVED, PAYER_ACTION_REQUIRED
		return "pending"
	}
}

func (o *paypalOrder) paymentStatus(requested string) *PaymentStatus {
	caps := o.captures()
	ps := &PaymentStatus{ProviderRef: o.ID, Status: o.state()}
	if ps.ProviderRef == "" {
		ps.ProviderRef = requested
	}
	var m paypalMoneyJSON
	if len(caps) > 0 {
		m = caps[0].Amount
	}
	if _, _, ok := paypalMoney(m.CurrencyCode, m.Value); !ok && len(o.PurchaseUnits) > 0 {
		m = o.PurchaseUnits[0].Amount
	}
	if n, cur, ok := paypalMoney(m.CurrencyCode, m.Value); ok {
		ps.Amount, ps.Currency = n, cur
	}
	if len(caps) > 0 && ps.Status == "success" {
		if t, err := time.Parse(time.RFC3339, caps[0].CreateTime); err == nil {
			ps.PaidAt = &t
		}
	}
	return ps
}

func (p *paypalProvider) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	if req.Amount <= 0 {
		return nil, fmt.Errorf("simplepay: paypal: amount must be positive")
	}
	if req.ReferenceID == "" {
		return nil, fmt.Errorf("simplepay: paypal: ReferenceID is required")
	}
	value, err := paypalDecimal(req.Amount, req.Currency)
	if err != nil {
		return nil, err
	}
	unit := map[string]interface{}{
		"custom_id": req.ReferenceID,
		"amount":    map[string]string{"currency_code": string(req.Currency), "value": value},
	}
	if d := paypalTruncate(req.Description, paypalMaxDescription); d != "" {
		unit["description"] = d
	}
	body := map[string]interface{}{"intent": "CAPTURE", "purchase_units": []interface{}{unit}}
	expCtx := map[string]string{}
	if req.SuccessURL != "" {
		expCtx["return_url"] = req.SuccessURL
	}
	if req.FailureURL != "" {
		expCtx["cancel_url"] = req.FailureURL
	}
	if len(expCtx) > 0 {
		expCtx["user_action"] = "PAY_NOW"
		body["payment_source"] = map[string]interface{}{"paypal": map[string]interface{}{"experience_context": expCtx}}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("charge|%s|%s|%d", req.ReferenceID, req.Currency, req.Amount)))
	var out paypalOrder
	if err := p.paypalJSONCall(ctx, http.MethodPost, "/v2/checkout/orders", body, map[string]string{"PayPal-Request-Id": hex.EncodeToString(sum[:])}, &out); err != nil {
		return nil, err
	}
	link := func(rel string) string {
		for _, l := range out.Links {
			if l.Rel == rel && l.Href != "" {
				return l.Href
			}
		}
		return ""
	}
	payURL := link("payer-action")
	if payURL == "" {
		payURL = link("approve")
	}
	return &ChargeResponse{Status: out.state(), Provider: p.Name(), ProviderRef: out.ID, PaymentURL: payURL}, nil
}

func (p *paypalProvider) paypalGetOrder(ctx context.Context, id string) (*paypalOrder, error) {
	var out paypalOrder
	if err := p.paypalJSONCall(ctx, http.MethodGet, "/v2/checkout/orders/"+url.PathEscape(id), nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p *paypalProvider) paypalCapture(ctx context.Context, id string) (*paypalOrder, error) {
	var out paypalOrder
	err := p.paypalJSONCall(ctx, http.MethodPost, "/v2/checkout/orders/"+url.PathEscape(id)+"/capture", map[string]string{}, map[string]string{"PayPal-Request-Id": "capture-" + id}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// CaptureOrder captures an approved order and returns the resulting status.
func (p *paypalProvider) CaptureOrder(ctx context.Context, orderID string) (*PaymentStatus, error) {
	o, err := p.paypalCapture(ctx, orderID)
	if err != nil {
		return nil, err
	}
	return o.paymentStatus(orderID), nil
}

func (p *paypalProvider) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	o, err := p.paypalGetOrder(ctx, providerRef)
	if err != nil {
		return nil, err
	}
	if p.autoCapture && o.Status == "APPROVED" {
		if o, err = p.paypalCapture(ctx, providerRef); err != nil {
			return nil, err
		}
	}
	return o.paymentStatus(providerRef), nil
}

// Refund refunds the first capture of the order identified by ProviderRef.
// Amount 0 refunds the full capture.
func (p *paypalProvider) Refund(ctx context.Context, req *RefundRequest) (*RefundResponse, error) {
	o, err := p.paypalGetOrder(ctx, req.ProviderRef)
	if err != nil {
		return nil, err
	}
	captureID := ""
	for _, c := range o.captures() {
		if c.ID != "" {
			captureID = c.ID
			break
		}
	}
	if captureID == "" {
		return nil, fmt.Errorf("simplepay: paypal: order has no captured payment to refund")
	}
	body := map[string]interface{}{}
	if req.Amount > 0 {
		cur := req.Currency
		if cur == "" {
			cur = CurrencyUSD
		}
		v, err := paypalDecimal(req.Amount, cur)
		if err != nil {
			return nil, err
		}
		body["amount"] = map[string]string{"currency_code": string(cur), "value": v}
	}
	if note := paypalTruncate(req.Reason, paypalMaxNote); note != "" {
		body["note_to_payer"] = note
	}
	id, err := paypalUUID()
	if err != nil {
		return nil, err
	}
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := p.paypalJSONCall(ctx, http.MethodPost, "/v2/payments/captures/"+url.PathEscape(captureID)+"/refund", body, map[string]string{"PayPal-Request-Id": id}, &out); err != nil {
		return nil, err
	}
	status := "pending"
	switch out.Status {
	case "COMPLETED":
		status = "success"
	case "CANCELLED", "FAILED":
		status = "failed"
	}
	return &RefundResponse{RefundID: out.ID, Status: status}, nil
}

// CancelPayment: PayPal has no cancel for an unapproved order (void applies to
// AUTHORIZE intent only, which is not used).
func (p *paypalProvider) CancelPayment(ctx context.Context, providerRef string) (*CancelResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: paypal has no cancel for CAPTURE-intent orders", ErrNotSupported)
}

func (p *paypalProvider) CreateCustomer(ctx context.Context, req *CustomerRequest) (*CustomerResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: paypal has no standalone customer API", ErrNotSupported)
}

func (p *paypalProvider) CreatePaymentLink(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	return nil, fmt.Errorf("simplepay: %w: paypal has no payment-link API here", ErrNotSupported)
}

// VerifyWebhook is not supported: PayPal's verification needs five headers and
// a postback to PayPal. Use VerifyWebhookHeaders.
func (p *paypalProvider) VerifyWebhook(body []byte, signature string) (*WebhookEvent, error) {
	return nil, fmt.Errorf("simplepay: %w: paypal webhooks need the paypal-* headers: use VerifyWebhookHeaders", ErrNotSupported)
}

func paypalHeader(headers map[string]string, name string) string {
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// paypalIsCertURL: https on paypal.com or *.paypal.com, no userinfo/port.
func paypalIsCertURL(raw string) bool {
	rest, ok := strings.CutPrefix(raw, "https://")
	if !ok {
		return false
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	if rest == "" || strings.ContainsAny(rest, "@:\\") {
		return false
	}
	host := strings.ToLower(rest)
	return host == "paypal.com" || strings.HasSuffix(host, ".paypal.com")
}

// VerifyWebhookHeaders verifies a PayPal webhook with the documented postback
// (POST /v1/notifications/verify-webhook-signature) and normalizes it. It fails
// closed: no webhook id, a missing header, a non-PayPal cert URL, a stale
// transmission time (when webhook_tolerance is set), any transport/API error or
// verification_status != SUCCESS all refuse the event. Offline RSA/CRC32
// verification is not implemented.
func (p *paypalProvider) VerifyWebhookHeaders(headers map[string]string, body []byte) (*WebhookEvent, error) {
	webhookID := p.cfg.WebhookSecret
	if webhookID == "" {
		return nil, fmt.Errorf("simplepay: paypal: webhook id (WebhookSecret) is not configured")
	}
	need := map[string]string{}
	for _, n := range []string{"paypal-transmission-id", "paypal-transmission-time", "paypal-cert-url", "paypal-transmission-sig", "paypal-auth-algo"} {
		v := paypalHeader(headers, n)
		if v == "" {
			return nil, fmt.Errorf("simplepay: paypal webhook: missing %s", n)
		}
		need[n] = v
	}
	if !paypalIsCertURL(need["paypal-cert-url"]) {
		return nil, fmt.Errorf("simplepay: paypal webhook: cert url must be https on a paypal.com host")
	}
	if p.tolerance > 0 {
		ts, err := time.Parse(time.RFC3339, need["paypal-transmission-time"])
		if err != nil {
			return nil, fmt.Errorf("simplepay: paypal webhook: unparsable transmission time")
		}
		skew := p.now().Sub(ts)
		if skew < 0 {
			skew = -skew
		}
		if skew > p.tolerance {
			return nil, fmt.Errorf("simplepay: paypal webhook: timestamp outside the allowed tolerance")
		}
	}
	if !json.Valid(body) {
		return nil, fmt.Errorf("simplepay: paypal webhook: body is not valid JSON")
	}
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	postback := fmt.Sprintf(`{"auth_algo":%s,"cert_url":%s,"transmission_id":%s,"transmission_sig":%s,"transmission_time":%s,"webhook_id":%s,"webhook_event":%s}`,
		q(need["paypal-auth-algo"]), q(need["paypal-cert-url"]), q(need["paypal-transmission-id"]),
		q(need["paypal-transmission-sig"]), q(need["paypal-transmission-time"]), q(webhookID),
		strings.TrimSpace(string(body)))
	ctx, cancel := context.WithTimeout(context.Background(), paypalWebhookHTTPLimit)
	defer cancel()
	var out struct {
		VerificationStatus string `json:"verification_status"`
	}
	if err := p.paypalCall(ctx, http.MethodPost, "/v1/notifications/verify-webhook-signature", []byte(postback), "application/json", nil, &out); err != nil {
		return nil, fmt.Errorf("simplepay: paypal webhook verification failed: %w", err)
	}
	if out.VerificationStatus != "SUCCESS" {
		return nil, fmt.Errorf("simplepay: paypal webhook signature mismatch")
	}
	return paypalParseEvent(body)
}

func paypalParseEvent(body []byte) (*WebhookEvent, error) {
	var payload struct {
		ID        string                 `json:"id"`
		EventType string                 `json:"event_type"`
		Resource  map[string]interface{} `json:"resource"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("simplepay: paypal webhook: %w", err)
	}
	eventType := "payment.pending"
	switch payload.EventType {
	case "PAYMENT.CAPTURE.COMPLETED":
		eventType = "payment.success"
	case "PAYMENT.CAPTURE.DECLINED", "PAYMENT.CAPTURE.DENIED":
		eventType = "payment.failed"
	case "PAYMENT.CAPTURE.REFUNDED", "PAYMENT.CAPTURE.REVERSED":
		eventType = "payment.refunded"
	case "PAYMENT.AUTHORIZATION.VOIDED":
		eventType = "payment.expired"
	}
	id, _ := payload.Resource["id"].(string)
	if sd, ok := payload.Resource["supplementary_data"].(map[string]interface{}); ok {
		if rel, ok := sd["related_ids"].(map[string]interface{}); ok {
			if oid, _ := rel["order_id"].(string); oid != "" {
				id = oid
			}
		}
	}
	meta := map[string]interface{}{"subtype": payload.EventType, "event_id": payload.ID}
	if am, ok := payload.Resource["amount"].(map[string]interface{}); ok {
		cc, _ := am["currency_code"].(string)
		val, _ := am["value"].(string)
		if n, cur, ok := paypalMoney(cc, val); ok {
			meta["amount"], meta["currency"] = n, string(cur)
		}
	}
	data := payload.Resource
	if data == nil {
		data = map[string]interface{}{}
	}
	data["simplepay"] = meta
	return &WebhookEvent{Type: eventType, ID: id, Data: data, Raw: body}, nil
}

func paypalTruncate(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > max {
		r = r[:max]
	}
	return string(r)
}

func paypalBasic(user, pass string) string {
	return paypalB64(user + ":" + pass)
}

func paypalUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("simplepay: paypal: random id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

func paypalB64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
