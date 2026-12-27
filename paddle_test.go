package simplepay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"
)

// Vector computed independently with openssl:
//
//	printf '%s' "1700000000:$BODY" | openssl dgst -sha256 -hmac pdl_ntfset_secret
const (
	paddleTestBody = `{"event_id":"evt_01","event_type":"transaction.completed","data":{"id":"txn_01","status":"completed","currency_code":"USD","details":{"totals":{"total":"1234"}}}}`
	paddleTestH1   = "5ef50382335b1ae847bad75e6e2e2e75d5889e2eb7312cf0b82c51200fd8349e"
	paddleTestTS   = 1700000000
)

func paddleTestSetup(t *testing.T, opts map[string]string, h http.HandlerFunc) (*testClient, *paddleProvider) {
	t.Helper()
	cfg := Config{Provider: "paddle", Providers: map[string]ProviderConfig{
		"paddle": {Provider: "paddle", APIKey: "pdl_key", WebhookSecret: "pdl_ntfset_secret", Options: opts},
	}}
	tc := newTestClient(t, cfg, cfg.Providers, h)
	p := tc.client.Provider("paddle").(*paddleProvider)
	p.now = func() time.Time { return time.Unix(paddleTestTS+2, 0) }
	return tc, p
}

func TestPaddleCharge(t *testing.T) {
	var got map[string]interface{}
	tc, _ := paddleTestSetup(t, map[string]string{"tax_category": "saas", "checkout_url": "https://pay.example.com/c"}, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/transactions" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer pdl_key" {
			t.Errorf("auth = %q", r.Header.Get("Authorization"))
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &got)
		w.Write([]byte(`{"data":{"id":"txn_01","status":"draft","checkout":{"url":"https://pay.example.com/c?_ptxn=txn_01"}}}`))
	})
	resp, err := tc.client.Charge(context.Background(), &ChargeRequest{Amount: 1234, Currency: CurrencyUSD, ReferenceID: "ord-1", Description: "Pro", Metadata: map[string]string{"k": "v"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != "pending" || resp.ProviderRef != "txn_01" || resp.PaymentURL == "" || resp.Provider != "paddle" {
		t.Fatalf("resp = %+v", resp)
	}
	item := got["items"].([]interface{})[0].(map[string]interface{})
	price := item["price"].(map[string]interface{})
	if price["unit_price"].(map[string]interface{})["amount"] != "1234" || price["unit_price"].(map[string]interface{})["currency_code"] != "USD" {
		t.Errorf("unit_price = %v", price["unit_price"])
	}
	if price["product"].(map[string]interface{})["tax_category"] != "saas" || price["description"] != "Pro" {
		t.Errorf("price = %v", price)
	}
	if got["collection_mode"] != "automatic" || got["currency_code"] != "USD" {
		t.Errorf("body = %v", got)
	}
	cd := got["custom_data"].(map[string]interface{})
	if cd["reference_id"] != "ord-1" || cd["k"] != "v" {
		t.Errorf("custom_data = %v", cd)
	}
	if got["checkout"].(map[string]interface{})["url"] != "https://pay.example.com/c" {
		t.Errorf("checkout = %v", got["checkout"])
	}
}

func TestPaddleChargeValidation(t *testing.T) {
	called := false
	tc, _ := paddleTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) { called = true })
	// no tax_category => fail before any call
	if _, err := tc.client.Charge(context.Background(), &ChargeRequest{Amount: 100, Currency: CurrencyUSD, ReferenceID: "x"}); err == nil {
		t.Fatal("expected error without tax_category")
	}
	tc2, _ := paddleTestSetup(t, map[string]string{"tax_category": "saas"}, func(w http.ResponseWriter, r *http.Request) { called = true })
	if _, err := tc2.client.Charge(context.Background(), &ChargeRequest{Amount: 100, Currency: CurrencyIDR, ReferenceID: "x"}); err == nil {
		t.Fatal("expected IDR rejection")
	}
	if called {
		t.Fatal("no HTTP call expected")
	}
	if _, err := New(Config{Provider: "paddle", Providers: map[string]ProviderConfig{"paddle": {Provider: "paddle", APIKey: "k", Options: map[string]string{"tax_category": "bogus"}}}}); err == nil {
		t.Fatal("unknown tax_category must fail at build")
	}
}

