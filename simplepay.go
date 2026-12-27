// Package simplepay is a vendor-agnostic payment gateway wrapper. It exposes a
// master-set Provider interface (the union of capabilities across supported
// gateways); implementations that lack a capability return ErrNotSupported
// ("not applicable").
//
// Supported vendors: Midtrans, Xendit, Stripe. Credit-card payments are always
// routed to Stripe when a CardProvider is configured.
//
// All amounts are expressed in the smallest unit of the currency
// (CurrencyAmount): USD in cents, IDR in rupiah.
package simplepay

import (
	"errors"
	"time"
)

// PaymentMethod is the high-level payment method a charge is created with.
// Each implementation maps it to its own API shape.
type PaymentMethod string

const (
	PaymentMethodCard           PaymentMethod = "card"
	PaymentMethodVirtualAccount PaymentMethod = "virtual_account"
	PaymentMethodEWallet        PaymentMethod = "ewallet"
	PaymentMethodQRIS           PaymentMethod = "qris"
)

// ErrNotSupported is returned by an implementation for a master-set operation
// the underlying gateway does not provide.
var ErrNotSupported = errors.New("simplepay: operation not supported by this provider")

// ErrNotVerified is returned where a gateway's behavior cannot be confirmed
// from its official documentation (ambiguous or unreachable docs). It fails
// closed: the operation is refused instead of guessed. Wrap it with detail,
// e.g. fmt.Errorf("simplepay: %w: ipaymu webhook signature bytes are ambiguous", ErrNotVerified).
var ErrNotVerified = errors.New("simplepay: behavior not verified against vendor documentation")

// ChargeRequest is the normalized charge/checkout request understood by every
// provider implementation.
type ChargeRequest struct {
	Amount         int64    // smallest unit of Currency
	Currency       Currency // USD (cents) or IDR (rupiah)
	Description    string
	CustomerEmail  string
	CustomerName   string
	CustomerPhone  string
	PaymentMethod  PaymentMethod
	PaymentChannel string            // provider-specific channel (e.g. "bca", "gopay", "dana")
	SuccessURL     string            // where the customer returns after success
	FailureURL     string            // where the customer returns after failure/cancel
	ReferenceID    string            // our idempotency/reference key (mapped to provider order id)
	ExpiresIn      time.Duration     // payment validity window
	Metadata       map[string]string // arbitrary key/value attached to the payment
}

// ChargeResponse is the normalized result of a charge.
type ChargeResponse struct {
	Status         string     // pending | success | failed | expired
	Provider       string     // provider name (midtrans | xendit | stripe)
	ProviderRef    string     // provider-side payment id
	PaymentURL     string     // hosted checkout/redirect URL when available
	VirtualAccount string     // VA number when applicable
	QRCodeURL      string     // QRIS image/string URL when applicable
	ExpiresAt      *time.Time // payment expiry when known
}

// PaymentStatus is a normalized snapshot of a payment at the provider.
type PaymentStatus struct {
	ProviderRef string
	Status      string // pending | success | failed | expired
	Amount      int64
	Currency    Currency
	PaidAt      *time.Time
	Raw         map[string]interface{}
}

// RefundRequest asks the provider to refund part or all of a payment.
type RefundRequest struct {
	ProviderRef string
	Amount      int64 // smallest unit of Currency
	Currency    Currency
	Reason      string
}

// RefundResponse is the normalized refund result.
type RefundResponse struct {
	RefundID string
	Status   string // pending | success | failed
}

// CancelResponse is the normalized cancellation result.
type CancelResponse struct {
	Status string // canceled | expired
}

// CustomerRequest registers a customer with the provider (master-set capability).
type CustomerRequest struct {
	Email       string
	Name        string
	Phone       string
	ReferenceID string
	Metadata    map[string]string
}

// CustomerResponse returns the provider-side customer id.
type CustomerResponse struct {
	CustomerID string
}

// WebhookEvent is a normalized provider webhook event. Type uses the canonical
// values handled by consumers: "payment.success", "payment.failed",
// "payment.expired", plus provider-specific sub-types preserved in Data.
type WebhookEvent struct {
	Type string                 // normalized event type
	ID   string                 // provider event id (fallback: provider payment id)
	Data map[string]interface{} // raw event payload
	Raw  []byte                 // original request body
}
