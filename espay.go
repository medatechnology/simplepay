package simplepay

import (
	"context"
	"fmt"
	"net/http"
)

// espayProvider is a GATED stub: the vendor docs were unreachable when the
// Rust twin (meda-pay) was written, so nothing is implemented or guessed.
// Every operation fails closed with ErrNotVerified.
func init() {
	Register("espay", newEspay)
}

type espayProvider struct{}

func newEspay(ProviderConfig, *http.Client) (Provider, error) { return &espayProvider{}, nil }

func espayNotVerified() error {
	return fmt.Errorf("simplepay: %w: espay: not implemented/verified against the vendor's official docs yet", ErrNotVerified)
}

func (p *espayProvider) Name() string { return "espay" }

func (p *espayProvider) Charge(context.Context, *ChargeRequest) (*ChargeResponse, error) {
	return nil, espayNotVerified()
}

func (p *espayProvider) GetPaymentStatus(context.Context, string) (*PaymentStatus, error) {
	return nil, espayNotVerified()
}

func (p *espayProvider) Refund(context.Context, *RefundRequest) (*RefundResponse, error) {
	return nil, espayNotVerified()
}

func (p *espayProvider) CancelPayment(context.Context, string) (*CancelResponse, error) {
	return nil, espayNotVerified()
}

func (p *espayProvider) CreateCustomer(context.Context, *CustomerRequest) (*CustomerResponse, error) {
	return nil, espayNotVerified()
}

func (p *espayProvider) CreatePaymentLink(context.Context, *ChargeRequest) (*ChargeResponse, error) {
	return nil, espayNotVerified()
}

func (p *espayProvider) VerifyWebhook([]byte, string) (*WebhookEvent, error) {
	return nil, espayNotVerified()
}
