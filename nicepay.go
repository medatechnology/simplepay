package simplepay

import (
	"context"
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

// nicepayProvider implements Provider over Nicepay API Checkout v2 (non-SNAP):
// registration POST /nicepay/redirect/v2/registration, inquiry POST
// /nicepay/direct/v2/inquiry, cancel POST /nicepay/direct/v2/cancel. SNAP is
// NOT implemented (gated).
//
// Config mapping: APIKey = merchantKey. Options: imid, notify_url
// (dbProcessUrl), callback_url (fallback for SuccessURL), utc_offset_minutes
// (no default: the docs do not state the zone) and billing_city,
// billing_state, billing_post_cd, billing_country (+ optional billing_addr);
// a same-named ChargeRequest.Metadata entry overrides the option. Production:
// set BaseURL (no default). Sandbox defaults to the dev-services host.
//
// providerRef = "<tXid>:<payMethod>:<amt>:<referenceNo>".
//
// Webhooks are authenticated but NEVER reported as success: the event is
// always payment.pending with Data["needs_inquiry"] = true; call
// GetPaymentStatus(event.ID). IDR only. Live behaviour is UNVERIFIED.
func init() {
	Register("nicepay", newNicepay)
}

const (
	nicepayBaseDev          = "https://dev-services.nicepay.co.id"
	nicepayRegistrationPath = "/nicepay/redirect/v2/registration"
	nicepayInquiryPath      = "/nicepay/direct/v2/inquiry"
	nicepayCancelPath       = "/nicepay/direct/v2/cancel"
	nicepayResultOK         = "0000"
	nicepayResultExpired    = "9612"
	nicepayCancelFull       = "1"
	nicepayCancelMsg        = "Canceled by merchant"
	nicepayMaxGoodsName     = 100
	nicepayMaxName          = 100
	nicepayPMCard           = "01"
	nicepayPMVA             = "02"
	nicepayPMEWallet        = "05"
	nicepayPMQRIS           = "08"
)

type nicepayProvider struct {
	cfg        ProviderConfig
	base       string
	options    map[string]string
	offsetMins int
	offsetSet  bool
	client     *http.Client
	now        func() time.Time
}

func newNicepay(cfg ProviderConfig, httpClient *http.Client) (Provider, error) {
	p := &nicepayProvider{
		cfg:     cfg,
		base:    cfg.BaseURL,
		options: map[string]string{},
		client:  httpClient,
		now:     time.Now,
	}
	if p.base == "" && cfg.Sandbox {
		p.base = nicepayBaseDev
	}
	for k, v := range cfg.Options {
		if v = strings.TrimSpace(v); v != "" {
			p.options[k] = v
		}
	}
	if v := p.options["utc_offset_minutes"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("simplepay: nicepay option utc_offset_minutes must be an integer")
		}
		p.offsetMins, p.offsetSet = n, true
	}
	return p, nil
}

func (p *nicepayProvider) Name() string { return "nicepay" }

// nicepayToken is lowercase-hex SHA256 over the concatenated parts.
func nicepayToken(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(sum[:])
}

func (p *nicepayProvider) key() (string, error) {
	if p.cfg.APIKey == "" {
		return "", fmt.Errorf("simplepay: nicepay requires APIKey (merchantKey)")
	}
	return p.cfg.APIKey, nil
}

func (p *nicepayProvider) opt(k string) (string, error) {
	v, ok := p.options[k]
	if !ok {
		return "", fmt.Errorf("simplepay: nicepay requires option %s", k)
	}
	return v, nil
}

func (p *nicepayProvider) url(path string) (string, error) {
	if p.base == "" {
		return "", fmt.Errorf("simplepay: nicepay requires BaseURL outside sandbox (set the production host from your Nicepay onboarding)")
	}
	return p.base + path, nil
}

func (p *nicepayProvider) zone() (*time.Location, error) {
	if !p.offsetSet {
		return nil, fmt.Errorf("simplepay: nicepay requires option utc_offset_minutes: the docs do not state the zone of timeStamp")
	}
	return time.FixedZone("nicepay", p.offsetMins*60), nil
}

