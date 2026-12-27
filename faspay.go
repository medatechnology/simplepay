package simplepay

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// faspayProvider implements Provider over the legacy Faspay APIs: Xpress v4
// (POST {base}/v4/post) for charges and the Debit JSON endpoints for status
// inquiry (/cvr/100004/10) and cancel (/cvr/100005/10). SNAP, credit-card,
// Billing and SendMe APIs are NOT implemented (gated).
//
// Config mapping: APIKey = merchant user_id, SecretKey = merchant password.
// BaseURL = Xpress host (required unless Sandbox: production hosts come from
// the Faspay merchant page). Options: merchant_id, merchant_name,
// merchant_logo, debit_base_url, amount_unit (rupiah|hundredths) and
// utc_offset_minutes. The last two have no default because the vendor docs do
// not state them.
//
// Faspay is IDR-only. Live behaviour is UNVERIFIED (fakes only).
func init() {
	Register("faspay", newFaspay)
}

const (
	faspaySandboxXpress = "https://xpress-sandbox.faspay.co.id"
	faspaySandboxDebit  = "https://debit-sandbox.faspay.co.id"
	faspayXpressPath    = "/v4/post"
	faspayInquiryPath   = "/cvr/100004/10"
	faspayCancelPath    = "/cvr/100005/10"
	faspayResponseOK    = "00"
	faspayHundredths    = 100
	faspayMaxDesc       = 128
	faspayMaxCustName   = 32
	faspayCancelReason  = "Canceled by merchant"
	faspayDateLayout    = "2006-01-02 15:04:05"
)

type faspayAmountUnit int

const (
	faspayUnitUnset faspayAmountUnit = iota
	faspayUnitRupiah
	faspayUnitHundredths
)

type faspayProvider struct {
	cfg          ProviderConfig
	xpressBase   string
	debitBase    string
	merchantID   string
	merchantName string
	merchantLogo string
	amountUnit   faspayAmountUnit
	offsetMins   int
	offsetSet    bool
	client       *http.Client
	now          func() time.Time
}

func newFaspay(cfg ProviderConfig, httpClient *http.Client) (Provider, error) {
	opt := func(k string) string { return strings.TrimSpace(cfg.Options[k]) }
	p := &faspayProvider{
		cfg:          cfg,
		xpressBase:   cfg.BaseURL,
		debitBase:    opt("debit_base_url"),
		merchantID:   opt("merchant_id"),
		merchantName: opt("merchant_name"),
		merchantLogo: opt("merchant_logo"),
		client:       httpClient,
		now:          time.Now,
	}
	if cfg.Sandbox {
		if p.xpressBase == "" {
			p.xpressBase = faspaySandboxXpress
		}
		if p.debitBase == "" {
			p.debitBase = faspaySandboxDebit
		}
	}
	switch strings.ToLower(opt("amount_unit")) {
	case "":
	case "rupiah":
		p.amountUnit = faspayUnitRupiah
	case "hundredths":
		p.amountUnit = faspayUnitHundredths
	default:
		return nil, fmt.Errorf("simplepay: faspay option amount_unit must be `rupiah` or `hundredths`")
	}
	if v := opt("utc_offset_minutes"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("simplepay: faspay option utc_offset_minutes must be an integer")
		}
		p.offsetMins, p.offsetSet = n, true
	}
	return p, nil
}

func (p *faspayProvider) Name() string { return "faspay" }

// faspaySignature is sha1(md5(parts...)), md5 taken as its lowercase hex
// string (reproduces the vendor's worked example); output lowercase hex.
func faspaySignature(parts ...string) string {
	md := md5.Sum([]byte(strings.Join(parts, "")))
	sum := sha1.Sum([]byte(hex.EncodeToString(md[:])))
	return hex.EncodeToString(sum[:])
}

func (p *faspayProvider) creds() (string, string, error) {
	if p.cfg.APIKey == "" || p.cfg.SecretKey == "" {
		return "", "", fmt.Errorf("simplepay: faspay requires APIKey (merchant user_id) and SecretKey (merchant password)")
	}
	return p.cfg.APIKey, p.cfg.SecretKey, nil
}

func (p *faspayProvider) needMerchantID() error {
	if p.merchantID == "" {
		return fmt.Errorf("simplepay: faspay requires option merchant_id")
	}
	return nil
}

