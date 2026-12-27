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

// Vectors computed independently with openssl (see docs/polar.md):
//
//	key bytes "polar-key-bytes"; secret = "whsec_" + base64(key bytes)
//	signed = "msg_1.1700000000." + body; sig = base64(HMAC-SHA256(key, signed))
const (
	polarTestSecret     = "whsec_cG9sYXIta2V5LWJ5dGVz"
	polarTestBody       = `{"type":"order.paid","data":{"id":"ord_1","checkout_id":"chk_1","currency":"usd","total_amount":1234,"status":"paid"}}`
	polarTestSigDecoded = "yDlXmsiBKUx2K2Oyy5wYMXCoi73hNOR4LYCvfB34WCk="
	polarTestSigRawKey  = "jS3Ui6381DBBo38oSjyRVFFa4LWNS9765jd11+z5L+s="
	polarTestTS         = 1700000000
)

func polarTestSetup(t *testing.T, opts map[string]string, h http.HandlerFunc) (*testClient, *polarProvider) {
	t.Helper()
	cfg := Config{Provider: "polar", Providers: map[string]ProviderConfig{
		"polar": {Provider: "polar", APIKey: "polar_oat", WebhookSecret: polarTestSecret, Options: opts},
	}}
	tc := newTestClient(t, cfg, cfg.Providers, h)
	p := tc.client.Provider("polar").(*polarProvider)
	p.now = func() time.Time { return time.Unix(polarTestTS+10, 0) }
	return tc, p
}

func polarHeaders(sig string) map[string]string {
	return map[string]string{"Webhook-Id": "msg_1", "Webhook-Timestamp": "1700000000", "Webhook-Signature": sig}
}

func TestPolarCharge(t *testing.T) {
	var got map[string]interface{}
	tc, _ := polarTestSetup(t, map[string]string{"product_id": "prod_default"}, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/checkouts/" || r.Header.Get("Authorization") != "Bearer polar_oat" {
			t.Errorf("%s %s auth=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &got)
		w.Write([]byte(`{"id":"chk_1","url":"https://polar.sh/checkout/chk_1","status":"open","expires_at":"2030-01-01T00:00:00Z"}`))
	})
	resp, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 1234, Currency: CurrencyUSD, ReferenceID: "ord-1", CustomerEmail: "a@b.c",
		SuccessURL: "https://x/ok", FailureURL: "https://x/back",
		Metadata: map[string]string{"polar_product_id": "prod_req", "k": "v"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != "pending" || resp.ProviderRef != "chk_1" || resp.PaymentURL == "" || resp.ExpiresAt == nil {
		t.Fatalf("resp = %+v", resp)
	}
	if got["products"].([]interface{})[0] != "prod_req" || got["amount"] != float64(1234) || got["currency"] != "usd" {
		t.Errorf("body = %v", got)
	}
	if got["success_url"] != "https://x/ok" || got["return_url"] != "https://x/back" || got["customer_email"] != "a@b.c" {
		t.Errorf("urls/email = %v", got)
	}
	md := got["metadata"].(map[string]interface{})
	if md["reference_id"] != "ord-1" || md["k"] != "v" || md["polar_product_id"] != nil {
		t.Errorf("metadata = %v", md)
	}
}

func TestPolarChargeDefaultProductAndValidation(t *testing.T) {
	called := 0
	var got map[string]interface{}
	tc, _ := polarTestSetup(t, map[string]string{"product_id": "prod_default"}, func(w http.ResponseWriter, r *http.Request) {
		called++
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &got)
		w.Write([]byte(`{"id":"chk_2","status":"open"}`))
	})
	if _, err := tc.client.Charge(context.Background(), &ChargeRequest{Amount: 1, Currency: CurrencyUSD, ReferenceID: "r"}); err != nil {
		t.Fatal(err)
	}
	if got["products"].([]interface{})[0] != "prod_default" {
		t.Errorf("products = %v", got["products"])
	}
	before := called
	if _, err := tc.client.Charge(context.Background(), &ChargeRequest{Amount: 1, Currency: CurrencyIDR, ReferenceID: "r"}); err == nil {
		t.Error("IDR must be rejected")
	}
	tc2, _ := polarTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) { called++ })
	if _, err := tc2.client.Charge(context.Background(), &ChargeRequest{Amount: 1, Currency: CurrencyUSD, ReferenceID: "r"}); err == nil {
		t.Error("no product must be rejected")
	}
	if called != before {
		t.Error("validation errors must not call Polar")
	}
}