func (p *nicepayProvider) timestamp() (string, error) {
	z, err := p.zone()
	if err != nil {
		return "", err
	}
	return p.now().In(z).Format("20060102150405"), nil
}

func (p *nicepayProvider) post(ctx context.Context, path string, body interface{}) (map[string]interface{}, error) {
	u, err := p.url(path)
	if err != nil {
		return nil, err
	}
	var out map[string]interface{}
	if err := doJSON(ctx, p.client, http.MethodPost, u, body, &out, nil, nil); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]interface{}{}
	}
	return out, nil
}

// billing returns a billing field: metadata entry wins over the option.
func (p *nicepayProvider) billing(req *ChargeRequest, k string) (string, error) {
	if v := req.Metadata[k]; v != "" {
		return v, nil
	}
	return p.opt(k)
}

func nicepayStr(m map[string]interface{}, key string) string {
	switch v := m[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func nicepayRejected(out map[string]interface{}, what string) error {
	return fmt.Errorf("simplepay: nicepay %s was not accepted (resultCd %q, resultMsg %q)", what, nicepayStr(out, "resultCd"), nicepayStr(out, "resultMsg"))
}

func nicepayMakeRef(tx, payMethod, amt, reference string) string {
	return tx + ":" + payMethod + ":" + amt + ":" + reference
}

// nicepaySplitRef splits "<tXid>:<payMethod>:<amt>:<referenceNo>" (the
// reference may itself contain ':').
func nicepaySplitRef(ref string) (tx, payMethod, amt, reference string, err error) {
	parts := strings.SplitN(ref, ":", 4)
	if len(parts) != 4 || parts[0] == "" || parts[2] == "" || parts[3] == "" {
		return "", "", "", "", fmt.Errorf("simplepay: nicepay providerRef must be \"<tXid>:<payMethod>:<amt>:<referenceNo>\" (as returned by charge)")
	}
	return parts[0], parts[1], parts[2], parts[3], nil
}

// nicepayState maps the documented (payMethod, status) pairs of Status
// Inquiry; ok is false for undocumented pairs.
func nicepayState(payMethod, status string) (string, bool) {
	const (
		s = "success"
		f = "failed"
		w = "pending"
		x = "expired"
	)
	table := map[string]map[string]string{
		"01": {"0": s, "1": f, "2": f, "8": f, "9": w},
		"02": {"0": s, "1": f, "3": w, "4": x},
		"03": {"0": s, "3": w, "5": w, "4": x},
		"04": {"0": s, "1": f, "3": w, "9": w},
		"05": {"0": s, "1": f, "2": f, "8": f, "3": w, "4": w, "9": w, "5": x},
		"06": {"0": s, "1": f, "2": f, "8": f, "3": w, "9": w},
		"08": {"0": s, "2": f, "6": f, "3": w, "5": x},
	}
	v, ok := table[payMethod][status]
	return v, ok
}

func (p *nicepayProvider) registrationBody(req *ChargeRequest) (map[string]interface{}, error) {
	imid, err := p.opt("imid")
	if err != nil {
		return nil, err
	}
	key, err := p.key()
	if err != nil {
		return nil, err
	}
	zone, err := p.zone()
	if err != nil {
		return nil, err
	}
	if req.ExpiresIn <= 0 {
		return nil, fmt.Errorf("simplepay: nicepay requires ExpiresIn (paymentExpDt/Tm are mandatory)")
	}
	callback := strings.TrimSpace(req.SuccessURL)
	if callback == "" {
		if callback, err = p.opt("callback_url"); err != nil {
			return nil, err
		}
	}
	name := strings.TrimSpace(req.CustomerName)
	email := strings.TrimSpace(req.CustomerEmail)
	phone := strings.TrimSpace(req.CustomerPhone)
	if name == "" || email == "" || phone == "" {
		return nil, fmt.Errorf("simplepay: nicepay requires CustomerName, CustomerEmail and CustomerPhone")
	}
	var payMethod, channelKey string
	switch req.PaymentMethod {
	case PaymentMethodCard:
		payMethod = nicepayPMCard
	case PaymentMethodVirtualAccount:
		payMethod, channelKey = nicepayPMVA, "bankCd"
	case PaymentMethodEWallet:
		payMethod, channelKey = nicepayPMEWallet, "mitraCd"
	case PaymentMethodQRIS:
		payMethod = nicepayPMQRIS
	default:
		return nil, fmt.Errorf("simplepay: nicepay unsupported payment method %q", req.PaymentMethod)
	}
	notify, err := p.opt("notify_url")
	if err != nil {
		return nil, err
	}
	billing := map[string]string{}
	for _, k := range []string{"billing_city", "billing_state", "billing_post_cd", "billing_country"} {
		if billing[k], err = p.billing(req, k); err != nil {
			return nil, err
		}
	}

	amt := strconv.FormatInt(req.Amount, 10)
	now := p.now()
	expiry := now.Add(req.ExpiresIn).In(zone)
	expDate := expiry.Format("20060102")
	expTime := expiry.Format("150405")
	ts := now.In(zone).Format("20060102150405")
	goods := truncate(req.Description, nicepayMaxGoodsName)
	if goods == "" {
		goods = req.ReferenceID
	}
	cart, err := json.Marshal(map[string]interface{}{"count": "1", "item": []map[string]string{{
		"goods_id":       req.ReferenceID,
		"goods_detail":   goods,
		"goods_name":     goods,
		"goods_amt":      amt,
		"goods_quantity": "1",
	}}})
	if err != nil {
		return nil, fmt.Errorf("simplepay: nicepay encode cartData: %w", err)
	}
	body := map[string]interface{}{
		"timeStamp":      ts,
		"iMid":           imid,
		"payMethod":      payMethod,
		"currency":       string(CurrencyIDR),
		"amt":            amt,
		"referenceNo":    req.ReferenceID,
		"merchantToken":  nicepayToken(ts, imid, req.ReferenceID, amt, key),
		"callBackUrl":    callback,
		"dbProcessUrl":   notify,
		"goodsNm":        goods,
		"description":    goods,
		"billingNm":      truncate(name, nicepayMaxName),
		"billingPhone":   phone,
		"billingEmail":   email,
		"billingCity":    billing["billing_city"],
		"billingState":   billing["billing_state"],
		"billingPostCd":  billing["billing_post_cd"],
		"billingCountry": billing["billing_country"],
		"cartData":       string(cart),
		"paymentExpDt":   expDate,
		"paymentExpTm":   expTime,
	}
	addr := req.Metadata["billing_addr"]
	if addr == "" {
		addr = p.options["billing_addr"]
	}
	if addr != "" {
		body["billingAddr"] = addr
	}
	if payMethod == nicepayPMVA {
		body["vacctValidDt"] = expDate
		body["vacctValidTm"] = expTime
	}
	if payMethod == nicepayPMCard {
		// Required for credit card per the registration table; 1/1 = full payment.
		body["instmntType"] = "1"
		body["instmntMon"] = "1"
		body["recurrOpt"] = "2"
	}
	if c := strings.TrimSpace(req.PaymentChannel); channelKey != "" && c != "" {
		body[channelKey] = c
	}
	return body, nil
}

func (p *nicepayProvider) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	if req.Currency != "" && req.Currency != CurrencyIDR {
		return nil, fmt.Errorf("simplepay: nicepay only supports IDR")
	}
	if strings.TrimSpace(req.ReferenceID) == "" {
		return nil, fmt.Errorf("simplepay: nicepay requires ReferenceID (referenceNo)")
	}
	if req.Amount <= 0 {
		return nil, fmt.Errorf("simplepay: nicepay amount must be > 0")
	}
	body, err := p.registrationBody(req)
	if err != nil {
		return nil, err
	}
	out, err := p.post(ctx, nicepayRegistrationPath, body)
	if err != nil {
		return nil, err
	}
	if nicepayStr(out, "resultCd") != nicepayResultOK {
		return nil, nicepayRejected(out, "registration")
	}
	tx, payURL := nicepayStr(out, "tXid"), nicepayStr(out, "paymentURL")
	if tx == "" || payURL == "" {
		return nil, fmt.Errorf("simplepay: nicepay response has no tXid/paymentURL")
	}
	return &ChargeResponse{
		Status:      "pending",
		Provider:    "nicepay",
		ProviderRef: nicepayMakeRef(tx, body["payMethod"].(string), body["amt"].(string), req.ReferenceID),
		// The vendor: payment page = paymentURL + "?tXid=" + tXid.
		PaymentURL: payURL + "?tXid=" + url.QueryEscape(tx),
	}, nil
}

func (p *nicepayProvider) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	tx, _, amt, reference, err := nicepaySplitRef(providerRef)
	if err != nil {
		return nil, err
	}
	imid, err := p.opt("imid")
	if err != nil {
		return nil, err
	}
	key, err := p.key()
	if err != nil {
		return nil, err
	}
	ts, err := p.timestamp()
	if err != nil {
		return nil, err
	}
	out, err := p.post(ctx, nicepayInquiryPath, map[string]interface{}{
		"timeStamp":     ts,
		"tXid":          tx,
		"iMid":          imid,
		"referenceNo":   reference,
		"amt":           amt,
		"merchantToken": nicepayToken(ts, imid, reference, amt, key),
	})
	if err != nil {
		return nil, err
	}
	var status string
	switch result := nicepayStr(out, "resultCd"); result {
	case nicepayResultExpired:
		status = "expired"
	case nicepayResultOK:
		pm, st := nicepayStr(out, "payMethod"), nicepayStr(out, "status")
		var ok bool
		if status, ok = nicepayState(pm, st); !ok {
			return nil, fmt.Errorf("simplepay: %w: nicepay returned payMethod %q / status %q which the docs do not define", ErrNotVerified, pm, st)
		}
	default:
		return nil, nicepayRejected(out, "status inquiry")
	}
	res := &PaymentStatus{ProviderRef: providerRef, Status: status, Currency: CurrencyIDR}
	// transDt/transTm have an undocumented zone, so no PaidAt.
	if v, err := strconv.ParseInt(nicepayStr(out, "amt"), 10, 64); err == nil {
		res.Amount = v
	}
	return res, nil
}

