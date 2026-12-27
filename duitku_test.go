package simplepay

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestDuitkuEspayGatedStubsFailClosed(t *testing.T) {
	for _, name := range []string{"duitku", "espay"} {
		cfg := Config{Provider: name, Providers: map[string]ProviderConfig{name: {Provider: name}}}
		tc := newTestClient(t, cfg, cfg.Providers, func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("%s must not call the network", name)
		})
		if !tc.client.Supports(name) || tc.client.Provider(name).Name() != name {
			t.Fatalf("%s not registered", name)
		}
		ctx := context.Background()
		checks := map[string]error{}
		_, checks["charge"] = tc.client.Charge(ctx, &ChargeRequest{Amount: 1000, Currency: CurrencyIDR, ReferenceID: "r"})
		_, checks["status"] = tc.client.GetPaymentStatus(ctx, "r")
		_, checks["refund"] = tc.client.Refund(ctx, &RefundRequest{ProviderRef: "r"})
		_, checks["cancel"] = tc.client.CancelPayment(ctx, "r")
		_, checks["customer"] = tc.client.CreateCustomer(ctx, &CustomerRequest{})
		_, checks["link"] = tc.client.CreatePaymentLink(ctx, &ChargeRequest{})
		_, checks["webhook"] = tc.client.VerifyWebhook([]byte(`{}`), "sig")
		for op, err := range checks {
			if !errors.Is(err, ErrNotVerified) {
				t.Errorf("%s %s: err = %v, want ErrNotVerified", name, op, err)
			}
		}
	}
}
