package simplepay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const paypalTestWebhookBody = `{ "id":"WH-1", "event_type":"PAYMENT.CAPTURE.COMPLETED",  "resource":{"id":"CAP-1","amount":{"currency_code":"USD","value":"12.34"},"supplementary_data":{"related_ids":{"order_id":"ORD-1"}}} }`

func paypalTestSetup(t *testing.T, opts map[string]string, h http.HandlerFunc) (*testClient, *paypalProvider) {
	t.Helper()
	cfg := Config{Provider: "paypal", Providers: map[string]ProviderConfig{
		"paypal": {Provider: "paypal", APIKey: "cid", SecretKey: "csecret", WebhookSecret: "WEBHOOK-ID", Options: opts},
	}}
	tc := newTestClient(t, cfg, cfg.Providers, h)
	return tc, tc.client.Provider("paypal").(*paypalProvider)
}

func paypalTokenReply(w http.ResponseWriter, r *http.Request, calls *int32) bool {
	if r.URL.Path != "/v1/oauth2/token" {
		return false
	}
	atomic.AddInt32(calls, 1)
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("cid:csecret"))
	b, _ := io.ReadAll(r.Body)
	if r.Header.Get("Authorization") != want || string(b) != "grant_type=client_credentials" ||
		r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		w.WriteHeader(http.StatusUnauthorized)
		return true
	}
	w.Write([]byte(`{"access_token":"tok-` + string(rune('0'+atomic.LoadInt32(calls))) + `","expires_in":3600}`))
	return true
}

func TestPayPalChargeAndTokenCache(t *testing.T) {
	var tokens int32
	var got map[string]interface{}
	var reqID string
	tc, _ := paypalTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if paypalTokenReply(w, r, &tokens) {
			return
		}
		if r.URL.Path != "/v2/checkout/orders" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer tok-1" {
			t.Errorf("%s %s auth=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		reqID = r.Header.Get("PayPal-Request-Id")
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &got)
		w.Write([]byte(`{"id":"ORD-1","status":"PAYER_ACTION_REQUIRED","links":[{"rel":"self","href":"https://x/self"},{"rel":"payer-action","href":"https://paypal.test/pay"}]}`))
	})
	req := &ChargeRequest{Amount: 1234, Currency: CurrencyUSD, ReferenceID: "ref-1", Description: "Pro", SuccessURL: "https://x/ok", FailureURL: "https://x/no"}
	resp, err := tc.client.Charge(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != "pending" || resp.ProviderRef != "ORD-1" || resp.PaymentURL != "https://paypal.test/pay" {
		t.Fatalf("resp = %+v", resp)
	}
	if got["intent"] != "CAPTURE" {
		t.Errorf("intent = %v", got["intent"])
	}
	pu := got["purchase_units"].([]interface{})[0].(map[string]interface{})
	am := pu["amount"].(map[string]interface{})
	if am["value"] != "12.34" || am["currency_code"] != "USD" || pu["custom_id"] != "ref-1" || pu["description"] != "Pro" {
		t.Errorf("unit = %v", pu)
	}
	ec := got["payment_source"].(map[string]interface{})["paypal"].(map[string]interface{})["experience_context"].(map[string]interface{})
	if ec["return_url"] != "https://x/ok" || ec["cancel_url"] != "https://x/no" || ec["user_action"] != "PAY_NOW" {
		t.Errorf("experience_context = %v", ec)
	}
	if len(reqID) != 64 {
		t.Errorf("PayPal-Request-Id = %q", reqID)
	}
	first := reqID
	if _, err := tc.client.Charge(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if tokens != 1 {
		t.Errorf("token fetched %d times, want cached (1)", tokens)
	}
	if reqID != first {
		t.Error("request id must be deterministic")
	}
}

func TestPayPalChargeApproveLinkFallbackAndIDR(t *testing.T) {
	var tokens int32
	called := false
	tc, _ := paypalTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if paypalTokenReply(w, r, &tokens) {
			return
		}
		called = true
		w.Write([]byte(`{"id":"ORD-2","status":"CREATED","links":[{"rel":"approve","href":"https://paypal.test/approve"}]}`))
	})
	if _, err := tc.client.Charge(context.Background(), &ChargeRequest{Amount: 5, Currency: CurrencyIDR, ReferenceID: "r"}); err == nil || tokens != 0 {
		t.Fatalf("IDR must be rejected before any call (err=%v tokens=%d)", err, tokens)
	}
	resp, err := tc.client.Charge(context.Background(), &ChargeRequest{Amount: 5, Currency: CurrencyUSD, ReferenceID: "r"})
	if err != nil || !called || resp.PaymentURL != "https://paypal.test/approve" {
		t.Fatalf("%+v %v", resp, err)
	}
}