func (p *faspayProvider) debitURL(path string) (string, error) {
	if p.debitBase == "" {
		return "", fmt.Errorf("simplepay: faspay requires option debit_base_url (production hosts come from the Faspay merchant page)")
	}
	return p.debitBase + path, nil
}

// faspayVendorUnits converts rupiah into the unit of bill_total.
func faspayVendorUnits(unit faspayAmountUnit, rupiah int64) (int64, error) {
	if unit == faspayUnitHundredths {
		if rupiah > math.MaxInt64/faspayHundredths {
			return 0, fmt.Errorf("simplepay: faspay amount too large for the gateway's units")
		}
		return rupiah * faspayHundredths, nil
	}
	return rupiah, nil
}

// faspayRupiahFromVendor is the inverse; ok is false when not a whole rupiah
// or the unit is unset.
func faspayRupiahFromVendor(unit faspayAmountUnit, v int64) (int64, bool) {
	switch unit {
	case faspayUnitRupiah:
		return v, true
	case faspayUnitHundredths:
		if v%faspayHundredths == 0 {
			return v / faspayHundredths, true
		}
	}
	return 0, false
}

// faspayState maps payment_status_code to a normalized status; known is false
// for undocumented codes (5 = no bills found, 9 = unknown, others).
func faspayState(code string) (status string, known bool) {
	switch code {
	case "2":
		return "success", true
	case "3", "4", "8":
		return "failed", true
	case "7":
		return "expired", true
	case "0", "1":
		return "pending", true
	}
	return "pending", false
}

func faspayEventType(status string) string {
	switch status {
	case "success":
		return "payment.success"
	case "failed":
		return "payment.failed"
	case "expired":
		return "payment.expired"
	}
	return "payment.pending"
}

func faspaySplitRef(ref string) (trxID, billNo string, err error) {
	t, b, ok := strings.Cut(ref, ":")
	if !ok || t == "" || b == "" {
		return "", "", fmt.Errorf("simplepay: faspay status/cancel needs providerRef \"<trx_id>:<bill_no>\" (trx_id comes from the notification)")
	}
	return t, b, nil
}

// faspayStr reads a JSON value as a trimmed string (strings and numbers).
func faspayStr(m map[string]interface{}, key string) string {
	switch v := m[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func faspayEnsureOK(out map[string]interface{}, what string) error {
	if code := faspayStr(out, "response_code"); code != faspayResponseOK {
		return fmt.Errorf("simplepay: faspay %s was not accepted (response_code %q, response_desc %q)", what, code, faspayStr(out, "response_desc"))
	}
	return nil
}

func (p *faspayProvider) post(ctx context.Context, url string, body interface{}) (map[string]interface{}, error) {
	var out map[string]interface{}
	if err := doJSON(ctx, p.client, http.MethodPost, url, body, &out, nil, nil); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]interface{}{}
	}
	return out, nil
}

