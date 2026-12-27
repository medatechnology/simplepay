package simplepay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func faspayTestProvider(t *testing.T, handler http.HandlerFunc, opts map[string]string) *faspayProvider {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	options := map[string]string{
		"merchant_id":        "31000",
		"debit_base_url":     srv.URL,
		"amount_unit":        "rupiah",
		"utc_offset_minutes": "420",
	}
	for k, v := range opts {
		options[k] = v
	}
	p, err := newFaspay(ProviderConfig{Provider: "faspay", APIKey: "u1", SecretKey: "pw1", BaseURL: srv.URL, Options: options}, srv.Client())
	if err != nil {
		t.Fatalf("newFaspay: %v", err)
	}
	fp := p.(*faspayProvider)
	fp.now = func() time.Time { return time.Date(2024, 1, 1, 5, 0, 0, 0, time.UTC) }
	return fp
}

func faspayChargeReq() *ChargeRequest {
	return &ChargeRequest{
		Amount: 15000, Currency: CurrencyIDR, ReferenceID: "INV-1", Description: "Pro plan",
		CustomerName: "Budi", CustomerEmail: "b@x.id", CustomerPhone: "0812",
		PaymentMethod: PaymentMethodVirtualAccount, PaymentChannel: "402, 701",
		SuccessURL: "https://x.id/ok", ExpiresIn: time.Hour,
	}
}

func TestFaspaySignatureVectors(t *testing.T) {
	// Vendor worked example (docs.faspay.co.id).
	if got := faspaySignature("bot31000", "1p@ssw0rd", "310001zx"); got != "e0ba1b2dc29ab4cb4221df092f44b1c4e6f45c63" {
		t.Fatalf("vendor vector = %s", got)
	}
	// Independently computed with openssl md5 | sha1.
	if got := faspaySignature("u1", "pw1", "INV-1"); got != "758ae76805754aa2257954622fd1cf2effcc814d" {
		t.Fatalf("inquiry sig = %s", got)
	}
	if got := faspaySignature("u1", "pw1", "INV-1", "15000"); got != "7e9e786248c9aa51937cdcad2cbe106e45634959" {
		t.Fatalf("create sig = %s", got)
	}
	if got := faspaySignature("u1", "pw1", "INV-1", "2"); got != "f13ab21fd611ae01dbcfe6501d1d4e976161e282" {
		t.Fatalf("notification sig = %s", got)
	}
}

func TestFaspayCharge(t *testing.T) {
	p := faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v4/post" || r.Method != http.MethodPost {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		var b map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"merchant_id": "31000", "bill_no": "INV-1", "bill_total": "15000",
			"bill_date": "2024-01-01 12:00:00", "bill_expired": "2024-01-01 13:00:00",
			"cust_no": "INV-1", "cust_name": "Budi", "return_url": "https://x.id/ok",
			"msisdn": "0812", "email": "b@x.id",
			"signature": faspaySignature("u1", "pw1", "INV-1", "15000"),
		}
		for k, v := range want {
			if b[k] != v {
				t.Errorf("%s = %v, want %s", k, b[k], v)
			}
		}
		if ch, _ := b["payment_channel"].([]interface{}); len(ch) != 2 || ch[0] != "402" || ch[1] != "701" {
			t.Errorf("payment_channel = %v", b["payment_channel"])
		}
		w.Write([]byte(`{"response_code":"00","response_desc":"Success","redirect_url":"https://xpress.faspay.co.id/pay/1"}`))
	}, nil)
	resp, err := p.Charge(context.Background(), faspayChargeReq())
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if resp.Status != "pending" || resp.Provider != "faspay" || resp.ProviderRef != "INV-1" || resp.PaymentURL == "" {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestFaspayChargeHundredths(t *testing.T) {
	p := faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var b map[string]interface{}
		json.NewDecoder(r.Body).Decode(&b)
		if b["bill_total"] != "1500000" {
			t.Errorf("bill_total = %v", b["bill_total"])
		}
		w.Write([]byte(`{"response_code":"00","redirect_url":"https://r"}`))
	}, map[string]string{"amount_unit": "hundredths"})
	if _, err := p.Charge(context.Background(), faspayChargeReq()); err != nil {
		t.Fatal(err)
	}
}