func TestPayPalTokenRetryOn401(t *testing.T) {
	var tokens int32
	var orderCalls int32
	tc, _ := paypalTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if paypalTokenReply(w, r, &tokens) {
			return
		}
		n := atomic.AddInt32(&orderCalls, 1)
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok-2" {
			t.Errorf("retry used %q", r.Header.Get("Authorization"))
		}
		w.Write([]byte(`{"id":"ORD-3","status":"CREATED"}`))
	})
	if _, err := tc.client.Charge(context.Background(), &ChargeRequest{Amount: 5, Currency: CurrencyUSD, ReferenceID: "r"}); err != nil {
		t.Fatal(err)
	}
	if tokens != 2 || orderCalls != 2 {
		t.Errorf("tokens=%d orderCalls=%d", tokens, orderCalls)
	}
}

func TestPayPalTokenFailures(t *testing.T) {
	tc, _ := paypalTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"expires_in":3600}`)) // no access_token
	})
	if _, err := tc.client.Charge(context.Background(), &ChargeRequest{Amount: 5, Currency: CurrencyUSD, ReferenceID: "r"}); err == nil {
		t.Fatal("missing access_token must fail")
	}
}

func TestPayPalStatusAutoCapture(t *testing.T) {
	for _, auto := range []string{"true", "false"} {
		var tokens int32
		captured := false
		tc, _ := paypalTestSetup(t, map[string]string{"auto_capture": auto}, func(w http.ResponseWriter, r *http.Request) {
			if paypalTokenReply(w, r, &tokens) {
				return
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v2/checkout/orders/ORD-1":
				w.Write([]byte(`{"id":"ORD-1","status":"APPROVED","purchase_units":[{"amount":{"currency_code":"USD","value":"12.34"}}]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v2/checkout/orders/ORD-1/capture":
				captured = true
				if r.Header.Get("PayPal-Request-Id") != "capture-ORD-1" {
					t.Errorf("request id = %q", r.Header.Get("PayPal-Request-Id"))
				}
				w.Write([]byte(`{"id":"ORD-1","status":"COMPLETED","purchase_units":[{"payments":{"captures":[{"id":"CAP-1","status":"COMPLETED","create_time":"2024-05-06T07:08:09Z","amount":{"currency_code":"USD","value":"12.34"}}]}}]}`))
			default:
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			}
		})
		st, err := tc.client.GetPaymentStatus(context.Background(), "ORD-1")
		if err != nil {
			t.Fatal(err)
		}
		if auto == "true" {
			if !captured || st.Status != "success" || st.Amount != 1234 || st.PaidAt == nil {
				t.Errorf("auto: captured=%v st=%+v", captured, st)
			}
		} else if captured || st.Status != "pending" || st.Amount != 1234 {
			t.Errorf("no-auto: captured=%v st=%+v", captured, st)
		}
	}
}