func TestPaddleStatus(t *testing.T) {
	tc, _ := paddleTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/transactions/txn_01" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		w.Write([]byte(`{"data":{"id":"txn_01","status":"completed","currency_code":"USD","details":{"totals":{"total":"1234"}},"payments":[{"status":"error"},{"status":"captured","captured_at":"2024-01-02T03:04:05Z"}]}}`))
	})
	st, err := tc.client.GetPaymentStatus(context.Background(), "txn_01")
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != "success" || st.Amount != 1234 || st.Currency != CurrencyUSD || st.PaidAt == nil || st.PaidAt.Year() != 2024 {
		t.Fatalf("st = %+v", st)
	}
}

func TestPaddleStateMapping(t *testing.T) {
	for in, want := range map[string]string{"draft": "pending", "ready": "pending", "billed": "pending", "paid": "success", "completed": "success", "past_due": "failed", "canceled": "expired"} {
		if got := paddleState(in); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}

func TestPaddleRefundFullAndPartial(t *testing.T) {
	var bodies []map[string]interface{}
	tc, _ := paddleTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			w.Write([]byte(`{"data":{"id":"txn_01","details":{"line_items":[{"id":"txnitm_1"}]}}}`))
		case r.URL.Path == "/adjustments":
			var m map[string]interface{}
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &m)
			bodies = append(bodies, m)
			w.Write([]byte(`{"data":{"id":"adj_1","status":"pending_approval"}}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	if _, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "txn_01"}); err == nil {
		t.Fatal("reason is mandatory")
	}
	r, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "txn_01", Reason: "dup"})
	if err != nil || r.Status != "pending" || r.RefundID != "adj_1" {
		t.Fatalf("full: %+v %v", r, err)
	}
	if bodies[0]["type"] != "full" || bodies[0]["action"] != "refund" || bodies[0]["transaction_id"] != "txn_01" {
		t.Errorf("full body = %v", bodies[0])
	}
	if _, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "txn_01", Reason: "part", Amount: 500, Currency: CurrencyUSD}); err != nil {
		t.Fatal(err)
	}
	it := bodies[1]["items"].([]interface{})[0].(map[string]interface{})
	if bodies[1]["type"] != "partial" || it["item_id"] != "txnitm_1" || it["amount"] != "500" || it["type"] != "partial" {
		t.Errorf("partial body = %v", bodies[1])
	}
}

func TestPaddlePartialRefundMultiItemNotSupported(t *testing.T) {
	tc, _ := paddleTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":{"id":"txn_01","details":{"line_items":[{"id":"a"},{"id":"b"}]}}}`))
	})
	_, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "txn_01", Reason: "x", Amount: 5})
	if !errors.Is(err, ErrNotSupported) {
		t.Fatalf("err = %v", err)
	}
}

func TestPaddleCancel(t *testing.T) {
	var body map[string]string
	tc, _ := paddleTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/transactions/txn_01" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &body)
		w.Write([]byte(`{"data":{"id":"txn_01","status":"canceled"}}`))
	})
	c, err := tc.client.CancelPayment(context.Background(), "txn_01")
	if err != nil || c.Status != "canceled" || body["status"] != "canceled" {
		t.Fatalf("%+v %v %v", c, err, body)
	}
}

func TestPaddleUnsupported(t *testing.T) {
	tc, _ := paddleTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) { t.Error("no call expected") })
	if _, err := tc.client.CreateCustomer(context.Background(), &CustomerRequest{Email: "a@b.c"}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("customer: %v", err)
	}
	if _, err := tc.client.CreatePaymentLink(context.Background(), &ChargeRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("link: %v", err)
	}
}