func TestFaspayChargeRejections(t *testing.T) {
	never := func(w http.ResponseWriter, r *http.Request) { t.Errorf("must not call vendor") }
	ctx := context.Background()

	p := faspayTestProvider(t, never, nil)
	r := faspayChargeReq()
	r.Currency = CurrencyUSD
	if _, err := p.Charge(ctx, r); err == nil {
		t.Error("non-IDR must fail")
	}
	r = faspayChargeReq()
	r.PaymentMethod = PaymentMethodCard
	if _, err := p.Charge(ctx, r); !errors.Is(err, ErrNotVerified) {
		t.Errorf("card must be gated, got %v", err)
	}
	r = faspayChargeReq()
	r.ExpiresIn = 0
	if _, err := p.Charge(ctx, r); err == nil {
		t.Error("expires_in required")
	}
	r = faspayChargeReq()
	r.SuccessURL = ""
	if _, err := p.Charge(ctx, r); err == nil {
		t.Error("success url required")
	}
	// amount_unit / utc offset have no defaults.
	p = faspayTestProvider(t, never, map[string]string{"amount_unit": ""})
	if _, err := p.Charge(ctx, faspayChargeReq()); err == nil || !strings.Contains(err.Error(), "amount_unit") {
		t.Errorf("amount_unit err = %v", err)
	}
	p = faspayTestProvider(t, never, map[string]string{"utc_offset_minutes": ""})
	if _, err := p.Charge(ctx, faspayChargeReq()); err == nil || !strings.Contains(err.Error(), "utc_offset_minutes") {
		t.Errorf("offset err = %v", err)
	}
	// Production without a base URL fails at charge time, bad options at construction.
	prod, err := newFaspay(ProviderConfig{APIKey: "u", SecretKey: "p", Options: map[string]string{"merchant_id": "1", "amount_unit": "rupiah", "utc_offset_minutes": "0"}}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prod.Charge(ctx, faspayChargeReq()); err == nil || !strings.Contains(err.Error(), "BaseURL") {
		t.Errorf("prod base err = %v", err)
	}
	if _, err := newFaspay(ProviderConfig{Options: map[string]string{"amount_unit": "cents"}}, nil); err == nil {
		t.Error("bad amount_unit must fail at construction")
	}
	if _, err := newFaspay(ProviderConfig{Options: map[string]string{"utc_offset_minutes": "x"}}, nil); err == nil {
		t.Error("bad offset must fail at construction")
	}
	// Vendor rejection.
	p = faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"response_code":"56","response_desc":"Invalid"}`))
	}, nil)
	if _, err := p.Charge(ctx, faspayChargeReq()); err == nil {
		t.Error("response_code 56 must fail")
	}
}

func TestFaspayStatusMapping(t *testing.T) {
	cases := map[string]string{"0": "pending", "1": "pending", "2": "success", "3": "failed", "4": "failed", "7": "expired", "8": "failed", "9": "pending"}
	for code, want := range cases {
		p := faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/cvr/100004/10" {
				t.Errorf("path = %s", r.URL.Path)
			}
			var b map[string]interface{}
			json.NewDecoder(r.Body).Decode(&b)
			if b["trx_id"] != "T1" || b["bill_no"] != "INV-1" || b["signature"] != faspaySignature("u1", "pw1", "INV-1") {
				t.Errorf("inquiry body = %v", b)
			}
			w.Write([]byte(`{"response_code":"00","payment_status_code":"` + code + `"}`))
		}, nil)
		st, err := p.GetPaymentStatus(context.Background(), "T1:INV-1")
		if err != nil {
			t.Fatalf("code %s: %v", code, err)
		}
		if st.Status != want || st.PaidAt != nil {
			t.Errorf("code %s -> %+v, want %s", code, st, want)
		}
	}
}

func TestFaspayStatusFailClosed(t *testing.T) {
	serve := func(code string) *faspayProvider {
		return faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"response_code":"00","payment_status_code":"` + code + `"}`))
		}, nil)
	}
	if _, err := serve("42").GetPaymentStatus(context.Background(), "T1:INV-1"); !errors.Is(err, ErrNotVerified) {
		t.Errorf("unknown code err = %v", err)
	}
	if _, err := serve("5").GetPaymentStatus(context.Background(), "T1:INV-1"); err == nil || errors.Is(err, ErrNotVerified) {
		t.Errorf("code 5 should be not-found, got %v", err)
	}
	if _, err := serve("2").GetPaymentStatus(context.Background(), "INV-1"); err == nil {
		t.Error("bare bill_no ref must fail")
	}
	// No debit host in production.
	prod, _ := newFaspay(ProviderConfig{APIKey: "u", SecretKey: "p", Options: map[string]string{"merchant_id": "1"}}, http.DefaultClient)
	if _, err := prod.GetPaymentStatus(context.Background(), "T:B"); err == nil || !strings.Contains(err.Error(), "debit_base_url") {
		t.Errorf("debit url err = %v", err)
	}
}