func TestPayPalOrderStateMapping(t *testing.T) {
	mk := func(status, capStatus string) *paypalOrder {
		js := `{"status":"` + status + `","purchase_units":[{"payments":{"captures":[`
		if capStatus != "" {
			js += `{"status":"` + capStatus + `"}`
		}
		js += `]}}]}`
		var o paypalOrder
		if err := json.Unmarshal([]byte(js), &o); err != nil {
			t.Fatal(err)
		}
		return &o
	}
	cases := []struct{ status, cap, want string }{
		{"COMPLETED", "COMPLETED", "success"}, {"COMPLETED", "PARTIALLY_REFUNDED", "success"}, {"COMPLETED", "REFUNDED", "success"},
		{"COMPLETED", "PENDING", "pending"}, {"COMPLETED", "", "pending"},
		{"COMPLETED", "DECLINED", "failed"}, {"COMPLETED", "FAILED", "failed"},
		{"VOIDED", "", "expired"}, {"CREATED", "", "pending"}, {"SAVED", "", "pending"},
		{"APPROVED", "", "pending"}, {"PAYER_ACTION_REQUIRED", "", "pending"},
	}
	for _, c := range cases {
		if got := mk(c.status, c.cap).state(); got != c.want {
			t.Errorf("%s/%s = %s, want %s", c.status, c.cap, got, c.want)
		}
	}
}