func (p *nicepayProvider) Refund(context.Context, *RefundRequest) (*RefundResponse, error) {
	return nil, ErrNotSupported
}

// CancelPayment cancels a still-pending payment only (inquiry first): the
// vendor's cancel on a paid transaction is a refund, which is not exposed.
func (p *nicepayProvider) CancelPayment(ctx context.Context, providerRef string) (*CancelResponse, error) {
	tx, payMethod, amt, _, err := nicepaySplitRef(providerRef)
	if err != nil {
		return nil, err
	}
	st, err := p.GetPaymentStatus(ctx, providerRef)
	if err != nil {
		return nil, err
	}
	switch st.Status {
	case "pending":
	case "expired":
		return &CancelResponse{Status: "expired"}, nil
	default:
		return nil, fmt.Errorf("simplepay: nicepay payment is no longer pending; cancelling it would refund it (refund is not supported)")
	}
	imid, err := p.opt("imid")
	if err != nil {
		return nil, err
	}
	key, err := p.key()
	if err != nil {
		return nil, err
	}
	ts, err := p.timestamp()
	if err != nil {
		return nil, err
	}
	out, err := p.post(ctx, nicepayCancelPath, map[string]interface{}{
		"timeStamp":     ts,
		"iMid":          imid,
		"tXid":          tx,
		"payMethod":     payMethod,
		"cancelType":    nicepayCancelFull,
		"amt":           amt,
		"cancelMsg":     nicepayCancelMsg,
		"merchantToken": nicepayToken(ts, imid, tx, amt, key),
	})
	if err != nil {
		return nil, err
	}
	if nicepayStr(out, "resultCd") != nicepayResultOK {
		return nil, nicepayRejected(out, "cancel")
	}
	return &CancelResponse{Status: "canceled"}, nil
}

