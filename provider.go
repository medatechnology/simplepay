package simplepay

import (
	"context"
	"fmt"
	"net/http"
)

// Provider is the master-set payment interface. It is the union of the
// capabilities of the supported gateways (Midtrans, Xendit, Stripe); a
// gateway that cannot perform an operation returns ErrNotSupported. It is
// also the seam where per-tenant platform routing (sub-account / split
// settlement, used by surepayment-saas) attaches later.
type Provider interface {
	// Name returns the provider key ("midtrans", "xendit", "stripe").
	Name() string

	// Charge creates a payment/checkout and returns the normalized response.
	Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error)

	// GetPaymentStatus retrieves a payment's status by provider reference.
	GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error)

	// Refund refunds part or all of a payment.
	Refund(ctx context.Context, req *RefundRequest) (*RefundResponse, error)

	// CancelPayment cancels/expires a pending payment.
	CancelPayment(ctx context.Context, providerRef string) (*CancelResponse, error)

	// CreateCustomer registers a customer (master-set; may be unsupported).
	CreateCustomer(ctx context.Context, req *CustomerRequest) (*CustomerResponse, error)

	// CreatePaymentLink creates a hosted payment link (master-set; may be unsupported).
	CreatePaymentLink(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error)

	// VerifyWebhook authenticates and parses a provider webhook payload.
	VerifyWebhook(body []byte, signature string) (*WebhookEvent, error)
}

// ProviderConfig carries the credentials for one provider instance.
type ProviderConfig struct {
	Provider      string // provider key
	APIKey        string
	SecretKey     string
	WebhookSecret string
	Sandbox       bool
	// BaseURL overrides the default API base URL (mainly for tests/proxies).
	BaseURL string
}

// Config configures the simplepay Client.
type Config struct {
	// Provider is the default provider key ("midtrans", "xendit", "stripe").
	Provider string
	APIKey   string
	SecretKey   string
	WebhookSecret string
	Sandbox      bool

	// Providers optionally configures multiple provider instances, keyed by
	// provider name. When set, the top-level credential fields are ignored.
	Providers map[string]ProviderConfig

	// CardProvider selects the provider used for PaymentMethodCard charges
	// (credit cards always via Stripe). Defaults to "stripe" when available.
	CardProvider string

	// HTTPClient overrides the HTTP transport (tests/proxies).
	HTTPClient *http.Client
}

// Client is the facade over one or more Provider implementations. Most callers
// use a single default provider; card charges route to the card provider.
type Client struct {
	defaultProvider Provider
	cardProvider    Provider
	providers       map[string]Provider
	cfg             Config
}

// providerRegistry maps provider keys to constructors. Implementations
// register themselves in init().
var providerRegistry = map[string]func(cfg ProviderConfig, httpClient *http.Client) (Provider, error){}

// Register adds a provider constructor to the registry. Called by vendor
// implementations in their init().
func Register(name string, ctor func(cfg ProviderConfig, httpClient *http.Client) (Provider, error)) {
	providerRegistry[name] = ctor
}

// New builds a Client from cfg, constructing the configured provider(s).
func New(cfg Config) (*Client, error) {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}

	c := &Client{
		providers: map[string]Provider{},
		cfg:       cfg,
	}

	if len(cfg.Providers) > 0 {
		for name, pcfg := range cfg.Providers {
			if pcfg.Provider == "" {
				pcfg.Provider = name
			}
			ctor, ok := providerRegistry[pcfg.Provider]
			if !ok {
				return nil, fmt.Errorf("simplepay: unknown provider %q (registered: midtrans, xendit, stripe)", pcfg.Provider)
			}
			p, err := ctor(pcfg, httpClient)
			if err != nil {
				return nil, fmt.Errorf("simplepay: init provider %q: %w", pcfg.Provider, err)
			}
			c.providers[name] = p
			if pcfg.Provider == cfg.Provider {
				c.defaultProvider = p
			}
		}
		if c.defaultProvider == nil {
			return nil, fmt.Errorf("simplepay: default provider %q not among configured providers", cfg.Provider)
		}
	} else {
		if cfg.Provider == "" {
			return nil, fmt.Errorf("simplepay: no provider configured")
		}
		ctor, ok := providerRegistry[cfg.Provider]
		if !ok {
			return nil, fmt.Errorf("simplepay: unknown provider %q (registered: midtrans, xendit, stripe)", cfg.Provider)
		}
		p, err := ctor(ProviderConfig{
			Provider:      cfg.Provider,
			APIKey:        cfg.APIKey,
			SecretKey:     cfg.SecretKey,
			WebhookSecret: cfg.WebhookSecret,
			Sandbox:       cfg.Sandbox,
		}, httpClient)
		if err != nil {
			return nil, err
		}
		c.defaultProvider = p
		c.providers[cfg.Provider] = p
	}

	// Card provider: explicit override, else default provider if it is stripe.
	if cfg.CardProvider != "" {
		if p, ok := c.providers[cfg.CardProvider]; ok {
			c.cardProvider = p
		} else {
			return nil, fmt.Errorf("simplepay: card provider %q not among configured providers", cfg.CardProvider)
		}
	} else if c.defaultProvider.Name() == "stripe" {
		c.cardProvider = c.defaultProvider
	}

	return c, nil
}

// ProviderName returns the default provider key.
func (c *Client) ProviderName() string { return c.defaultProvider.Name() }

// Provider returns a specific configured provider, or nil.
func (c *Client) Provider(name string) Provider { return c.providers[name] }

// providerFor routes a charge: card payments go to the card provider.
func (c *Client) providerFor(method PaymentMethod) Provider {
	if method == PaymentMethodCard && c.cardProvider != nil {
		return c.cardProvider
	}
	return c.defaultProvider
}

// Charge creates a payment with the default (or card) provider.
func (c *Client) Charge(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	return c.providerFor(req.PaymentMethod).Charge(ctx, req)
}

// GetPaymentStatus delegates to the default provider.
func (c *Client) GetPaymentStatus(ctx context.Context, providerRef string) (*PaymentStatus, error) {
	return c.defaultProvider.GetPaymentStatus(ctx, providerRef)
}

// Refund delegates to the default provider.
func (c *Client) Refund(ctx context.Context, req *RefundRequest) (*RefundResponse, error) {
	return c.defaultProvider.Refund(ctx, req)
}

// CancelPayment delegates to the default provider.
func (c *Client) CancelPayment(ctx context.Context, providerRef string) (*CancelResponse, error) {
	return c.defaultProvider.CancelPayment(ctx, providerRef)
}

// CreateCustomer delegates to the default provider.
func (c *Client) CreateCustomer(ctx context.Context, req *CustomerRequest) (*CustomerResponse, error) {
	return c.defaultProvider.CreateCustomer(ctx, req)
}

// CreatePaymentLink delegates to the default provider.
func (c *Client) CreatePaymentLink(ctx context.Context, req *ChargeRequest) (*ChargeResponse, error) {
	return c.defaultProvider.CreatePaymentLink(ctx, req)
}

// VerifyWebhook delegates to the default provider. The signature parameter is
// the gateway-specific signature header value (X-Callback-Token,
// X-Midtrans-Signature or Stripe-Signature).
func (c *Client) VerifyWebhook(body []byte, signature string) (*WebhookEvent, error) {
	return c.defaultProvider.VerifyWebhook(body, signature)
}