func TestPayPalRefund(t *testing.T) {
	var tokens int32
	var body map[string]interface{}
	tc, _ := paypalTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if paypalTokenReply(w, r, &tokens) {
			return
		}
		switch {
		case r.Method == http.MethodGet:
			w.Write([]byte(`{"id":"ORD-1","status":"COMPLETED","purchase_units":[{"payments":{"captures":[{"id":"CAP-9","status":"COMPLETED"}]}}]}`))
		case r.URL.Path == "/v2/payments/captures/CAP-9/refund":
			if r.Header.Get("PayPal-Request-Id") == "" {
				t.Error("missing PayPal-Request-Id")
			}
			body = map[string]interface{}{}
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &body)
			w.Write([]byte(`{"id":"REF-1","status":"COMPLETED"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	r, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "ORD-1", Amount: 500, Currency: CurrencyUSD, Reason: "oops"})
	if err != nil || r.Status != "success" || r.RefundID != "REF-1" {
		t.Fatalf("%+v %v", r, err)
	}
	am := body["amount"].(map[string]interface{})
	if am["value"] != "5.00" || am["currency_code"] != "USD" || body["note_to_payer"] != "oops" {
		t.Errorf("body = %v", body)
	}
	if _, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "ORD-1"}); err != nil {
		t.Fatal(err)
	}
	if _, has := body["amount"]; has {
		t.Errorf("full refund must omit amount: %v", body)
	}
}

func TestPayPalRefundNoCapture(t *testing.T) {
	var tokens int32
	tc, _ := paypalTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if paypalTokenReply(w, r, &tokens) {
			return
		}
		if r.Method == http.MethodPost {
			t.Error("must not refund without capture")
		}
		w.Write([]byte(`{"id":"ORD-1","status":"APPROVED"}`))
	})
	if _, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "ORD-1"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestPayPalUnsupported(t *testing.T) {
	tc, p := paypalTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) { t.Error("no call expected") })
	if _, err := tc.client.CancelPayment(context.Background(), "ORD-1"); !errors.Is(err, ErrNotSupported) {
		t.Errorf("cancel: %v", err)
	}
	if _, err := tc.client.CreateCustomer(context.Background(), &CustomerRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("customer: %v", err)
	}
	if _, err := tc.client.CreatePaymentLink(context.Background(), &ChargeRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("link: %v", err)
	}
	if _, err := p.VerifyWebhook([]byte("{}"), "sig"); !errors.Is(err, ErrNotSupported) {
		t.Errorf("single-signature verify: %v", err)
	}
}

func paypalWebhookHeaders() map[string]string {
	return map[string]string{
		"PayPal-Transmission-Id":   "tid-1",
		"PayPal-Transmission-Time": "2024-05-06T07:08:09Z",
		"PayPal-Cert-Url":          "https://api.paypal.com/v1/notifications/certs/CERT-1",
		"PayPal-Transmission-Sig":  "c2ln",
		"PayPal-Auth-Algo":         "SHA256withRSA",
	}
}

func TestPayPalWebhookPostbackSuccess(t *testing.T) {
	var tokens int32
	var raw string
	tc, p := paypalTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if paypalTokenReply(w, r, &tokens) {
			return
		}
		if r.URL.Path != "/v1/notifications/verify-webhook-signature" || r.Header.Get("Authorization") != "Bearer tok-1" {
			t.Errorf("%s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		b, _ := io.ReadAll(r.Body)
		raw = string(b)
		w.Write([]byte(`{"verification_status":"SUCCESS"}`))
	})
	_ = tc
	ev, err := p.VerifyWebhookHeaders(paypalWebhookHeaders(), []byte(paypalTestWebhookBody))
	if err != nil {
		t.Fatal(err)
	}
	// raw event bytes embedded unchanged (PayPal's CRC32 covers them)
	if !strings.Contains(raw, `"webhook_event":`+paypalTestWebhookBody+`}`) {
		t.Errorf("webhook_event not embedded verbatim: %s", raw)
	}
	var pb map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &pb); err != nil {
		t.Fatalf("postback is not JSON: %v", err)
	}
	for k, want := range map[string]string{"auth_algo": "SHA256withRSA", "transmission_id": "tid-1", "transmission_sig": "c2ln",
		"transmission_time": "2024-05-06T07:08:09Z", "webhook_id": "WEBHOOK-ID",
		"cert_url": "https://api.paypal.com/v1/notifications/certs/CERT-1"} {
		if pb[k] != want {
			t.Errorf("%s = %v, want %s", k, pb[k], want)
		}
	}
	if ev.Type != "payment.success" || ev.ID != "ORD-1" {
		t.Fatalf("ev = %+v", ev)
	}
	meta := ev.Data["simplepay"].(map[string]interface{})
	if meta["event_id"] != "WH-1" || meta["amount"] != int64(1234) || meta["subtype"] != "PAYMENT.CAPTURE.COMPLETED" {
		t.Errorf("meta = %v", meta)
	}
}

func TestPayPalWebhookFailClosed(t *testing.T) {
	var tokens int32
	status := `{"verification_status":"FAILURE"}`
	httpCalls := int32(0)
	_, p := paypalTestSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if paypalTokenReply(w, r, &tokens) {
			return
		}
		atomic.AddInt32(&httpCalls, 1)
		if status == "500" {
			w.WriteHeader(500)
			return
		}
		w.Write([]byte(status))
	})
	body := []byte(paypalTestWebhookBody)
	if _, err := p.VerifyWebhookHeaders(paypalWebhookHeaders(), body); err == nil {
		t.Error("FAILURE accepted")
	}
	status = `{}`
	if _, err := p.VerifyWebhookHeaders(paypalWebhookHeaders(), body); err == nil {
		t.Error("missing status accepted")
	}
	status = "500"
	if _, err := p.VerifyWebhookHeaders(paypalWebhookHeaders(), body); err == nil {
		t.Error("postback error accepted")
	}
	before := atomic.LoadInt32(&httpCalls)
	for _, h := range []string{"PayPal-Transmission-Id", "PayPal-Transmission-Time", "PayPal-Cert-Url", "PayPal-Transmission-Sig", "PayPal-Auth-Algo"} {
		hd := paypalWebhookHeaders()
		delete(hd, h)
		if _, err := p.VerifyWebhookHeaders(hd, body); err == nil {
			t.Errorf("missing %s accepted", h)
		}
	}
	for _, bad := range []string{"http://api.paypal.com/c", "https://evil.com/c", "https://paypal.com.evil.com/c",
		"https://evil.com/paypal.com", "https://api.paypal.com@evil.com/c", "https://api.paypal.com:8443/c", "https://notpaypal.com/c"} {
		hd := paypalWebhookHeaders()
		hd["PayPal-Cert-Url"] = bad
		if _, err := p.VerifyWebhookHeaders(hd, body); err == nil {
			t.Errorf("cert url %q accepted", bad)
		}
	}
	if _, err := p.VerifyWebhookHeaders(paypalWebhookHeaders(), []byte("not json")); err == nil {
		t.Error("non-JSON body accepted")
	}
	if atomic.LoadInt32(&httpCalls) != before {
		t.Error("local rejections must not call PayPal")
	}
}

func TestPayPalWebhookNoWebhookID(t *testing.T) {
	c, err := New(Config{Provider: "paypal", Providers: map[string]ProviderConfig{"paypal": {Provider: "paypal", APIKey: "a", SecretKey: "b"}}})
	if err != nil {
		t.Fatal(err)
	}
	vh := c.Provider("paypal").(interface {
		VerifyWebhookHeaders(map[string]string, []byte) (*WebhookEvent, error)
	})
	if _, err := vh.VerifyWebhookHeaders(paypalWebhookHeaders(), []byte(paypalTestWebhookBody)); err == nil {
		t.Fatal("must fail closed without webhook id")
	}
}

func TestPayPalWebhookTolerance(t *testing.T) {
	var tokens int32
	called := false
	_, p := paypalTestSetup(t, map[string]string{"webhook_tolerance": "5m"}, func(w http.ResponseWriter, r *http.Request) {
		if paypalTokenReply(w, r, &tokens) {
			return
		}
		called = true
		w.Write([]byte(`{"verification_status":"SUCCESS"}`))
	})
	ts, _ := time.Parse(time.RFC3339, "2024-05-06T07:08:09Z")
	p.now = func() time.Time { return ts.Add(10 * time.Minute) }
	if _, err := p.VerifyWebhookHeaders(paypalWebhookHeaders(), []byte(paypalTestWebhookBody)); err == nil || called {
		t.Fatalf("stale event must be refused before the postback (err=%v called=%v)", err, called)
	}
	p.now = func() time.Time { return ts.Add(time.Minute) }
	if _, err := p.VerifyWebhookHeaders(paypalWebhookHeaders(), []byte(paypalTestWebhookBody)); err != nil {
		t.Fatalf("fresh event: %v", err)
	}
}

func TestPayPalWebhookEventMapping(t *testing.T) {
	cases := map[string]string{
		"PAYMENT.CAPTURE.COMPLETED": "payment.success", "PAYMENT.CAPTURE.DECLINED": "payment.failed",
		"PAYMENT.CAPTURE.DENIED": "payment.failed", "PAYMENT.CAPTURE.REFUNDED": "payment.refunded",
		"PAYMENT.CAPTURE.REVERSED": "payment.refunded", "PAYMENT.AUTHORIZATION.VOIDED": "payment.expired",
		"PAYMENT.CAPTURE.PENDING": "payment.pending", "CHECKOUT.ORDER.APPROVED": "payment.pending",
	}
	for kind, want := range cases {
		ev, err := paypalParseEvent([]byte(`{"id":"E","event_type":"` + kind + `","resource":{"id":"R-1"}}`))
		if err != nil || ev.Type != want || ev.ID != "R-1" {
			t.Errorf("%s: %+v %v", kind, ev, err)
		}
	}
}

func TestPayPalMoneyConversion(t *testing.T) {
	if v, _ := paypalDecimal(1234, CurrencyUSD); v != "12.34" {
		t.Error(v)
	}
	if v, _ := paypalDecimal(5, CurrencyUSD); v != "0.05" {
		t.Error(v)
	}
	if _, err := paypalDecimal(5, CurrencyIDR); err == nil {
		t.Error("IDR must fail")
	}
	for _, c := range []struct {
		v  string
		n  int64
		ok bool
	}{{"12.34", 1234, true}, {"12", 1200, true}, {"12.3", 1230, true}, {"12.340", 1234, true}, {"12.345", 0, false}, {"-1.00", 0, false}, {"", 0, false}, {"a.bc", 0, false}} {
		n, _, ok := paypalMoney("USD", c.v)
		if ok != c.ok || n != c.n {
			t.Errorf("%q = %d,%v", c.v, n, ok)
		}
	}
	if _, _, ok := paypalMoney("IDR", "100"); ok {
		t.Error("IDR must not parse")
	}
}
