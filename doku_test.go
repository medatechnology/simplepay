package simplepay

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"testing"
	"time"
)

func dokuTestClient(t *testing.T, handler http.HandlerFunc) *testClient {
	t.Helper()
	cfg := Config{
		Provider: "doku",
		Providers: map[string]ProviderConfig{
			"doku": {
				Provider:      "doku",
				APIKey:        "doku-client-id",
				SecretKey:     "doku-secret",
				WebhookSecret: "doku-webhook",
			},
		},
		HTTPClient: &http.Client{},
	}
	return newTestClient(t, cfg, cfg.Providers, handler)
}

func TestDokuCharge(t *testing.T) {
	tc := dokuTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/checkout/v1/payment" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("Client-Id") != "doku-client-id" {
			t.Errorf("client id = %q", r.Header.Get("Client-Id"))
		}
		if r.Header.Get("Signature") == "" || r.Header.Get("Digest") == "" {
			t.Errorf("missing signature headers")
		}
		w.Write([]byte(`{
			"message":["SUCCESS"],
			"response":{
				"order":{"invoice_number":"INV-1","amount":150000,"currency":"IDR"},
				"payment":{"url":"https://sandbox.doku.com/checkout/INV-1","payment_due_date":60},
				"transaction":{"status":"PENDING","date":"2024-01-01T09:00:00Z"}
			}
		}`))
	})

	resp, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 150000, Currency: CurrencyIDR, ReferenceID: "INV-1",
		Description: "Invoice INV-1", PaymentMethod: PaymentMethodEWallet,
		ExpiresIn: time.Hour,
	})
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if resp.Status != "pending" || resp.Provider != "doku" || resp.ProviderRef != "INV-1" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.PaymentURL == "" || resp.ExpiresAt == nil {
		t.Fatalf("expected url/expiry: %+v", resp)
	}
}

func TestDokuCardUnsupported(t *testing.T) {
	tc := dokuTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("doku must not be called for card charges")
	})
	_, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 1000, Currency: CurrencyUSD, ReferenceID: "INV-2",
		PaymentMethod: PaymentMethodCard,
	})
	if err == nil {
		t.Fatal("expected an error for card charges on doku")
	}
}

func TestDokuStatus(t *testing.T) {
	tc := dokuTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/orders/v1/status/INV-3" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Write([]byte(`{
			"order":{"amount":99000,"currency":"IDR"},
			"transaction":{"status":"SUCCESS","date":"2024-01-02T10:00:00Z"}
		}`))
	})
	st, err := tc.client.GetPaymentStatus(context.Background(), "INV-3")
	if err != nil {
		t.Fatalf("GetPaymentStatus: %v", err)
	}
	if st.Status != "success" || st.Amount != 99000 || st.PaidAt == nil {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestDokuWebhookBodyHMAC(t *testing.T) {
	tc := dokuTestClient(t, func(w http.ResponseWriter, r *http.Request) {})
	body := []byte(`{
		"order":{"invoice_number":"INV-4","amount":50000,"currency":"IDR"},
		"transaction":{"status":"SUCCESS","date":"2024-01-03T08:00:00Z"}
	}`)
	mac := hmac.New(sha256.New, []byte("doku-webhook"))
	mac.Write(body)
	sig := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	ev, err := tc.client.VerifyWebhook(body, sig)
	if err != nil {
		t.Fatalf("VerifyWebhook: %v", err)
	}
	if ev.Type != "payment.success" {
		t.Fatalf("type = %s", ev.Type)
	}
	if _, err := tc.client.VerifyWebhook(body, "wrong"); err == nil {
		t.Fatal("expected a signature mismatch")
	}
}

func TestDokuWebhookHeaders(t *testing.T) {
	cfg := Config{Provider: "doku", Providers: map[string]ProviderConfig{
		"doku": {Provider: "doku", APIKey: "doku-client-id", SecretKey: "doku-secret"},
	}}
	client, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	provider := client.Provider("doku").(*dokuProvider)
	headers := map[string]string{
		"Client-Id":         "doku-client-id",
		"Request-Id":        "req-1",
		"Request-Timestamp": "2024-01-03T08:00:00Z",
		"Request-Target":    "/notify",
	}
	body := []byte(`{"order":{"invoice_number":"INV-5","amount":1000},"transaction":{"status":"FAILED"}}`)
	headers["Digest"] = dokuDigest(body)
	headers["Signature"] = dokuSignature("doku-client-id", "req-1", "2024-01-03T08:00:00Z", "/notify", headers["Digest"], "doku-secret")

	ev, err := provider.VerifyWebhookHeaders(headers, body)
	if err != nil {
		t.Fatalf("VerifyWebhookHeaders: %v", err)
	}
	if ev.Type != "payment.failed" {
		t.Fatalf("type = %s", ev.Type)
	}
	headers["Signature"] = "HMAC-SHA256=deadbeef"
	if _, err := provider.VerifyWebhookHeaders(headers, body); err == nil {
		t.Fatal("expected a signature mismatch")
	}
}

func TestDokuUnsupportedOps(t *testing.T) {
	tc := dokuTestClient(t, func(w http.ResponseWriter, r *http.Request) {})
	if _, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "INV-1"}); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("refund err = %v", err)
	}
	if _, err := tc.client.CancelPayment(context.Background(), "INV-1"); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("cancel err = %v", err)
	}
}

func TestRoutingPinsProviderByCurrency(t *testing.T) {
	cfg := Config{
		Provider: "xendit",
		Providers: map[string]ProviderConfig{
			"xendit": {Provider: "xendit", APIKey: "xnd_key"},
			"stripe": {Provider: "stripe", APIKey: "sk_test"},
		},
		CardProvider: "stripe",
		Routing: []Route{
			{Provider: "xendit", Currency: CurrencyIDR, Method: PaymentMethodVirtualAccount},
		},
	}
	client, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := client.ProviderForCharge(&ChargeRequest{Currency: CurrencyIDR, PaymentMethod: PaymentMethodVirtualAccount}); got != "xendit" {
		t.Fatalf("IDR VA routed to %q", got)
	}
	if got := client.ProviderForCharge(&ChargeRequest{Currency: CurrencyUSD, PaymentMethod: PaymentMethodCard}); got != "stripe" {
		t.Fatalf("card routed to %q", got)
	}
	if names := client.ProviderNames(); len(names) != 2 || names[0] != "stripe" || names[1] != "xendit" {
		t.Fatalf("names = %v", names)
	}
}
