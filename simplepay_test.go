package simplepay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// testClient builds a Client with one or more providers backed by an httptest
// server and records requests.
type testClient struct {
	client  *Client
	handler *recordingHandler
}

type recordingHandler struct {
	h       http.HandlerFunc
	lastReq *http.Request
}

func (r *recordingHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.lastReq = req
	r.h(w, req)
}

func newTestClient(t *testing.T, cfg Config, providers map[string]ProviderConfig, handler http.HandlerFunc) *testClient {
	t.Helper()
	srv := httptest.NewServer(&recordingHandler{h: handler})
	t.Cleanup(srv.Close)
	for name, pcfg := range providers {
		pcfg.BaseURL = srv.URL
		providers[name] = pcfg
	}
	if cfg.Providers == nil {
		cfg.Providers = providers
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &testClient{client: c, handler: srv.Config.Handler.(*recordingHandler)}
}

func TestNewUnknownProvider(t *testing.T) {
	if _, err := New(Config{Provider: "nope"}); err == nil {
		t.Fatal("expected error for unknown provider")
	}
}

func TestNewNoProvider(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("expected error when no provider configured")
	}
}

func TestCardRoutingToStripe(t *testing.T) {
	var midtransHit, stripeHit bool
	tc := newTestClient(t, Config{
		Provider:     "midtrans",
		CardProvider: "stripe",
	}, map[string]ProviderConfig{
		"midtrans": {Provider: "midtrans", APIKey: "server-key"},
		"stripe":   {Provider: "stripe", APIKey: "sk_test"},
	}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/snap/v1/transactions":
			midtransHit = true
			w.Write([]byte(`{"token":"t","redirect_url":"https://midtrans.test/x"}`))
		case "/v1/checkout/sessions":
			stripeHit = true
			w.Write([]byte(`{"id":"cs_1","url":"https://stripe.test/x","status":"open","payment_status":"unpaid"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})

	// Non-card charge goes to the default provider (midtrans).
	if _, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 15000, Currency: CurrencyIDR, ReferenceID: "ref-1",
		PaymentMethod: PaymentMethodVirtualAccount, PaymentChannel: "bca",
	}); err != nil {
		t.Fatalf("VA charge: %v", err)
	}
	if !midtransHit || stripeHit {
		t.Fatalf("expected VA on midtrans only (midtrans=%v stripe=%v)", midtransHit, stripeHit)
	}

	// Card charge must go to Stripe.
	midtransHit, stripeHit = false, false
	if _, err := tc.client.Charge(context.Background(), &ChargeRequest{
		Amount: 100, Currency: CurrencyUSD, ReferenceID: "ref-2",
		PaymentMethod: PaymentMethodCard,
	}); err != nil {
		t.Fatalf("card charge: %v", err)
	}
	if stripeHit != true || midtransHit != false {
		t.Fatalf("expected card on stripe only (midtrans=%v stripe=%v)", midtransHit, stripeHit)
	}
}

func TestErrNotSupported(t *testing.T) {
	tc := newTestClient(t, Config{Provider: "midtrans"}, map[string]ProviderConfig{
		"midtrans": {Provider: "midtrans", APIKey: "server-key"},
	}, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no call expected, got %s %s", r.Method, r.URL.Path)
	})
	if _, err := tc.client.CreateCustomer(context.Background(), &CustomerRequest{Email: "a@b.c"}); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("expected ErrNotSupported, got %v", err)
	}
}

func TestCurrencyAmount(t *testing.T) {
	a := NewCurrencyAmount(15000, CurrencyIDR)
	if err := a.Validate(); err != nil {
		t.Fatalf("IDR 15000 should validate: %v", err)
	}
	if a.ProviderUnits() != 15000 {
		t.Fatalf("IDR provider units = %d, want 15000", a.ProviderUnits())
	}
	if err := NewCurrencyAmount(-1, CurrencyUSD).Validate(); err == nil {
		t.Fatal("negative amount should fail")
	}
	if err := NewCurrencyAmount(100, Currency("EUR")).Validate(); err == nil {
		t.Fatal("EUR should fail validation")
	}
}
