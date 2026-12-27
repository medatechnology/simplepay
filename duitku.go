package simplepay

import (
	"context"
	"fmt"
	"net/http"
)

// duitkuProvider is a GATED stub: the vendor docs were unreachable when the
// Rust twin (meda-pay) was written, so nothing is implemented or guessed.
// Every operation fails closed with ErrNotVerified.
func init() {
	Register("duitku", newDuitku)
}

type duitkuProvider struct{}

func newDuitku(ProviderConfig, *http.Client) (Provider, error) { return &duitkuProvider{}, nil }

func duitkuNotVerified() error {
	return fmt.Errorf("simplepay: %w: duitku: not implemented/verified against the vendor's official docs yet", ErrNotVerified)
}

func (p *duitkuProvider) Name() string { return "duitku" }

func (p *duitkuProvider) Charge(context.Context, *ChargeRequest) (*ChargeResponse, error) {
	return nil, duitkuNotVerified()
}

func (p *duitkuProvider) GetPaymentStatus(context.Context, string) (*PaymentStatus, error) {
	return nil, duitkuNotVerified()
}

func (p *duitkuProvider) Refund(context.Context, *RefundRequest) (*RefundResponse, error) {
	return nil, duitkuNotVerified()
}

func (p *duitkuProvider) CancelPayment(context.Context, string) (*CancelResponse, error) {
	return nil, duitkuNotVerified()
}

func (p *duitkuProvider) CreateCustomer(context.Context, *CustomerRequest) (*CustomerResponse, error) {
	return nil, duitkuNotVerified()
}

func (p *duitkuProvider) CreatePaymentLink(context.Context, *ChargeRequest) (*ChargeResponse, error) {
	return nil, duitkuNotVerified()
}

func (p *duitkuProvider) VerifyWebhook([]byte, string) (*WebhookEvent, error) {
	return nil, duitkuNotVerified()
}