func (p *faspayProvider) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	if req.Currency != "" && req.Currency != CurrencyIDR {
		return nil, fmt.Errorf("simplepay: faspay only supports IDR")
	}
	if strings.TrimSpace(req.ReferenceID) == "" {
		return nil, fmt.Errorf("simplepay: faspay requires ReferenceID (bill_no)")
	}
	if req.Amount <= 0 {
		return nil, fmt.Errorf("simplepay: faspay amount must be > 0")
	}
	if req.PaymentMethod == PaymentMethodCard {
		return nil, fmt.Errorf("simplepay: %w: faspay credit-card API is not implemented (gated); route cards to stripe", ErrNotVerified)
	}
	userID, password, err := p.creds()
	if err != nil {
		return nil, err
	}
	if err := p.needMerchantID(); err != nil {
		return nil, err
	}
	if p.amountUnit == faspayUnitUnset {
		return nil, fmt.Errorf("simplepay: faspay requires option amount_unit (`rupiah` or `hundredths`): the docs do not state the unit of bill_total")
	}
	if !p.offsetSet {
		return nil, fmt.Errorf("simplepay: faspay requires option utc_offset_minutes: the docs do not state the zone of bill_date/bill_expired")
	}
	if p.xpressBase == "" {
		return nil, fmt.Errorf("simplepay: faspay requires BaseURL (production hosts come from the Faspay merchant page)")
	}
	if req.ExpiresIn <= 0 {
		return nil, fmt.Errorf("simplepay: faspay requires ExpiresIn (bill_expired is mandatory)")
	}
	name := strings.TrimSpace(req.CustomerName)
	email := strings.TrimSpace(req.CustomerEmail)
	phone := strings.TrimSpace(req.CustomerPhone)
	returnURL := strings.TrimSpace(req.SuccessURL)
	if name == "" || email == "" || phone == "" || returnURL == "" {
		return nil, fmt.Errorf("simplepay: faspay requires CustomerName, CustomerEmail, CustomerPhone and SuccessURL")
	}
	units, err := faspayVendorUnits(p.amountUnit, req.Amount)
	if err != nil {
		return nil, err
	}
	total := strconv.FormatInt(units, 10)

	zone := time.FixedZone("faspay", p.offsetMins*60)
	now := p.now()
	desc := truncate(req.Description, faspayMaxDesc)
	if desc == "" {
		desc = req.ReferenceID
	}
	custNo := req.ReferenceID
	if v := req.Metadata["cust_no"]; v != "" {
		custNo = v
	}
	body := map[string]interface{}{
		"merchant_id":  p.merchantID,
		"bill_no":      req.ReferenceID,
		"bill_date":    now.In(zone).Format(faspayDateLayout),
		"bill_expired": now.Add(req.ExpiresIn).In(zone).Format(faspayDateLayout),
		"bill_desc":    desc,
		"bill_total":   total,
		"cust_no":      custNo,
		"cust_name":    truncate(name, faspayMaxCustName),
		"return_url":   returnURL,
		"msisdn":       phone,
		"email":        email,
		"item":         []map[string]string{{"product": truncate(desc, 50), "qty": "1", "amount": total}},
		"signature":    faspaySignature(userID, password, req.ReferenceID, total),
	}
	if p.merchantName != "" {
		body["merchant"] = p.merchantName
	}
	if p.merchantLogo != "" {
		body["merchant_logo"] = p.merchantLogo
	}
	if ch := strings.TrimSpace(req.PaymentChannel); ch != "" {
		codes := []string{}
		for _, c := range strings.Split(ch, ",") {
			if c = strings.TrimSpace(c); c != "" {
				codes = append(codes, c)
			}
		}
		body["payment_channel"] = codes
	}

	out, err := p.post(ctx, p.xpressBase+faspayXpressPath, body)
	if err != nil {
		return nil, err
	}
	if err := faspayEnsureOK(out, "charge"); err != nil {
		return nil, err
	}
	redirect := faspayStr(out, "redirect_url")
	if redirect == "" {
		return nil, fmt.Errorf("simplepay: faspay response has no redirect_url")
	}
	return &ChargeResponse{
		Status:      "pending",
		Provider:    "faspay",
		ProviderRef: req.ReferenceID,
		PaymentURL:  redirect,
	}, nil
}

// GetPaymentStatus is the Debit "Inquiry Payment Status". providerRef is
// "<trx_id>:<bill_no>". The response carries no amount and its payment_date
// zone is undocumented, so Amount/PaidAt stay empty.
func (p *faspayProvider) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	trxID, billNo, err := faspaySplitRef(providerRef)
	if err != nil {
		return nil, err
	}
	userID, password, err := p.creds()
	if err != nil {
		return nil, err
	}
	if err := p.needMerchantID(); err != nil {
		return nil, err
	}
	url, err := p.debitURL(faspayInquiryPath)
	if err != nil {
		return nil, err
	}
	out, err := p.post(ctx, url, map[string]interface{}{
		"request":     "Inquiry Payment Status",
		"trx_id":      trxID,
		"merchant_id": p.merchantID,
		"bill_no":     billNo,
		"signature":   faspaySignature(userID, password, billNo),
	})
	if err != nil {
		return nil, err
	}
	if err := faspayEnsureOK(out, "status inquiry"); err != nil {
		return nil, err
	}
	code := faspayStr(out, "payment_status_code")
	if code == "5" {
		return nil, fmt.Errorf("simplepay: faspay: no bill found for this order (not found)")
	}
	status, known := faspayState(code)
	if !known && code != "9" {
		return nil, fmt.Errorf("simplepay: %w: faspay returned payment_status_code %q which the docs do not define", ErrNotVerified, code)
	}
	return &PaymentStatus{ProviderRef: providerRef, Status: status, Currency: CurrencyIDR}, nil
}

