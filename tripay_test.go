package simplepay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// Vectors computed independently with python3 hmac/hashlib (same as the Rust tests).
const (
	tripayCreateSigVector = "07adebef90f83f087e3b83c5db53ced971bdb1489cd36add12fa81bc94e62d95"
	tripayCallbackBody    = `{"reference":"T1","merchant_ref":"ref-trp","status":"PAID","total_amount":15000,"paid_at":1700000000}`
	tripayCallbackSig     = "68d0138063fceb166aa5d1df04144759c1bea3b4d86433d78499e99d2ce63239"
)

func tripayTestClient(t *testing.T, opts map[string]string, handler http.HandlerFunc) *testClient {
	t.Helper()
	cfg := Config{Provider: "tripay", Providers: map[string]ProviderConfig{
		"tripay": {Provider: "tripay", APIKey: "api-key", SecretKey: "priv-key", Options: opts},
	}}
	return newTestClient(t, cfg, cfg.Providers, handler)
}

func tripayOpts() map[string]string {
	return map[string]string{"merchant_code": "T0001", "callback_url": "https://app.test/cb"}
}

func TestTripaySignatureVector(t *testing.T) {
	if got := tripaySignature("priv-key", "T0001", "ref-trp", 15000); got != tripayCreateSigVector {
		t.Fatalf("signature = %s", got)
	}
}