func (p *nicepayProvider) CreateCustomer(context.Context, *CustomerRequest) (*CustomerResponse, error) {
	return nil, ErrNotSupported
}

func (p *nicepayProvider) CreatePaymentLink(context.Context, *ChargeRequest) (*ChargeResponse, error) {
	return nil, ErrNotSupported
}

// nicepayParseFields parses a notification body: a JSON object (values
// stringified) or application/x-www-form-urlencoded.
func nicepayParseFields(body []byte) (map[string]string, error) {
	text := strings.TrimSpace(string(body))
	fields := map[string]string{}
	if strings.HasPrefix(text, "{") {
		var obj map[string]interface{}
		if err := json.Unmarshal([]byte(text), &obj); err != nil {
			return nil, fmt.Errorf("simplepay: nicepay webhook: body is not valid JSON")
		}
		for k, v := range obj {
			switch t := v.(type) {
			case string:
				fields[k] = t
			case nil:
				fields[k] = ""
			case float64:
				fields[k] = strconv.FormatFloat(t, 'f', -1, 64)
			default:
				raw, _ := json.Marshal(t)
				fields[k] = string(raw)
			}
		}
		return fields, nil
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, fmt.Errorf("simplepay: nicepay webhook: body is not valid form data")
	}
	for k := range values {
		fields[k] = values.Get(k)
	}
	return fields, nil
}