func TestPaddleWebhook(t *testing.T) {
	tc, p := paddleTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {})
	_ = tc
	sig := "ts=1700000000;h1=" + paddleTestH1
	ev, err := p.VerifyWebhook([]byte(paddleTestBody), sig)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type != "payment.success" || ev.ID != "txn_01" {
		t.Fatalf("ev = %+v", ev)
	}
	meta := ev.Data["simplepay"].(map[string]interface{})
	if meta["amount"] != int64(1234) || meta["subtype"] != "transaction.completed" || meta["event_id"] != "evt_01" {
		t.Errorf("meta = %v", meta)
	}
	// rotation: wrong h1 first, right second; headers path, case-insensitive
	ev, err = p.VerifyWebhookHeaders(map[string]string{"paddle-signature": "ts=1700000000;h1=deadbeef;h1=" + paddleTestH1}, []byte(paddleTestBody))
	if err != nil || ev.Type != "payment.success" {
		t.Fatalf("rotation: %v", err)
	}
}

func TestPaddleWebhookRejects(t *testing.T) {
	_, p := paddleTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {})
	body := []byte(paddleTestBody)
	cases := map[string]string{
		"bad signature": "ts=1700000000;h1=" + paddleTestH1[:63] + "0",
		"missing ts":    "h1=" + paddleTestH1,
		"missing h1":    "ts=1700000000",
		"empty":         "",
	}
	for name, sig := range cases {
		if _, err := p.VerifyWebhook(body, sig); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := p.VerifyWebhook([]byte(paddleTestBody+" "), "ts=1700000000;h1="+paddleTestH1); err == nil {
		t.Error("tampered body accepted")
	}
	// stale: default tolerance 5s
	p.now = func() time.Time { return time.Unix(paddleTestTS+6, 0) }
	if _, err := p.VerifyWebhook(body, "ts=1700000000;h1="+paddleTestH1); err == nil {
		t.Error("stale timestamp accepted")
	}
	// tolerance widened by option
	_, p2 := paddleTestSetup(t, map[string]string{"webhook_tolerance": "1m"}, func(w http.ResponseWriter, r *http.Request) {})
	p2.now = func() time.Time { return time.Unix(paddleTestTS+30, 0) }
	if _, err := p2.VerifyWebhook(body, "ts=1700000000;h1="+paddleTestH1); err != nil {
		t.Errorf("tolerance option ignored: %v", err)
	}
}

func TestPaddleWebhookFailClosedWithoutSecret(t *testing.T) {
	c, err := New(Config{Provider: "paddle", Providers: map[string]ProviderConfig{"paddle": {Provider: "paddle", APIKey: "k"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Provider("paddle").VerifyWebhook([]byte(paddleTestBody), "ts=1700000000;h1="+paddleTestH1); err == nil {
		t.Fatal("must fail closed without a secret")
	}
}

func TestPaddleWebhookEvents(t *testing.T) {
	cases := []struct{ body, typ, id string }{
		{`{"event_id":"e","event_type":"adjustment.updated","data":{"id":"adj","action":"refund","status":"approved","transaction_id":"txn_9","currency_code":"USD","totals":{"total":"500"}}}`, "payment.refunded", "txn_9"},
		{`{"event_id":"e","event_type":"adjustment.created","data":{"id":"adj","action":"refund","status":"pending_approval","transaction_id":"txn_9"}}`, "payment.pending", "txn_9"},
		{`{"event_id":"e","event_type":"transaction.payment_failed","data":{"id":"t1"}}`, "payment.failed", "t1"},
		{`{"event_id":"e","event_type":"transaction.canceled","data":{"id":"t1"}}`, "payment.expired", "t1"},
		{`{"event_id":"e","event_type":"transaction.updated","data":{"id":"t1"}}`, "payment.pending", "t1"},
	}
	for _, c := range cases {
		ev, err := paddleParseEvent([]byte(c.body))
		if err != nil || ev.Type != c.typ || ev.ID != c.id {
			t.Errorf("%s: %+v %v", c.typ, ev, err)
		}
	}
}
