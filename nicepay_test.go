package simplepay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const (
	nicepayTestTS  = "20240101120000" // 05:00 UTC at +420
	nicepayTestRef = "TX1:02:150000:ref-1"
)

func nicepayTestProvider(t *testing.T, handler http.HandlerFunc, opts map[string]string) *nicepayProvider {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	options := map[string]string{
		"imid": "IMID01", "notify_url": "https://x.id/notify", "utc_offset_minutes": "420",
		"billing_city": "Jakarta", "billing_state": "DKI", "billing_post_cd": "12345", "billing_country": "ID",
	}
	for k, v := range opts {
		options[k] = v
	}
	p, err := newNicepay(ProviderConfig{Provider: "nicepay", APIKey: "mkey", BaseURL: srv.URL, Options: options}, srv.Client())
	if err != nil {
		t.Fatalf("newNicepay: %v", err)
	}
	np := p.(*nicepayProvider)
	np.now = func() time.Time { return time.Date(2024, 1, 1, 5, 0, 0, 0, time.UTC) }
	return np
}

func nicepayChargeReq() *ChargeRequest {
	return &ChargeRequest{
		Amount: 150000, Currency: CurrencyIDR, ReferenceID: "ref-1", Description: "Pro plan",
		CustomerName: "Budi", CustomerEmail: "b@x.id", CustomerPhone: "0812",
		PaymentMethod: PaymentMethodVirtualAccount, PaymentChannel: "BMRI",
		SuccessURL: "https://x.id/ok", ExpiresIn: time.Hour,
	}
}

func TestNicepayTokenVectors(t *testing.T) {
	// Independently computed with openssl sha256.
	if got := nicepayToken(nicepayTestTS, "IMID01", "ref-1", "150000", "mkey"); got != "386d6944f6fa766d87f62fab1d646f0895298ee80b270eb802ca03c6069c55ba" {
		t.Errorf("registration token = %s", got)
	}
	if got := nicepayToken("IMID01", "TX1", "150000", "mkey"); got != "2648c9fdaf57fecf58f580c8a4e7c59e0535f7f5b5733f21ef50a89d1fd9cad2" {
		t.Errorf("notification token = %s", got)
	}
	if got := nicepayToken(nicepayTestTS, "IMID01", "TX1", "150000", "mkey"); got != "d26c0d5f8edd7a128a72b7d9f05861a7b00c1c1a7cca17fdfd3603680dc8f920" {
		t.Errorf("cancel token = %s", got)
	}
}

func TestNicepayCharge(t *testing.T) {
	p := nicepayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/nicepay/redirect/v2/registration" {
			t.Errorf("path = %s", r.URL.Path)
		}
		var b map[string]interface{}
		json.NewDecoder(r.Body).Decode(&b)
		want := map[string]string{
			"timeStamp": nicepayTestTS, "iMid": "IMID01", "payMethod": "02", "currency": "IDR",
			"amt": "150000", "referenceNo": "ref-1", "bankCd": "BMRI",
			"merchantToken": "386d6944f6fa766d87f62fab1d646f0895298ee80b270eb802ca03c6069c55ba",
			"callBackUrl":   "https://x.id/ok", "dbProcessUrl": "https://x.id/notify",
			"paymentExpDt": "20240101", "paymentExpTm": "130000", "vacctValidDt": "20240101", "vacctValidTm": "130000",
			"billingCity": "Jakarta", "billingCountry": "ID",
		}
		for k, v := range want {
			if b[k] != v {
				t.Errorf("%s = %v, want %s", k, b[k], v)
			}
		}
		if cart, _ := b["cartData"].(string); !strings.Contains(cart, `"goods_amt":"150000"`) {
			t.Errorf("cartData = %v", b["cartData"])
		}
		w.Write([]byte(`{"resultCd":"0000","resultMsg":"SUCCESS","tXid":"TX1","paymentURL":"https://pay.nicepay.co.id/page"}`))
	}, nil)
	resp, err := p.Charge(context.Background(), nicepayChargeReq())
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if resp.Status != "pending" || resp.Provider != "nicepay" || resp.ProviderRef != nicepayTestRef || resp.PaymentURL != "https://pay.nicepay.co.id/page?tXid=TX1" {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestNicepayChargeMethods(t *testing.T) {
	cases := []struct {
		method  PaymentMethod
		pm      string
		extra   string
		wantKey string
	}{
		{PaymentMethodCard, "01", "instmntType", ""},
		{PaymentMethodEWallet, "05", "mitraCd", "OVOE"},
		{PaymentMethodQRIS, "08", "", ""},
	}
	for _, c := range cases {
		p := nicepayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
			var b map[string]interface{}
			json.NewDecoder(r.Body).Decode(&b)
			if b["payMethod"] != c.pm {
				t.Errorf("payMethod = %v, want %s", b["payMethod"], c.pm)
			}
			if c.extra != "" {
				if _, ok := b[c.extra]; !ok {
					t.Errorf("%s missing: %v", c.extra, b)
				}
			}
			if _, ok := b["vacctValidDt"]; ok {
				t.Error("vacct fields are VA-only")
			}
			w.Write([]byte(`{"resultCd":"0000","tXid":"TX1","paymentURL":"https://p"}`))
		}, nil)
		r := nicepayChargeReq()
		r.PaymentMethod = c.method
		r.PaymentChannel = c.wantKey
		if _, err := p.Charge(context.Background(), r); err != nil {
			t.Errorf("%s: %v", c.method, err)
		}
	}
}

