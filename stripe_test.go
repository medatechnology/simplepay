package simplepay

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func stripeSignature(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(fmt.Sprintf("%d.", ts)))
	mac.Write(body)
	return fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))
}

func TestStripeCharge(t *testing.T) {
	var captured map[string]interface{}
	tc := newTestClient(t, Config{Provider: "stripe"}, map[string]ProviderConfig{
		"stripe": {Provider: "stripe", APIKey: "sk_test_x", WebhookSecret: "whsec_test"},
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/checkout/sessions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk_test_x" {
			t.Errorf("auth = %q", got)
		}
		json.NewDecoder(r.Body).Decode(&captured)
		w.Write([]byte(`{"id":"cs_1","url":"https://checkout.stripe.com/c/pay/cs_1","status":"open","payment_status":"unpaid","expires_at":1760000000}`))
	})

	resp, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 15000, Currency: CurrencyIDR, ReferenceID: "ref-str",
		Description: "pkg_500k", CustomerEmail: "c@x.com",
		PaymentMethod: PaymentMethodCard, SuccessURL: "https://app.com/done",
		ExpiresIn: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if resp.Status != "pending" || resp.ProviderRef != "cs_1" || resp.Provider != "stripe" || resp.PaymentURL == "" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.ExpiresAt == nil {
		t.Fatal("expected expiry")
	}
	// Stripe IDR is two-decimal: 15000 rupiah is sent as 1500000; currency lowercase.
	li := captured["line_items"].([]interface{})[0].(map[string]interface{})
	pd := li["price_data"].(map[string]interface{})
	if pd["currency"] != "idr" || pd["unit_amount"] != float64(1500000) {
		t.Fatalf("price_data = %v", pd)
	}
	if !strings.Contains(captured["success_url"].(string), "{CHECKOUT_SESSION_ID}") {
		t.Fatalf("success_url missing placeholder: %v", captured["success_url"])
	}
}

func TestStripeStatus(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "stripe"}, map[string]ProviderConfig{
		"stripe": {Provider: "stripe", APIKey: "sk_test_x"},
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/checkout/sessions/cs_1" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Write([]byte(`{"id":"cs_1","status":"complete","payment_status":"paid","amount_total":100,"currency":"usd","created":1700000000}`))
	})
	st, err := tc.client.GetPaymentStatus(context.Background(), "cs_1")
	if err != nil {
		t.Fatalf("GetPaymentStatus: %v", err)
	}
	if st.Status != "success" || st.Amount != 100 || st.Currency != CurrencyUSD || st.PaidAt == nil {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestStripeRefundCancel(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "stripe"}, map[string]ProviderConfig{
		"stripe": {Provider: "stripe", APIKey: "sk_test_x"},
	}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/checkout/sessions/cs_1" && r.Method == http.MethodGet:
			w.Write([]byte(`{"id":"cs_1","payment_intent":"pi_1"}`))
		case r.URL.Path == "/v1/refunds":
			w.Write([]byte(`{"id":"re_1","status":"succeeded"}`))
		case r.URL.Path == "/v1/checkout/sessions/cs_1/expire":
			w.Write([]byte(`{"id":"cs_1","status":"expired"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	ref, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "cs_1", Amount: 50, Currency: CurrencyUSD, Reason: "test"})
	if err != nil || ref.Status != "success" {
		t.Fatalf("Refund = %+v, %v", ref, err)
	}
	can, err := tc.client.CancelPayment(context.Background(), "cs_1")
	if err != nil || can.Status != "expired" {
		t.Fatalf("Cancel = %+v, %v", can, err)
	}
}

func TestStripeCustomersAndPaymentLinks(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "stripe"}, map[string]ProviderConfig{
		"stripe": {Provider: "stripe", APIKey: "sk_test_x"},
	}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/customers":
			w.Write([]byte(`{"id":"cus_1"}`))
		case "/v1/payment_links":
			w.Write([]byte(`{"id":"pl_1","url":"https://buy.stripe.com/xxx"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	cust, err := tc.client.CreateCustomer(context.Background(), &CustomerRequest{Email: "a@b.c", Name: "A"})
	if err != nil || cust.CustomerID != "cus_1" {
		t.Fatalf("CreateCustomer = %+v, %v", cust, err)
	}
	pl, err := tc.client.CreatePaymentLink(context.Background(), &ChargeRequest{
		Amount: 100, Currency: CurrencyUSD, Description: "link", SuccessURL: "https://app.com/done",
	})
	if err != nil || pl.PaymentURL == "" {
		t.Fatalf("CreatePaymentLink = %+v, %v", pl, err)
	}
}

func TestStripeWebhook(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "stripe"}, map[string]ProviderConfig{
		"stripe": {Provider: "stripe", APIKey: "sk_test_x", WebhookSecret: "whsec_test"},
	}, func(w http.ResponseWriter, r *http.Request) { t.Errorf("no call expected") })

	body := []byte(`{"id":"evt_1","type":"checkout.session.completed","data":{"object":{"id":"cs_9","payment_status":"paid"}}}`)
	ts := time.Now().Unix()
	ev, err := tc.client.VerifyWebhook(body, stripeSignature("whsec_test", ts, body))
	if err != nil {
		t.Fatalf("VerifyWebhook: %v", err)
	}
	if ev.Type != "payment.success" || ev.ID != "cs_9" {
		t.Fatalf("event = %+v", ev)
	}
	if _, err := tc.client.VerifyWebhook(body, stripeSignature("whsec_wrong", ts, body)); err == nil {
		t.Fatal("expected signature mismatch")
	}

	expired := []byte(`{"id":"evt_2","type":"checkout.session.expired","data":{"object":{"id":"cs_10"}}}`)
	ev, err = tc.client.VerifyWebhook(expired, stripeSignature("whsec_test", ts, expired))
	if err != nil || ev.Type != "payment.expired" {
		t.Fatalf("expired event = %+v, %v", ev, err)
	}
}

func TestStripeIDRUnits(t *testing.T) {
	std := &stripeProvider{}
	legacy := &stripeProvider{idrZeroDecimal: true}
	if got := std.wireAmount(15000, CurrencyIDR); got != 1500000 {
		t.Fatalf("IDR out = %d, want 1500000", got)
	}
	if got := std.localAmount(1500000, CurrencyIDR); got != 15000 {
		t.Fatalf("IDR back = %d, want 15000", got)
	}
	if got := std.wireAmount(1099, CurrencyUSD); got != 1099 {
		t.Fatalf("USD must be unchanged, got %d", got)
	}
	if got := legacy.wireAmount(15000, CurrencyIDR); got != 15000 {
		t.Fatalf("legacy IDR must pass through, got %d", got)
	}
	p, err := newStripe(ProviderConfig{APIKey: "sk", Options: map[string]string{"idr_zero_decimal": "true"}}, nil)
	if err != nil || !p.(*stripeProvider).idrZeroDecimal {
		t.Fatalf("option not honored: %v", err)
	}
}