// VerifyWebhook authenticates a dbProcessUrl notification (form or JSON). The
// signature argument, when non-empty, overrides the body merchantToken. The
// event is ALWAYS payment.pending with Data["needs_inquiry"] = true; success
// is only ever reported by GetPaymentStatus.
func (p *nicepayProvider) VerifyWebhook(body []byte, signature string) (*WebhookEvent, error) {
	key, kerr := p.key()
	imid, ierr := p.opt("imid")
	if kerr != nil || ierr != nil {
		return nil, fmt.Errorf("simplepay: nicepay webhook needs APIKey (merchantKey) and option imid")
	}
	f, err := nicepayParseFields(body)
	if err != nil {
		return nil, err
	}
	got := strings.TrimSpace(signature)
	if got == "" {
		got = strings.TrimSpace(f["merchantToken"])
	}
	expected := nicepayToken(imid, f["tXid"], f["amt"], key)
	if f["tXid"] == "" || got == "" || subtle.ConstantTimeCompare([]byte(expected), []byte(strings.ToLower(got))) != 1 {
		return nil, fmt.Errorf("simplepay: nicepay webhook token mismatch")
	}
	tx, amt, status := f["tXid"], f["amt"], f["status"]
	subtype := status
	switch status {
	case "0":
		subtype = "deposit"
	case "1":
		subtype = "reversal"
	}
	data := map[string]interface{}{
		"needs_inquiry": true,
		"tXid":          tx,
		"referenceNo":   f["referenceNo"],
		"payMethod":     f["payMethod"],
		"status":        status,
		"matchCl":       f["matchCl"],
		"bankCd":        f["bankCd"],
		"vacctNo":       f["vacctNo"],
		"subtype":       subtype,
		"event_id":      tx + ":" + status,
		"currency":      string(CurrencyIDR),
	}
	if v, err := strconv.ParseInt(amt, 10, 64); err == nil {
		data["amount"] = v
	}
	return &WebhookEvent{
		// Never success from a notification alone: re-check with Status Inquiry.
		Type: "payment.pending",
		ID:   nicepayMakeRef(tx, f["payMethod"], amt, f["referenceNo"]),
		Data: data,
		Raw:  body,
	}, nil
}