func (p *faspayProvider) Refund(context.Context, *RefundRequest) (*RefundResponse, error) {
	return nil, ErrNotSupported
}

// CancelPayment is the Debit "Cancel Transaction" (not possible once paid).
// providerRef is "<trx_id>:<bill_no>".
func (p *faspayProvider) CancelPayment(ctx context.Context, providerRef string) (*CancelResponse, error) {
	trxID, billNo, err := faspaySplitRef(providerRef)
	if err != nil {
		return nil, err
	}
	userID, password, err := p.creds()
	if err != nil {
		return nil, err
	}
	if err := p.needMerchantID(); err != nil {
		return nil, err
	}
	url, err := p.debitURL(faspayCancelPath)
	if err != nil {
		return nil, err
	}
	body := map[string]interface{}{
		"request":        "Canceling Payment",
		"trx_id":         trxID,
		"merchant_id":    p.merchantID,
		"bill_no":        billNo,
		"payment_cancel": faspayCancelReason,
		"signature":      faspaySignature(userID, password, billNo),
	}
	if p.merchantName != "" {
		body["merchant"] = p.merchantName
	}
	out, err := p.post(ctx, url, body)
	if err != nil {
		return nil, err
	}
	// Already expired: the vendor answers response_code 54 with payment_status_code 7.
	if faspayStr(out, "payment_status_code") == "7" {
		return &CancelResponse{Status: "expired"}, nil
	}
	if err := faspayEnsureOK(out, "cancel"); err != nil {
		return nil, err
	}
	return &CancelResponse{Status: "canceled"}, nil
}

func (p *faspayProvider) CreateCustomer(context.Context, *CustomerRequest) (*CustomerResponse, error) {
	return nil, ErrNotSupported
}

func (p *faspayProvider) CreatePaymentLink(context.Context, *ChargeRequest) (*ChargeResponse, error) {
	return nil, ErrNotSupported
}

// VerifyWebhook verifies a JSON payment notification. The signature argument,
// when non-empty, overrides the body "signature" field. Compared
// case-insensitively in constant time.
func (p *faspayProvider) VerifyWebhook(body []byte, signature string) (*WebhookEvent, error) {
	userID, password, err := p.creds()
	if err != nil {
		return nil, fmt.Errorf("simplepay: faspay webhook needs APIKey (user_id) and SecretKey (password)")
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("simplepay: faspay webhook: body is not valid JSON")
	}
	got := strings.TrimSpace(signature)
	if got == "" {
		got = faspayStr(payload, "signature")
	}
	billNo := faspayStr(payload, "bill_no")
	code := faspayStr(payload, "payment_status_code")
	expected := faspaySignature(userID, password, billNo, code)
	if got == "" || subtle.ConstantTimeCompare([]byte(expected), []byte(strings.ToLower(got))) != 1 {
		return nil, fmt.Errorf("simplepay: faspay webhook signature mismatch")
	}
	if billNo == "" || code == "" {
		return nil, fmt.Errorf("simplepay: faspay webhook: missing bill_no or payment_status_code")
	}
	status, _ := faspayState(code)
	trxID := faspayStr(payload, "trx_id")
	data := map[string]interface{}{
		"bill_no":             billNo,
		"trx_id":              trxID,
		"inquiry_ref":         trxID + ":" + billNo, // pass to GetPaymentStatus / CancelPayment
		"payment_status_code": code,
		"payment_status_desc": faspayStr(payload, "payment_status_desc"),
		"payment_channel":     faspayStr(payload, "payment_channel"),
		"payment_reff":        faspayStr(payload, "payment_reff"),
		"payment_date":        faspayStr(payload, "payment_date"),
		"bill_total":          payload["bill_total"],
		"status":              status,
		"subtype":             code,
		"event_id":            billNo + ":" + code,
		"currency":            string(CurrencyIDR),
	}
	if v, err := strconv.ParseInt(faspayStr(payload, "bill_total"), 10, 64); err == nil {
		if r, ok := faspayRupiahFromVendor(p.amountUnit, v); ok {
			data["amount"] = r
		}
	}
	return &WebhookEvent{Type: faspayEventType(status), ID: billNo, Data: data, Raw: body}, nil
}