func TestPolarStatus(t *testing.T) {
	tc, _ := polarTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/checkouts/chk_1" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Write([]byte(`{"id":"chk_1","status":"succeeded","currency":"usd","total_amount":1234}`))
	})
	st, err := tc.client.GetPaymentStatus(context.Background(), "chk_1")
	if err != nil || st.Status != "success" || st.Amount != 1234 || st.Currency != CurrencyUSD || st.PaidAt != nil {
		t.Fatalf("%+v %v", st, err)
	}
	for in, want := range map[string]string{"open": "pending", "confirmed": "pending", "succeeded": "success", "expired": "expired", "failed": "failed"} {
		if polarCheckoutState(in) != want {
			t.Errorf("%s", in)
		}
	}
}

func TestPolarRefund(t *testing.T) {
	var body map[string]interface{}
	tc, _ := polarTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/orders/":
			if r.URL.Query().Get("checkout_id") != "chk_1" || r.URL.Query().Get("limit") != "1" {
				t.Errorf("query = %s", r.URL.RawQuery)
			}
			w.Write([]byte(`{"items":[{"id":"ord_1","refundable_amount":1234}]}`))
		case "/v1/refunds/":
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &body)
			w.Write([]byte(`{"id":"ref_1","status":"succeeded"}`))
		default:
			t.Errorf("path = %s", r.URL.Path)
		}
	})
	r, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "chk_1", Reason: "customer_request"})
	if err != nil || r.Status != "success" || r.RefundID != "ref_1" {
		t.Fatalf("%+v %v", r, err)
	}
	if body["order_id"] != "ord_1" || body["amount"] != float64(1234) || body["reason"] != "customer_request" || body["comment"] != nil {
		t.Errorf("body = %v", body)
	}
	if _, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "chk_1", Reason: "too slow", Amount: 100}); err != nil {
		t.Fatal(err)
	}
	if body["reason"] != "other" || body["comment"] != "too slow" || body["amount"] != float64(100) {
		t.Errorf("body = %v", body)
	}
}

func TestPolarRefundNoOrder(t *testing.T) {
	tc, _ := polarTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/refunds/" {
			t.Error("must not refund without an order")
		}
		w.Write([]byte(`{"items":[]}`))
	})
	if _, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "chk_1"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestPolarUnsupported(t *testing.T) {
	tc, p := polarTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) { t.Error("no call expected") })
	if _, err := tc.client.CancelPayment(context.Background(), "chk_1"); !errors.Is(err, ErrNotSupported) {
		t.Errorf("cancel: %v", err)
	}
	if _, err := tc.client.CreateCustomer(context.Background(), &CustomerRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("customer: %v", err)
	}
	if _, err := tc.client.CreatePaymentLink(context.Background(), &ChargeRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("link: %v", err)
	}
	if _, err := p.VerifyWebhook([]byte("{}"), "sig"); !errors.Is(err, ErrNotSupported) {
		t.Errorf("single-header verify: %v", err)
	}
}

func TestPolarWebhookBothKeyForms(t *testing.T) {
	_, p := polarTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {})
	for name, sig := range map[string]string{
		"decoded key":  "v1," + polarTestSigDecoded,
		"raw key":      "v1," + polarTestSigRawKey,
		"list, 2nd ok": "v1,AAAA v1," + polarTestSigDecoded,
		"v1a ignored":  "v2,zzzz v1," + polarTestSigDecoded,
	} {
		ev, err := p.VerifyWebhookHeaders(polarHeaders(sig), []byte(polarTestBody))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if ev.Type != "payment.success" || ev.ID != "chk_1" {
			t.Errorf("%s: ev = %+v", name, ev)
		}
		meta := ev.Data["simplepay"].(map[string]interface{})
		if meta["event_id"] != "msg_1" || meta["amount"] != int64(1234) || meta["subtype"] != "order.paid" {
			t.Errorf("%s: meta = %v", name, meta)
		}
	}
}