func TestFaspayCancel(t *testing.T) {
	p := faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cvr/100005/10" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Write([]byte(`{"response_code":"00"}`))
	}, nil)
	res, err := p.CancelPayment(context.Background(), "T1:INV-1")
	if err != nil || res.Status != "canceled" {
		t.Fatalf("cancel = %+v, %v", res, err)
	}
	p = faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"response_code":"54","payment_status_code":"7"}`))
	}, nil)
	if res, err := p.CancelPayment(context.Background(), "T1:INV-1"); err != nil || res.Status != "expired" {
		t.Fatalf("expired cancel = %+v, %v", res, err)
	}
	p = faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"response_code":"55","payment_status_code":"2"}`))
	}, nil)
	if _, err := p.CancelPayment(context.Background(), "T1:INV-1"); err == nil {
		t.Error("cancel of a paid bill must fail")
	}
}

func TestFaspayUnsupported(t *testing.T) {
	p := faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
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

func faspayNotification(code, sig string) []byte {
	return []byte(`{"bill_no":"INV-1","trx_id":"T1","payment_status_code":"` + code + `","bill_total":"15000","payment_channel":"402","signature":"` + sig + `"}`)
}

func TestFaspayWebhook(t *testing.T) {
	p := faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	ev, err := p.VerifyWebhook(faspayNotification("2", "f13ab21fd611ae01dbcfe6501d1d4e976161e282"), "")
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if ev.Type != "payment.success" || ev.ID != "INV-1" || ev.Data["event_id"] != "INV-1:2" || ev.Data["inquiry_ref"] != "T1:INV-1" || ev.Data["amount"] != int64(15000) {
		t.Fatalf("event = %+v", ev)
	}
	// Signature argument overrides the body field, case-insensitive.
	if _, err := p.VerifyWebhook(faspayNotification("2", "bogus"), strings.ToUpper("f13ab21fd611ae01dbcfe6501d1d4e976161e282")); err != nil {
		t.Errorf("argument signature: %v", err)
	}
	if _, err := p.VerifyWebhook(faspayNotification("2", "deadbeef"), ""); err == nil {
		t.Error("bad signature must fail")
	}
	if _, err := p.VerifyWebhook(faspayNotification("2", ""), ""); err == nil {
		t.Error("missing signature must fail")
	}
	// A valid signature for code 7 must not validate a body claiming code 2.
	if _, err := p.VerifyWebhook(faspayNotification("2", faspaySignature("u1", "pw1", "INV-1", "7")), ""); err == nil {
		t.Error("signature must bind the status code")
	}
	if _, err := p.VerifyWebhook([]byte("<xml/>"), "x"); err == nil {
		t.Error("non-JSON must fail")
	}
}

func TestFaspayWebhookStatusMapping(t *testing.T) {
	p := faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {}, map[string]string{"amount_unit": ""})
	cases := map[string]string{"0": "payment.pending", "1": "payment.pending", "2": "payment.success", "3": "payment.failed", "4": "payment.failed", "7": "payment.expired", "8": "payment.failed", "6": "payment.pending"}
	for code, want := range cases {
		ev, err := p.VerifyWebhook(faspayNotification(code, faspaySignature("u1", "pw1", "INV-1", code)), "")
		if err != nil {
			t.Fatalf("code %s: %v", code, err)
		}
		if ev.Type != want || ev.Data["subtype"] != code {
			t.Errorf("code %s -> %s (%v), want %s", code, ev.Type, ev.Data["subtype"], want)
		}
		if _, ok := ev.Data["amount"]; ok {
			t.Error("amount must be absent when amount_unit is unset")
		}
	}
}

func TestFaspayWebhookHundredths(t *testing.T) {
	p := faspayTestProvider(t, func(w http.ResponseWriter, r *http.Request) {}, map[string]string{"amount_unit": "hundredths"})
	body := []byte(`{"bill_no":"INV-1","trx_id":"T1","payment_status_code":"2","bill_total":"1500050","signature":"` + faspaySignature("u1", "pw1", "INV-1", "2") + `"}`)
	ev, err := p.VerifyWebhook(body, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ev.Data["amount"]; ok {
		t.Error("non-whole rupiah must not yield an amount")
	}
}

func TestFaspayRegistered(t *testing.T) {
	c, err := New(Config{Provider: "faspay", APIKey: "u", SecretKey: "p", Sandbox: true})
	if err != nil || c.ProviderName() != "faspay" {
		t.Fatalf("New: %v", err)
	}
}
