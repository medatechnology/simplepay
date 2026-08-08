package simplepay

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestXenditChargeVA(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "xendit"}, map[string]ProviderConfig{
		"xendit": {Provider: "xendit", APIKey: "xnd_development_key", WebhookSecret: "cb-token"},
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/invoices" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if u, p, ok := r.BasicAuth(); !ok || u != "xnd_development_key" || p != "" {
			t.Errorf("basic auth = %q/%q", u, p)
		}
		w.Write([]byte(`{
			"id":"inv-1","external_id":"ref-xen","status":"PENDING",
			"invoice_url":"https://checkout.xendit.co/web/inv-1","amount":15000,"currency":"IDR",
			"available_banks":[{"bank_code":"BCA","account_number":"1234567890","transfer_amount":15000}],
			"expiry_date":"2024-01-02T10:00:00Z"
		}`))
	})

	resp, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 15000, Currency: CurrencyIDR, ReferenceID: "ref-xen",
		PaymentMethod: PaymentMethodVirtualAccount, PaymentChannel: "bca",
		ExpiresIn: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if resp.Status != "pending" || resp.ProviderRef != "inv-1" || resp.Provider != "xendit" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.VirtualAccount == "" || resp.PaymentURL == "" || resp.ExpiresAt == nil {
		t.Fatalf("expected VA/url/expiry: %+v", resp)
	}
}

func TestXenditQRISAndStatus(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "xendit"}, map[string]ProviderConfig{
		"xendit": {Provider: "xendit", APIKey: "xnd_development_key"},
	}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/invoices" && r.Method == http.MethodPost:
			w.Write([]byte(`{"id":"inv-q","status":"PENDING","available_qr_codes":[{"qr_string":"000201010212..."}],"amount":10000,"currency":"IDR"}`))
		case r.URL.Path == "/v2/invoices/inv-q":
			w.Write([]byte(`{"id":"inv-q","status":"PAID","paid_amount":10000,"currency":"IDR","paid_at":"2024-01-01T09:00:00Z"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	resp, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 10000, Currency: CurrencyIDR, ReferenceID: "ref-q",
		PaymentMethod: PaymentMethodQRIS,
	})
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if resp.QRCodeURL == "" {
		t.Fatalf("expected QR code string: %+v", resp)
	}
	st, err := tc.client.GetPaymentStatus(context.Background(), "inv-q")
	if err != nil {
		t.Fatalf("GetPaymentStatus: %v", err)
	}
	if st.Status != "success" || st.Amount != 10000 || st.PaidAt == nil {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestXenditRefundCancel(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "xendit"}, map[string]ProviderConfig{
		"xendit": {Provider: "xendit", APIKey: "xnd_development_key"},
	}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/invoices/inv-1/refunds":
			w.Write([]byte(`{"id":"rf-x","status":"SUCCEEDED"}`))
		case r.URL.Path == "/v2/invoices/inv-1/expire":
			w.Write([]byte(`{"id":"inv-1","status":"EXPIRED"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	ref, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "inv-1", Amount: 5000, Currency: CurrencyIDR, Reason: "dup"})
	if err != nil || ref.Status != "success" {
		t.Fatalf("Refund = %+v, %v", ref, err)
	}
	can, err := tc.client.CancelPayment(context.Background(), "inv-1")
	if err != nil || can.Status != "expired" {
		t.Fatalf("Cancel = %+v, %v", can, err)
	}
}

func TestXenditWebhook(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "xendit"}, map[string]ProviderConfig{
		"xendit": {Provider: "xendit", APIKey: "xnd_development_key", WebhookSecret: "cb-token"},
	}, func(w http.ResponseWriter, r *http.Request) { t.Errorf("no call expected") })

	body := []byte(`{"id":"inv-1","external_id":"ref-xen","status":"PAID","amount":15000,"currency":"IDR"}`)
	ev, err := tc.client.VerifyWebhook(body, "cb-token")
	if err != nil {
		t.Fatalf("VerifyWebhook: %v", err)
	}
	if ev.Type != "payment.success" || ev.ID != "inv-1" {
		t.Fatalf("event = %+v", ev)
	}
	if _, err := tc.client.VerifyWebhook(body, "wrong-token"); err == nil {
		t.Fatal("expected token mismatch")
	}
	if _, err := tc.client.CreateCustomer(context.Background(), &CustomerRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("CreateCustomer: expected ErrNotSupported, got %v", err)
	}
}
