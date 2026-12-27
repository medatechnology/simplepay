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

// Vectors computed independently with python3 (hmac(key=api_key, "POST:VA:"+sha256(body)+":api_key")),
// taken from the Rust tests.
const (
	ipaymuRedirectBody = `{"buyerName":"Budi","notifyUrl":"https://app.test/notify","paymentMethod":"qris","price":["15000"],"product":["pkg"],"qty":["1"],"referenceId":"ref-ipm"}`
	ipaymuRedirectSig  = "c43e9cb0f1b1bde758ea888cb01718617e9e18613fe8a52cdff688ee150f2501"
	ipaymuStatusBody   = `{"account":"1179000899","transactionId":3084673}`
	ipaymuStatusSig    = "19d505d4e7a23335534326c2b206d3a39078f0f18625d171d8a228585542426c"
)

func ipaymuOpts() map[string]string {
	return map[string]string{"notify_url": "https://app.test/notify", "timestamp_utc_offset_minutes": "420"}
}

func ipaymuTestClient(t *testing.T, opts map[string]string, handler http.HandlerFunc) *testClient {
	t.Helper()
	cfg := Config{Provider: "ipaymu", Providers: map[string]ProviderConfig{
		"ipaymu": {Provider: "ipaymu", APIKey: "ipm-api-key", SecretKey: "1179000899", Options: opts},
	}}
	return newTestClient(t, cfg, cfg.Providers, handler)
}

func TestIpaymuSignatureVectors(t *testing.T) {
	if got := ipaymuSignature("POST", "1179000899", "ipm-api-key", []byte(ipaymuRedirectBody)); got != ipaymuRedirectSig {
		t.Errorf("redirect sig = %s", got)
	}
	if got := ipaymuSignature("POST", "1179000899", "ipm-api-key", []byte(ipaymuStatusBody)); got != ipaymuStatusSig {
		t.Errorf("status sig = %s", got)
	}
}

func TestIpaymuRequiresBaseURLOutsideSandbox(t *testing.T) {
	if _, err := New(Config{Provider: "ipaymu", Providers: map[string]ProviderConfig{
		"ipaymu": {Provider: "ipaymu", APIKey: "k", SecretKey: "va"},
	}}); err == nil {
		t.Fatal("expected construction error without BaseURL")
	}
	if _, err := New(Config{Provider: "ipaymu", Providers: map[string]ProviderConfig{
		"ipaymu": {Provider: "ipaymu", APIKey: "k", SecretKey: "va", Sandbox: true},
	}}); err != nil {
		t.Fatalf("sandbox: %v", err)
	}
	if _, err := New(Config{Provider: "ipaymu", Providers: map[string]ProviderConfig{
		"ipaymu": {Provider: "ipaymu", APIKey: "k", SecretKey: "va", Sandbox: true, Options: map[string]string{"timestamp_utc_offset_minutes": "x"}},
	}}); err == nil {
		t.Fatal("expected error for non-integer offset")
	}
}

func TestIpaymuRedirectChargeSignedBody(t *testing.T) {
	tc := ipaymuTestClient(t, ipaymuOpts(), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/payment" || r.Method != http.MethodPost {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != ipaymuRedirectBody {
			t.Errorf("body = %s", body)
		}
		if r.Header.Get("va") != "1179000899" || r.Header.Get("signature") != ipaymuRedirectSig {
			t.Errorf("headers va=%q sig=%q", r.Header.Get("va"), r.Header.Get("signature"))
		}
		if ts := r.Header.Get("timestamp"); len(ts) != 14 {
			t.Errorf("timestamp = %q", ts)
		}
		w.Write([]byte(`{"Status":200,"Message":"success","Data":{"SessionID":"sess-1","Url":"https://sandbox.ipaymu.com/payment/sess-1"}}`))
	})
	resp, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 15000, Currency: CurrencyIDR, ReferenceID: "ref-ipm", Description: "pkg",
		PaymentMethod: PaymentMethodQRIS, CustomerName: "Budi",
	})
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if resp.ProviderRef != "sess-1" || resp.PaymentURL == "" || resp.Status != "pending" || resp.Provider != "ipaymu" {
		t.Fatalf("unexpected: %+v", resp)
	}
}

func TestIpaymuDirectCharge(t *testing.T) {
	tc := ipaymuTestClient(t, ipaymuOpts(), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/payment/direct" {
			t.Errorf("path = %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		var m map[string]interface{}
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		if m["paymentMethod"] != "va" || m["paymentChannel"] != "bca" || m["amount"] != float64(15000) || m["expired"] != float64(2) ||
			m["name"] != "Budi" || m["successUrl"] != "https://app.test/ok" || m["cancelUrl"] != "https://app.test/no" {
			t.Errorf("payload = %v", m)
		}
		if r.Header.Get("signature") != ipaymuSignature("POST", "1179000899", "ipm-api-key", body) {
			t.Errorf("signature does not match the sent bytes")
		}
		w.Write([]byte(`{"Status":200,"Data":{"TransactionId":3084673,"PaymentNo":"1179001234","QrString":""}}`))
	})
	resp, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 15000, Currency: CurrencyIDR, ReferenceID: "ref-ipm", PaymentMethod: PaymentMethodVirtualAccount, PaymentChannel: "BCA",
		CustomerName: "Budi", CustomerEmail: "b@x.com", CustomerPhone: "0812",
		SuccessURL: "https://app.test/ok", FailureURL: "https://app.test/no", ExpiresIn: 90 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Charge: %v", err)
	}
	if resp.ProviderRef != "3084673" || resp.VirtualAccount != "1179001234" {
		t.Fatalf("unexpected: %+v", resp)
	}
}