func TestPolarWebhookRejects(t *testing.T) {
	_, p := polarTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {})
	body := []byte(polarTestBody)
	if _, err := p.VerifyWebhookHeaders(polarHeaders("v1,"+polarTestSigDecoded[:40]+"AAAA"), body); err == nil {
		t.Error("bad signature accepted")
	}
	if _, err := p.VerifyWebhookHeaders(polarHeaders(polarTestSigDecoded), body); err == nil {
		t.Error("signature without v1, prefix accepted")
	}
	if _, err := p.VerifyWebhookHeaders(polarHeaders("v1,"+polarTestSigDecoded), []byte(polarTestBody+" ")); err == nil {
		t.Error("tampered body accepted")
	}
	for _, drop := range []string{"Webhook-Id", "Webhook-Timestamp", "Webhook-Signature"} {
		h := polarHeaders("v1," + polarTestSigDecoded)
		delete(h, drop)
		if _, err := p.VerifyWebhookHeaders(h, body); err == nil {
			t.Errorf("missing %s accepted", drop)
		}
	}
	// tolerance: default 300s
	p.now = func() time.Time { return time.Unix(polarTestTS+301, 0) }
	if _, err := p.VerifyWebhookHeaders(polarHeaders("v1,"+polarTestSigDecoded), body); err == nil {
		t.Error("stale timestamp accepted")
	}
	p.now = func() time.Time { return time.Unix(polarTestTS-301, 0) }
	if _, err := p.VerifyWebhookHeaders(polarHeaders("v1,"+polarTestSigDecoded), body); err == nil {
		t.Error("future timestamp accepted")
	}
	_, p2 := polarTestSetup(t, map[string]string{"webhook_tolerance": "10m"}, func(w http.ResponseWriter, r *http.Request) {})
	p2.now = func() time.Time { return time.Unix(polarTestTS+400, 0) }
	if _, err := p2.VerifyWebhookHeaders(polarHeaders("v1,"+polarTestSigDecoded), body); err != nil {
		t.Errorf("tolerance option ignored: %v", err)
	}
}

func TestPolarWebhookFailClosedWithoutSecret(t *testing.T) {
	c, err := New(Config{Provider: "polar", Providers: map[string]ProviderConfig{"polar": {Provider: "polar", APIKey: "k"}}})
	if err != nil {
		t.Fatal(err)
	}
	vh := c.Provider("polar").(interface {
		VerifyWebhookHeaders(map[string]string, []byte) (*WebhookEvent, error)
	})
	if _, err := vh.VerifyWebhookHeaders(polarHeaders("v1,"+polarTestSigDecoded), []byte(polarTestBody)); err == nil {
		t.Fatal("must fail closed without a secret")
	}
}

func TestPolarWebhookEvents(t *testing.T) {
	cases := []struct{ body, typ, id string }{
		{`{"type":"refund.updated","data":{"id":"r","order_id":"ord_1","status":"succeeded","amount":500,"currency":"usd"}}`, "payment.refunded", "ord_1"},
		{`{"type":"refund.created","data":{"id":"r","order_id":"ord_1","status":"pending"}}`, "payment.pending", "ord_1"},
		{`{"type":"order.refunded","data":{"id":"o","checkout_id":"chk_1"}}`, "payment.refunded", "chk_1"},
		{`{"type":"checkout.expired","data":{"id":"chk_1"}}`, "payment.expired", "chk_1"},
		{`{"type":"checkout.updated","data":{"id":"chk_1","status":"failed"}}`, "payment.failed", "chk_1"},
		{`{"type":"checkout.updated","data":{"id":"chk_1","status":"succeeded"}}`, "payment.pending", "chk_1"},
		{`{"type":"subscription.created","data":{"id":"s"}}`, "payment.pending", "s"},
	}
	for _, c := range cases {
		ev, err := polarParseEvent("m", []byte(c.body))
		if err != nil || ev.Type != c.typ || ev.ID != c.id {
			t.Errorf("%s: %+v %v", c.body, ev, err)
		}
	}
	ev, _ := polarParseEvent("m", []byte(cases[0].body))
	if ev.Data["simplepay"].(map[string]interface{})["amount"] != int64(500) {
		t.Error("refund amount not extracted")
	}
}