func TestNicepayChargeRejections(t *testing.T) {
	never := func(w http.ResponseWriter, r *http.Request) { t.Errorf("must not call vendor") }
	ctx := context.Background()
	p := nicepayTestProvider(t, never, nil)
	r := nicepayChargeReq()
	r.Currency = CurrencyUSD
	if _, err := p.Charge(ctx, r); err == nil {
		t.Error("non-IDR must fail")
	}
	r = nicepayChargeReq()
	r.ExpiresIn = 0
	if _, err := p.Charge(ctx, r); err == nil {
		t.Error("expires_in required")
	}
	r = nicepayChargeReq()
	r.CustomerPhone = ""
	if _, err := p.Charge(ctx, r); err == nil {
		t.Error("phone required")
	}
	for _, missing := range []string{"imid", "notify_url", "utc_offset_minutes", "billing_city"} {
		p = nicepayTestProvider(t, never, map[string]string{missing: ""})
		if _, err := p.Charge(ctx, nicepayChargeReq()); err == nil || !strings.Contains(err.Error(), missing) {
			t.Errorf("missing %s: err = %v", missing, err)
		}
	}
	// Metadata overrides the billing option.
	p = nicepayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var b map[string]interface{}
		json.NewDecoder(r.Body).Decode(&b)
		if b["billingCity"] != "Bandung" {
			t.Errorf("billingCity = %v", b["billingCity"])
		}
		w.Write([]byte(`{"resultCd":"0000","tXid":"TX1","paymentURL":"https://p"}`))
	}, nil)
	r = nicepayChargeReq()
	r.Metadata = map[string]string{"billing_city": "Bandung"}
	if _, err := p.Charge(ctx, r); err != nil {
		t.Fatal(err)
	}
	// Production has no default host; bad offset fails at construction.
	prod, err := newNicepay(ProviderConfig{APIKey: "k", Options: map[string]string{"imid": "I", "notify_url": "u", "utc_offset_minutes": "0", "billing_city": "a", "billing_state": "b", "billing_post_cd": "c", "billing_country": "d"}}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prod.Charge(ctx, nicepayChargeReq()); err == nil || !strings.Contains(err.Error(), "BaseURL") {
		t.Errorf("prod base err = %v", err)
	}
	if _, err := newNicepay(ProviderConfig{Options: map[string]string{"utc_offset_minutes": "x"}}, nil); err == nil {
		t.Error("bad offset must fail at construction")
	}
	sb, _ := newNicepay(ProviderConfig{Sandbox: true}, nil)
	if sb.(*nicepayProvider).base != "https://dev-services.nicepay.co.id" {
		t.Error("sandbox default host")
	}
	// Vendor rejection.
	p = nicepayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"resultCd":"2001","resultMsg":"bad"}`))
	}, nil)
	if _, err := p.Charge(ctx, nicepayChargeReq()); err == nil {
		t.Error("non-0000 must fail")
	}
}

func nicepayInquiry(t *testing.T, payMethod, status, result string) (*PaymentStatus, error) {
	t.Helper()
	p := nicepayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/nicepay/direct/v2/inquiry" {
			t.Errorf("path = %s", r.URL.Path)
		}
		var b map[string]interface{}
		json.NewDecoder(r.Body).Decode(&b)
		if b["tXid"] != "TX1" || b["referenceNo"] != "ref-1" || b["amt"] != "150000" ||
			b["merchantToken"] != "386d6944f6fa766d87f62fab1d646f0895298ee80b270eb802ca03c6069c55ba" {
			t.Errorf("inquiry body = %v", b)
		}
		w.Write([]byte(`{"resultCd":"` + result + `","payMethod":"` + payMethod + `","status":"` + status + `","amt":"150000"}`))
	}, nil)
	return p.GetPaymentStatus(context.Background(), nicepayTestRef)
}

func TestNicepayStatusMapping(t *testing.T) {
	cases := []struct{ pm, st, want string }{
		{"01", "0", "success"}, {"01", "1", "failed"}, {"01", "2", "failed"}, {"01", "8", "failed"}, {"01", "9", "pending"},
		{"02", "0", "success"}, {"02", "1", "failed"}, {"02", "3", "pending"}, {"02", "4", "expired"},
		{"03", "0", "success"}, {"03", "3", "pending"}, {"03", "5", "pending"}, {"03", "4", "expired"},
		{"04", "0", "success"}, {"04", "1", "failed"}, {"04", "3", "pending"}, {"04", "9", "pending"},
		{"05", "0", "success"}, {"05", "1", "failed"}, {"05", "2", "failed"}, {"05", "8", "failed"},
		{"05", "3", "pending"}, {"05", "4", "pending"}, {"05", "9", "pending"}, {"05", "5", "expired"},
		{"06", "0", "success"}, {"06", "1", "failed"}, {"06", "2", "failed"}, {"06", "8", "failed"}, {"06", "3", "pending"}, {"06", "9", "pending"},
		{"08", "0", "success"}, {"08", "2", "failed"}, {"08", "6", "failed"}, {"08", "3", "pending"}, {"08", "5", "expired"},
	}
	for _, c := range cases {
		st, err := nicepayInquiry(t, c.pm, c.st, "0000")
		if err != nil {
			t.Fatalf("%s/%s: %v", c.pm, c.st, err)
		}
		if st.Status != c.want || st.Amount != 150000 || st.Currency != CurrencyIDR || st.PaidAt != nil {
			t.Errorf("%s/%s -> %+v, want %s", c.pm, c.st, st, c.want)
		}
	}
}

func TestNicepayStatusFailClosed(t *testing.T) {
	for _, c := range [][2]string{{"02", "7"}, {"09", "0"}, {"01", "5"}, {"08", "1"}} {
		if _, err := nicepayInquiry(t, c[0], c[1], "0000"); !errors.Is(err, ErrNotVerified) {
			t.Errorf("%v err = %v, want ErrNotVerified", c, err)
		}
	}
	if st, err := nicepayInquiry(t, "02", "0", "9612"); err != nil || st.Status != "expired" {
		t.Errorf("9612 = %+v, %v", st, err)
	}
	if _, err := nicepayInquiry(t, "02", "0", "2001"); err == nil || errors.Is(err, ErrNotVerified) {
		t.Errorf("other resultCd err = %v", err)
	}
	p := nicepayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	if _, err := p.GetPaymentStatus(context.Background(), "TX1"); err == nil {
		t.Error("malformed ref must fail")
	}
}

func TestNicepayCancel(t *testing.T) {
	var cancelled bool
	handler := func(inquiryStatus string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/nicepay/direct/v2/inquiry":
				w.Write([]byte(`{"resultCd":"0000","payMethod":"02","status":"` + inquiryStatus + `","amt":"150000"}`))
			case "/nicepay/direct/v2/cancel":
				cancelled = true
				var b map[string]interface{}
				json.NewDecoder(r.Body).Decode(&b)
				if b["tXid"] != "TX1" || b["payMethod"] != "02" || b["cancelType"] != "1" || b["amt"] != "150000" ||
					b["merchantToken"] != "d26c0d5f8edd7a128a72b7d9f05861a7b00c1c1a7cca17fdfd3603680dc8f920" {
					t.Errorf("cancel body = %v", b)
				}
				w.Write([]byte(`{"resultCd":"0000"}`))
			}
		}
	}
	ctx := context.Background()
	res, err := nicepayTestProvider(t, handler("3"), nil).CancelPayment(ctx, nicepayTestRef)
	if err != nil || res.Status != "canceled" || !cancelled {
		t.Fatalf("pending cancel = %+v, %v", res, err)
	}
	cancelled = false
	if res, err := nicepayTestProvider(t, handler("4"), nil).CancelPayment(ctx, nicepayTestRef); err != nil || res.Status != "expired" || cancelled {
		t.Fatalf("expired cancel = %+v, %v cancelled=%v", res, err, cancelled)
	}
	// Paid: cancelling would be a refund; refuse without calling cancel.
	if _, err := nicepayTestProvider(t, handler("0"), nil).CancelPayment(ctx, nicepayTestRef); err == nil || cancelled {
		t.Fatalf("paid cancel must be refused (err=%v cancelled=%v)", err, cancelled)
	}
}

func TestNicepayUnsupported(t *testing.T) {
	p := nicepayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	ctx := context.Background()
	if _, err := p.Refund(ctx, &RefundRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("refund: %v", err)
	}
	if _, err := p.CreateCustomer(ctx, &CustomerRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("customer: %v", err)
	}
	if _, err := p.CreatePaymentLink(ctx, &ChargeRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("link: %v", err)
	}
}

const nicepayNotifToken = "2648c9fdaf57fecf58f580c8a4e7c59e0535f7f5b5733f21ef50a89d1fd9cad2"

func TestNicepayWebhookAlwaysPending(t *testing.T) {
	p := nicepayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	form := url.Values{"tXid": {"TX1"}, "referenceNo": {"ref-1"}, "payMethod": {"02"}, "amt": {"150000"}, "status": {"0"},
		"matchCl": {"0"}, "bankCd": {"BMRI"}, "vacctNo": {"123"}, "merchantToken": {nicepayNotifToken}}
	for _, body := range [][]byte{
		[]byte(form.Encode()),
		[]byte(`{"tXid":"TX1","referenceNo":"ref-1","payMethod":"02","amt":150000,"status":"0","matchCl":"0","bankCd":"BMRI","vacctNo":"123","merchantToken":"` + strings.ToUpper(nicepayNotifToken) + `"}`),
	} {
		ev, err := p.VerifyWebhook(body, "")
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		if ev.Type != "payment.pending" || ev.Data["needs_inquiry"] != true || ev.Data["subtype"] != "deposit" ||
			ev.ID != nicepayTestRef || ev.Data["event_id"] != "TX1:0" || ev.Data["amount"] != int64(150000) || ev.Data["vacctNo"] != "123" {
			t.Fatalf("event = %+v", ev)
		}
	}
	// Reversal and unknown statuses are still pending.
	for status, sub := range map[string]string{"1": "reversal", "7": "7"} {
		body := url.Values{"tXid": {"TX1"}, "amt": {"150000"}, "status": {status}, "merchantToken": {nicepayNotifToken}}
		ev, err := p.VerifyWebhook([]byte(body.Encode()), "")
		if err != nil || ev.Type != "payment.pending" || ev.Data["needs_inquiry"] != true || ev.Data["subtype"] != sub {
			t.Errorf("status %s: %+v %v", status, ev, err)
		}
	}
	// Signature argument overrides the body token.
	body := url.Values{"tXid": {"TX1"}, "amt": {"150000"}, "status": {"0"}, "merchantToken": {"bogus"}}
	if _, err := p.VerifyWebhook([]byte(body.Encode()), nicepayNotifToken); err != nil {
		t.Errorf("argument token: %v", err)
	}
}

func TestNicepayWebhookFailClosed(t *testing.T) {
	p := nicepayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	good := url.Values{"tXid": {"TX1"}, "amt": {"150000"}, "status": {"0"}, "merchantToken": {nicepayNotifToken}}
	if _, err := p.VerifyWebhook([]byte(good.Encode()), ""); err != nil {
		t.Fatal(err)
	}
	bad := url.Values{"tXid": {"TX1"}, "amt": {"150001"}, "status": {"0"}, "merchantToken": {nicepayNotifToken}}
	for name, body := range map[string]string{
		"tampered amt": bad.Encode(),
		"no token":     "tXid=TX1&amt=150000&status=0",
		"no tXid":      "amt=150000&status=0&merchantToken=" + nicepayNotifToken,
		"bad json":     `{"tXid":`,
	} {
		if _, err := p.VerifyWebhook([]byte(body), ""); err == nil {
			t.Errorf("%s must fail", name)
		}
	}
	// Without imid the webhook cannot be verified: fail closed.
	np := nicepayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {}, map[string]string{"imid": ""})
	if _, err := np.VerifyWebhook([]byte(good.Encode()), ""); err == nil {
		t.Error("missing imid must fail")
	}
}

func TestNicepayRegistered(t *testing.T) {
	c, err := New(Config{Provider: "nicepay", APIKey: "k", Sandbox: true})
	if err != nil || c.ProviderName() != "nicepay" {
		t.Fatalf("New: %v", err)
	}
}