func TestIpaymuChargeGuards(t *testing.T) {
	tc := ipaymuTestClient(t, ipaymuOpts(), func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no HTTP call expected")
	})
	ctx := context.Background()
	if _, err := tc.client.Charge(ctx, &ChargeRequest{Amount: 100, Currency: CurrencyUSD, ReferenceID: "r"}); err == nil {
		t.Error("USD accepted")
	}
	if _, err := tc.client.Charge(ctx, &ChargeRequest{Amount: 100, ReferenceID: "r", PaymentChannel: "bca", PaymentMethod: PaymentMethodVirtualAccount, CustomerName: "B"}); err == nil {
		t.Error("direct without email/phone accepted")
	}
	_, err := tc.client.Charge(ctx, &ChargeRequest{Amount: 100, ReferenceID: "r", PaymentChannel: "dana", PaymentMethod: PaymentMethodEWallet, CustomerName: "B", CustomerEmail: "b@x.com", CustomerPhone: "1"})
	if !errors.Is(err, ErrNotVerified) {
		t.Errorf("ewallet direct err = %v", err)
	}
	nn := ipaymuTestClient(t, map[string]string{"timestamp_utc_offset_minutes": "420"}, func(w http.ResponseWriter, r *http.Request) {})
	if _, err := nn.client.Charge(ctx, &ChargeRequest{Amount: 100, ReferenceID: "r"}); err == nil {
		t.Error("missing notify_url accepted")
	}
	no := ipaymuTestClient(t, map[string]string{"notify_url": "https://x"}, func(w http.ResponseWriter, r *http.Request) {})
	if _, err := no.client.Charge(ctx, &ChargeRequest{Amount: 100, ReferenceID: "r"}); err == nil {
		t.Error("missing UTC offset accepted")
	}
}

func TestIpaymuStatus(t *testing.T) {
	code := 1
	tc := ipaymuTestClient(t, ipaymuOpts(), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/transaction" {
			t.Errorf("path = %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != ipaymuStatusBody || r.Header.Get("signature") != ipaymuStatusSig {
			t.Errorf("body=%s sig=%s", body, r.Header.Get("signature"))
		}
		b, _ := json.Marshal(map[string]interface{}{"Status": 200, "Data": map[string]interface{}{"Status": code}})
		w.Write(b)
	})
	want := map[int]string{1: "success", 6: "success", 7: "success", 0: "pending", -2: "expired"}
	for c, s := range want {
		code = c
		st, err := tc.client.GetPaymentStatus(context.Background(), "3084673")
		if err != nil || st.Status != s || st.Amount != 0 || st.PaidAt != nil {
			t.Errorf("code %d: st=%+v err=%v", c, st, err)
		}
	}
	code = 99
	if _, err := tc.client.GetPaymentStatus(context.Background(), "3084673"); !errors.Is(err, ErrNotVerified) {
		t.Errorf("unknown code err = %v", err)
	}
	if _, err := tc.client.GetPaymentStatus(context.Background(), "sess-1"); !errors.Is(err, ErrNotVerified) {
		t.Errorf("session id err = %v", err)
	}
}

func TestIpaymuWebhookFailsClosed(t *testing.T) {
	tc := ipaymuTestClient(t, ipaymuOpts(), func(w http.ResponseWriter, r *http.Request) {})
	if _, err := tc.client.VerifyWebhook([]byte(`{"trx_id":1}`), "sig"); !errors.Is(err, ErrNotVerified) {
		t.Errorf("VerifyWebhook err = %v", err)
	}
	p := tc.client.Provider("ipaymu").(*ipaymuProvider)
	if _, err := p.VerifyWebhookHeaders(map[string]string{"X-Signature": "s"}, []byte(`{}`)); !errors.Is(err, ErrNotVerified) {
		t.Errorf("VerifyWebhookHeaders err = %v", err)
	}
}

func TestIpaymuGatewayRejection(t *testing.T) {
	tc := ipaymuTestClient(t, ipaymuOpts(), func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"Status":401,"Message":"bad"}`))
	})
	if _, err := tc.client.Charge(context.Background(), &ChargeRequest{Amount: 100, ReferenceID: "r"}); err == nil {
		t.Fatal("expected rejection")
	}
}

func TestIpaymuUnsupportedOps(t *testing.T) {
	tc := ipaymuTestClient(t, ipaymuOpts(), func(w http.ResponseWriter, r *http.Request) {})
	ctx := context.Background()
	if _, err := tc.client.Refund(ctx, &RefundRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("refund: %v", err)
	}
	if _, err := tc.client.CancelPayment(ctx, "1"); !errors.Is(err, ErrNotSupported) {
		t.Errorf("cancel: %v", err)
	}
	if _, err := tc.client.CreateCustomer(ctx, &CustomerRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("customer: %v", err)
	}
	if _, err := tc.client.CreatePaymentLink(ctx, &ChargeRequest{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("link: %v", err)
	}
}