func TestTripayCharge(t *testing.T) {
	tc := tripayTestClient(t, tripayOpts(), func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/transaction/create" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer api-key" {
			t.Errorf("auth = %q", r.Header.Get("Authorization"))
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
			t.Errorf("content-type = %q", ct)
		}
		raw, _ := io.ReadAll(r.Body)
		f, _ := url.ParseQuery(string(raw))
		want := map[string]string{
			"method": "BRIVA", "merchant_ref": "ref-trp", "amount": "15000",
			"customer_name": "Budi", "customer_email": "b@x.com", "customer_phone": "0812",
			"order_items[0][name]": "Pro plan", "order_items[0][price]": "15000", "order_items[0][quantity]": "1",
			"callback_url": "https://app.test/cb", "return_url": "https://app.test/ok",
			"signature": tripayCreateSigVector,
		}
		for k, v := range want {
			if f.Get(k) != v {
				t.Errorf("field %s = %q, want %q", k, f.Get(k), v)
			}
		}
		if f.Get("expired_time") == "" {
			t.Errorf("missing expired_time")
		}
		w.Write([]byte(`{"success":true,"data":{"reference":"T1","status":"UNPAID","checkout_url":"https://tripay.test/co/T1","pay_code":"8808123","expired_time":1700003600}}`))
	})
	resp, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 15000, Currency: CurrencyIDR, ReferenceID: "ref-trp", Description: "Pro plan",
		PaymentMethod: PaymentMethodVirtualAccount, PaymentChannel: "BRIVA",
		CustomerName: "Budi", CustomerEmail: "b@x.com", CustomerPhone: "0812",
		SuccessURL: "https://app.test/ok", ExpiresIn: time.Hour,
	})
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if resp.Provider != "tripay" || resp.ProviderRef != "T1" || resp.Status != "pending" ||
		resp.PaymentURL != "https://tripay.test/co/T1" || resp.VirtualAccount != "8808123" || resp.ExpiresAt == nil || resp.ExpiresAt.Unix() != 1700003600 {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestTripayChargeValidation(t *testing.T) {
	tc := tripayTestClient(t, tripayOpts(), func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no HTTP call expected")
	})
	base := ChargeRequest{Amount: 1000, Currency: CurrencyIDR, ReferenceID: "r", PaymentChannel: "BRIVA", CustomerName: "B", CustomerEmail: "b@x.com"}
	usd := base
	usd.Currency = CurrencyUSD
	noChannel := base
	noChannel.PaymentChannel = ""
	noEmail := base
	noEmail.CustomerEmail = ""
	for name, r := range map[string]ChargeRequest{"usd": usd, "no channel": noChannel, "no email": noEmail} {
		r := r
		if _, err := tc.client.Charge(context.Background(), &r); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	nc := tripayTestClient(t, nil, func(w http.ResponseWriter, r *http.Request) {})
	if _, err := nc.client.Charge(context.Background(), &base); err == nil {
		t.Error("expected error without merchant_code")
	}
}

func TestTripayChargeRejected(t *testing.T) {
	tc := tripayTestClient(t, tripayOpts(), func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"success":false,"message":"Invalid signature"}`))
	})
	_, err := tc.client.Charge(context.Background(), &ChargeRequest{Amount: 1000, ReferenceID: "r", PaymentChannel: "BRIVA", CustomerName: "B", CustomerEmail: "b@x.com"})
	if err == nil {
		t.Fatal("expected rejection")
	}
}

func TestTripayStatusMapping(t *testing.T) {
	cases := map[string]string{"PAID": "success", "FAILED": "failed", "REFUND": "failed", "EXPIRED": "expired", "UNPAID": "pending", "": "pending"}
	for in, want := range cases {
		if got := tripayMapStatus(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
	tc := tripayTestClient(t, tripayOpts(), func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/transaction/detail" || r.URL.Query().Get("reference") != "T1" {
			t.Errorf("request = %s %s", r.Method, r.URL.String())
		}
		w.Write([]byte(`{"success":true,"data":{"reference":"T1","status":"PAID","amount":15000,"paid_at":1700000000}}`))
	})
	st, err := tc.client.GetPaymentStatus(context.Background(), "T1")
	if err != nil {
		t.Fatalf("GetPaymentStatus: %v", err)
	}
	if st.Status != "success" || st.Amount != 15000 || st.PaidAt == nil || st.PaidAt.Unix() != 1700000000 {
		t.Fatalf("unexpected: %+v", st)
	}
}

func TestTripayWebhook(t *testing.T) {
	tc := tripayTestClient(t, tripayOpts(), func(w http.ResponseWriter, r *http.Request) {})
	ev, err := tc.client.VerifyWebhook([]byte(tripayCallbackBody), tripayCallbackSig)
	if err != nil {
		t.Fatalf("VerifyWebhook: %v", err)
	}
	if ev.Type != "payment.success" || ev.ID != "T1" || ev.Data["amount"] != int64(15000) || ev.Data["event_id"] != "T1:PAID" {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if _, err := tc.client.VerifyWebhook([]byte(tripayCallbackBody), "deadbeef"); err == nil {
		t.Fatal("bad signature accepted")
	}
	if _, err := tc.client.VerifyWebhook([]byte(tripayCallbackBody), ""); err == nil {
		t.Fatal("empty signature accepted")
	}
	if _, err := tc.client.VerifyWebhook([]byte(tripayCallbackBody+" "), tripayCallbackSig); err == nil {
		t.Fatal("tampered body accepted")
	}
}

func TestTripayWebhookHeaders(t *testing.T) {
	tc := tripayTestClient(t, tripayOpts(), func(w http.ResponseWriter, r *http.Request) {})
	p := tc.client.Provider("tripay").(*tripayProvider)
	h := map[string]string{"x-callback-signature": tripayCallbackSig, "X-Callback-Event": "payment_status"}
	if _, err := p.VerifyWebhookHeaders(h, []byte(tripayCallbackBody)); err != nil {
		t.Fatalf("headers: %v", err)
	}
	h["X-Callback-Event"] = "other"
	if _, err := p.VerifyWebhookHeaders(h, []byte(tripayCallbackBody)); err == nil {
		t.Fatal("unsupported event accepted")
	}
	delete(h, "x-callback-signature")
	delete(h, "X-Callback-Event")
	if _, err := p.VerifyWebhookHeaders(h, []byte(tripayCallbackBody)); err == nil {
		t.Fatal("missing signature accepted")
	}
}

func TestTripayWebhookFailsClosedWithoutKey(t *testing.T) {
	p, _ := newTripay(ProviderConfig{Provider: "tripay"}, &http.Client{})
	if _, err := p.VerifyWebhook([]byte(tripayCallbackBody), tripayCallbackSig); err == nil {
		t.Fatal("accepted without a key")
	}
}

func TestTripayWebhookSecretOverride(t *testing.T) {
	cb := []byte(`{"reference":"T2","status":"REFUND"}`)
	p, _ := newTripay(ProviderConfig{Provider: "tripay", SecretKey: "priv", WebhookSecret: "cbkey"}, &http.Client{})
	ev, err := p.VerifyWebhook(cb, tripayCallbackSignature("cbkey", cb))
	if err != nil || ev.Type != "payment.refunded" {
		t.Fatalf("ev=%+v err=%v", ev, err)
	}
	if _, err := p.VerifyWebhook(cb, tripayCallbackSignature("priv", cb)); err == nil {
		t.Fatal("private key accepted despite override")
	}
}

func TestTripayUnsupportedOps(t *testing.T) {
	tc := tripayTestClient(t, tripayOpts(), func(w http.ResponseWriter, r *http.Request) {})
	ctx := context.Background()
	if _, err := tc.client.Refund(ctx, &RefundRequest{ProviderRef: "T1"}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("refund: %v", err)
	}
	if _, err := tc.client.CancelPayment(ctx, "T1"); !errors.Is(err, ErrNotSupported) {
		t.Errorf("cancel: %v", err)
	}
	if _, err := tc.client.CreateCustomer(ctx, &CustomerRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("customer: %v", err)
	}
	if _, err := tc.client.CreatePaymentLink(ctx, &ChargeRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("link: %v", err)
	}
}
