package simplepay

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

func midtransSignature(orderID, statusCode, grossAmount, serverKey string) string {
	sum := sha512.Sum512([]byte(orderID + statusCode + grossAmount + serverKey))
	return hex.EncodeToString(sum[:])
}

func TestMidtransCharge(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "midtrans"}, map[string]ProviderConfig{
		"midtrans": {Provider: "midtrans", APIKey: "server-key"},
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/snap/v1/transactions" {
			t.Errorf("path = %s, want /snap/v1/transactions", r.URL.Path)
		}
		if u, p, ok := r.BasicAuth(); !ok || u != "server-key" || p != "" {
			t.Errorf("basic auth = %q/%q", u, p)
		}
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		td := body["transaction_details"].(map[string]interface{})
		if td["order_id"] != "ref-mid" || td["gross_amount"] != float64(15000) {
			t.Errorf("transaction_details = %v", td)
		}
		if body["payment_type"] != "bank_transfer" {
			t.Errorf("payment_type = %v", body["payment_type"])
		}
		bt := body["bank_transfer"].(map[string]interface{})
		if bt["banks"].([]interface{})[0] != "BCA" {
			t.Errorf("banks = %v", bt["banks"])
		}
		w.Write([]byte(`{"token":"snap-token","redirect_url":"https://app.sandbox.midtrans.com/snap/v4/transactions/abc"}`))
	})

	resp, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 15000, Currency: CurrencyIDR, ReferenceID: "ref-mid",
		Description:   "pkg_500k - monthly",
		PaymentMethod: PaymentMethodVirtualAccount, PaymentChannel: "bca",
		ExpiresIn: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if resp.Status != "pending" || resp.ProviderRef != "ref-mid" || resp.Provider != "midtrans" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.PaymentURL == "" {
		t.Fatal("expected redirect_url")
	}
}

func TestMidtransRejectsUSD(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "midtrans"}, map[string]ProviderConfig{
		"midtrans": {Provider: "midtrans", APIKey: "server-key"},
	}, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no call expected")
	})
	if _, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 100, Currency: CurrencyUSD, ReferenceID: "ref",
		PaymentMethod: PaymentMethodCard,
	}); err == nil {
		t.Fatal("expected USD rejection on midtrans")
	}
}

func TestMidtransStatus(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "midtrans"}, map[string]ProviderConfig{
		"midtrans": {Provider: "midtrans", APIKey: "server-key"},
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/ref-mid/status" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Write([]byte(`{"transaction_status":"settlement","status_code":"201","gross_amount":"15000","transaction_time":"2024-01-01 10:00:00"}`))
	})
	st, err := tc.client.GetPaymentStatus(context.Background(), "ref-mid")
	if err != nil {
		t.Fatalf("GetPaymentStatus: %v", err)
	}
	if st.Status != "success" || st.Amount != 15000 || st.Currency != CurrencyIDR || st.PaidAt == nil {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestMidtransRefundAndCancel(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "midtrans"}, map[string]ProviderConfig{
		"midtrans": {Provider: "midtrans", APIKey: "server-key"},
	}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/ref-mid/refund":
			w.Write([]byte(`{"status_code":"200","status_message":"refunded","refund_id":"rf1"}`))
		case "/v2/ref-mid/cancel":
			w.Write([]byte(`{"status_code":"200","status_message":"canceled"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	ref, err := tc.client.Refund(context.Background(), &RefundRequest{ProviderRef: "ref-mid", Amount: 5000, Currency: CurrencyIDR, Reason: "test"})
	if err != nil || ref.Status != "success" {
		t.Fatalf("Refund = %+v, %v", ref, err)
	}
	can, err := tc.client.CancelPayment(context.Background(), "ref-mid")
	if err != nil || can.Status != "canceled" {
		t.Fatalf("Cancel = %+v, %v", can, err)
	}
}

func TestMidtransWebhook(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "midtrans"}, map[string]ProviderConfig{
		"midtrans": {Provider: "midtrans", APIKey: "server-key"},
	}, func(w http.ResponseWriter, r *http.Request) { t.Errorf("no call expected") })

	body, _ := json.Marshal(map[string]interface{}{
		"order_id": "ref-mid", "status_code": "200", "gross_amount": "15000",
		"transaction_status": "capture", "transaction_id": "tx-123",
	})
	good := midtransSignature("ref-mid", "200", "15000", "server-key")
	ev, err := tc.client.VerifyWebhook(body, good)
	if err != nil {
		t.Fatalf("VerifyWebhook: %v", err)
	}
	if ev.Type != "payment.capture" || ev.ID != "ref-mid" {
		t.Fatalf("event = %+v", ev)
	}
	if _, err := tc.client.VerifyWebhook(body, "bad-signature"); err == nil {
		t.Fatal("expected signature mismatch error")
	}
	if _, err := tc.client.CreatePaymentLink(context.Background(), &ChargeRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("CreatePaymentLink: expected ErrNotSupported, got %v", err)
	}
}
