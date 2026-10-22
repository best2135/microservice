// Package shopclient is the driven adapter behind port.Shop: it calls the
// services' public REST APIs exactly as a client would, as the end user
// (the caller's bearer token is forwarded), and batches product lookups
// through inventory's gRPC GetProducts.
//
// Going through the public APIs (not the services' databases, not
// privileged internal endpoints) means the gateway can't see or do anything
// the user couldn't: authorization stays in the services.
package shopclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/drew/microservice/internal/gateway/core/domain"
	"github.com/drew/microservice/internal/gateway/core/port"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/httpx"
	inventoryv1 "github.com/drew/microservice/pkg/pb/inventory/v1"
)

// URLs are the services' base URLs, e.g. http://order:8080.
type URLs struct {
	Order, Inventory, Cart, Customer, Payment, Shipping, Notification string
}

// Client implements port.Shop.
type Client struct {
	http      *http.Client
	urls      URLs
	inventory inventoryv1.InventoryServiceClient
}

var _ port.Shop = (*Client)(nil)

// New returns a client. httpClient should propagate trace context (an
// otelhttp transport) and have a timeout.
func New(urls URLs, httpClient *http.Client, inventory inventoryv1.InventoryServiceClient) *Client {
	return &Client{http: httpClient, urls: urls, inventory: inventory}
}

// ---- catalogue ------------------------------------------------------------------

type productJSON struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	PriceCents        int64  `json:"price_cents"`
	Stock             int    `json:"stock"`
	LowStockThreshold int    `json:"low_stock_threshold"`
}

func (p productJSON) domain() domain.Product {
	return domain.Product{ID: p.ID, Name: p.Name, PriceCents: p.PriceCents, Stock: p.Stock, LowStockThreshold: p.LowStockThreshold}
}

func (c *Client) Products(ctx context.Context) ([]domain.Product, error) {
	var out struct {
		Products []productJSON `json:"products"`
	}
	if err := c.do(ctx, http.MethodGet, c.urls.Inventory, "/v1/products", nil, &out); err != nil {
		return nil, err
	}
	ps := make([]domain.Product, len(out.Products))
	for i, p := range out.Products {
		ps[i] = p.domain()
	}
	return ps, nil
}

func (c *Client) Product(ctx context.Context, id string) (domain.Product, error) {
	var p productJSON
	err := c.do(ctx, http.MethodGet, c.urls.Inventory, "/v1/products/"+url.PathEscape(id), nil, &p)
	return p.domain(), err
}

func (c *Client) ProductsByID(ctx context.Context, ids []string) (map[string]domain.Product, error) {
	resp, err := c.inventory.GetProducts(ctx, &inventoryv1.GetProductsRequest{Ids: ids})
	switch status.Code(err) {
	case codes.OK:
	case codes.NotFound:
		// One unknown ID fails the whole batch; fall back to asking one by
		// one so the others still resolve. (Products are never deleted, so
		// this is rare.)
		return c.productsOneByOne(ctx, ids)
	case codes.InvalidArgument:
		return nil, &domain.BackendError{Kind: domain.ErrInvalidInput, Detail: status.Convert(err).Message()}
	default:
		return nil, fmt.Errorf("%w: inventory: %s", domain.ErrUnavailable, status.Convert(err).Message())
	}
	out := make(map[string]domain.Product, len(resp.GetProducts()))
	for _, p := range resp.GetProducts() {
		out[p.GetId()] = domain.Product{
			ID: p.GetId(), Name: p.GetName(), PriceCents: p.GetPriceCents(),
			Stock: int(p.GetStock()), LowStockThreshold: int(p.GetLowStockThreshold()),
		}
	}
	return out, nil
}

func (c *Client) productsOneByOne(ctx context.Context, ids []string) (map[string]domain.Product, error) {
	out := make(map[string]domain.Product, len(ids))
	for _, id := range ids {
		p, err := c.Product(ctx, id)
		switch {
		case errors.Is(err, domain.ErrNotFound):
		case err != nil:
			return nil, err
		default:
			out[id] = p
		}
	}
	return out, nil
}

func (c *Client) CreateProduct(ctx context.Context, in domain.ProductInput) (domain.Product, error) {
	body := map[string]any{"name": in.Name, "price_cents": in.PriceCents, "stock": in.Stock}
	if in.LowStockThreshold != nil {
		body["low_stock_threshold"] = *in.LowStockThreshold
	}
	var p productJSON
	err := c.do(ctx, http.MethodPost, c.urls.Inventory, "/v1/products", body, &p)
	return p.domain(), err
}

// ---- customer -------------------------------------------------------------------

type addressJSON struct {
	Name       string `json:"name"`
	Line1      string `json:"line1"`
	Line2      string `json:"line2,omitempty"`
	City       string `json:"city"`
	PostalCode string `json:"postal_code"`
	Country    string `json:"country"`
}

func (a addressJSON) domain() domain.Address {
	return domain.Address{Name: a.Name, Line1: a.Line1, Line2: a.Line2, City: a.City, PostalCode: a.PostalCode, Country: a.Country}
}

func toAddressJSON(a domain.Address) addressJSON {
	return addressJSON{Name: a.Name, Line1: a.Line1, Line2: a.Line2, City: a.City, PostalCode: a.PostalCode, Country: a.Country}
}

type customerJSON struct {
	ID              string       `json:"id"`
	Name            string       `json:"name"`
	Email           string       `json:"email"`
	ShippingAddress *addressJSON `json:"shipping_address"`
	CreatedAt       time.Time    `json:"created_at"`
	UpdatedAt       time.Time    `json:"updated_at"`
}

func (c customerJSON) domain() domain.Customer {
	out := domain.Customer{ID: c.ID, Name: c.Name, Email: c.Email, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt}
	if c.ShippingAddress != nil {
		a := c.ShippingAddress.domain()
		out.ShippingAddress = &a
	}
	return out
}

func (c *Client) Me(ctx context.Context) (domain.Customer, error) {
	var out customerJSON
	err := c.do(ctx, http.MethodGet, c.urls.Customer, "/v1/customers/me", nil, &out)
	return out.domain(), err
}

func (c *Client) UpdateProfile(ctx context.Context, in domain.ProfileInput) (domain.Customer, error) {
	body := struct {
		Name            string       `json:"name"`
		Email           string       `json:"email"`
		ShippingAddress *addressJSON `json:"shipping_address"`
	}{Name: in.Name, Email: in.Email}
	if in.ShippingAddress != nil {
		a := toAddressJSON(*in.ShippingAddress)
		body.ShippingAddress = &a
	}
	var out customerJSON
	err := c.do(ctx, http.MethodPut, c.urls.Customer, "/v1/customers/me", body, &out)
	return out.domain(), err
}

// ---- cart -----------------------------------------------------------------------

type cartJSON struct {
	Items []struct {
		ProductID      string `json:"product_id"`
		Name           string `json:"name"`
		Quantity       int    `json:"quantity"`
		UnitPriceCents int64  `json:"unit_price_cents"`
		SubtotalCents  int64  `json:"subtotal_cents"`
	} `json:"items"`
	CouponCode    string    `json:"coupon_code"`
	SubtotalCents int64     `json:"subtotal_cents"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (c cartJSON) domain() domain.Cart {
	out := domain.Cart{CouponCode: c.CouponCode, SubtotalCents: c.SubtotalCents, UpdatedAt: c.UpdatedAt,
		Items: make([]domain.CartItem, len(c.Items))}
	for i, it := range c.Items {
		out.Items[i] = domain.CartItem{ProductID: it.ProductID, Name: it.Name, Quantity: it.Quantity,
			UnitPriceCents: it.UnitPriceCents, SubtotalCents: it.SubtotalCents}
	}
	return out
}

func (c *Client) cartCall(ctx context.Context, method, path string, body any) (domain.Cart, error) {
	var out cartJSON
	err := c.do(ctx, method, c.urls.Cart, path, body, &out)
	return out.domain(), err
}

func (c *Client) Cart(ctx context.Context) (domain.Cart, error) {
	return c.cartCall(ctx, http.MethodGet, "/v1/cart", nil)
}

func (c *Client) SetCartItem(ctx context.Context, productID string, quantity int) (domain.Cart, error) {
	return c.cartCall(ctx, http.MethodPut, "/v1/cart/items/"+url.PathEscape(productID), map[string]int{"quantity": quantity})
}

func (c *Client) SetCartCoupon(ctx context.Context, code string) (domain.Cart, error) {
	return c.cartCall(ctx, http.MethodPut, "/v1/cart/coupon", map[string]string{"code": code})
}

func (c *Client) ClearCart(ctx context.Context) error {
	return c.do(ctx, http.MethodDelete, c.urls.Cart, "/v1/cart", nil, nil)
}

func (c *Client) Checkout(ctx context.Context) (string, error) {
	var out struct {
		OrderID string `json:"order_id"`
	}
	err := c.do(ctx, http.MethodPost, c.urls.Cart, "/v1/cart/checkout", nil, &out)
	return out.OrderID, err
}

// ---- orders ---------------------------------------------------------------------

type orderJSON struct {
	ID            string `json:"id"`
	CustomerID    string `json:"customer_id"`
	Status        string `json:"status"`
	FailureReason string `json:"failure_reason"`
	Items         []struct {
		ProductID      string `json:"product_id"`
		Name           string `json:"name"`
		Quantity       int    `json:"quantity"`
		UnitPriceCents int64  `json:"unit_price_cents"`
		SubtotalCents  int64  `json:"subtotal_cents"`
	} `json:"items"`
	SubtotalCents   int64       `json:"subtotal_cents"`
	CouponCode      string      `json:"coupon_code"`
	DiscountCents   int64       `json:"discount_cents"`
	TotalCents      int64       `json:"total_cents"`
	ShippingAddress addressJSON `json:"shipping_address"`
	CreatedAt       time.Time   `json:"created_at"`
	UpdatedAt       time.Time   `json:"updated_at"`
}

func (o orderJSON) domain() domain.Order {
	out := domain.Order{
		ID: o.ID, CustomerID: o.CustomerID, Status: domain.OrderStatus(o.Status), FailureReason: o.FailureReason,
		SubtotalCents: o.SubtotalCents, CouponCode: o.CouponCode, DiscountCents: o.DiscountCents, TotalCents: o.TotalCents,
		ShippingAddress: o.ShippingAddress.domain(), CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt,
		Items: make([]domain.OrderItem, len(o.Items)),
	}
	for i, it := range o.Items {
		out.Items[i] = domain.OrderItem{ProductID: it.ProductID, Name: it.Name, Quantity: it.Quantity,
			UnitPriceCents: it.UnitPriceCents, SubtotalCents: it.SubtotalCents}
	}
	return out
}

func (c *Client) PlaceOrder(ctx context.Context, in domain.PlaceOrderInput) (domain.Order, error) {
	type line struct {
		ProductID string `json:"product_id"`
		Quantity  int    `json:"quantity"`
	}
	body := struct {
		Items      []line `json:"items"`
		CouponCode string `json:"coupon_code,omitempty"`
	}{CouponCode: in.CouponCode, Items: make([]line, len(in.Items))}
	for i, l := range in.Items {
		body.Items[i] = line{l.ProductID, l.Quantity}
	}
	var out orderJSON
	err := c.do(withIdempotencyKey(ctx, in.IdempotencyKey), http.MethodPost, c.urls.Order, "/v1/orders", body, &out)
	return out.domain(), err
}

func (c *Client) Order(ctx context.Context, id string) (domain.Order, error) {
	var out orderJSON
	err := c.do(ctx, http.MethodGet, c.urls.Order, "/v1/orders/"+url.PathEscape(id), nil, &out)
	return out.domain(), err
}

func (c *Client) Orders(ctx context.Context, limit int) ([]domain.Order, error) {
	path := "/v1/orders"
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}
	var out struct {
		Orders []orderJSON `json:"orders"`
	}
	if err := c.do(ctx, http.MethodGet, c.urls.Order, path, nil, &out); err != nil {
		return nil, err
	}
	os := make([]domain.Order, len(out.Orders))
	for i, o := range out.Orders {
		os[i] = o.domain()
	}
	return os, nil
}

func (c *Client) CancelOrder(ctx context.Context, id string) (domain.Order, error) {
	var out orderJSON
	err := c.do(ctx, http.MethodPost, c.urls.Order, "/v1/orders/"+url.PathEscape(id)+"/cancel", nil, &out)
	return out.domain(), err
}

// ---- payment, shipment ----------------------------------------------------------

func (c *Client) Payment(ctx context.Context, orderID string) (domain.Payment, error) {
	var out struct {
		OrderID       string    `json:"order_id"`
		Status        string    `json:"status"`
		AmountCents   int64     `json:"amount_cents"`
		ProviderRef   string    `json:"provider_ref"`
		FailureReason string    `json:"failure_reason"`
		UpdatedAt     time.Time `json:"updated_at"`
	}
	err := c.do(ctx, http.MethodGet, c.urls.Payment, "/v1/payments?order_id="+url.QueryEscape(orderID), nil, &out)
	return domain.Payment{OrderID: out.OrderID, Status: domain.PaymentStatus(out.Status), AmountCents: out.AmountCents,
		ProviderRef: out.ProviderRef, FailureReason: out.FailureReason, UpdatedAt: out.UpdatedAt}, err
}

func (c *Client) Shipment(ctx context.Context, orderID string) (domain.Shipment, error) {
	var out struct {
		OrderID        string     `json:"order_id"`
		Status         string     `json:"status"`
		Carrier        string     `json:"carrier"`
		TrackingNumber string     `json:"tracking_number"`
		NextStepAt     *time.Time `json:"next_step_at"`
		UpdatedAt      time.Time  `json:"updated_at"`
	}
	err := c.do(ctx, http.MethodGet, c.urls.Shipping, "/v1/shipments?order_id="+url.QueryEscape(orderID), nil, &out)
	s := domain.Shipment{OrderID: out.OrderID, Status: domain.ShipmentStatus(out.Status), Carrier: out.Carrier,
		TrackingNumber: out.TrackingNumber, NextStepAt: out.NextStepAt, UpdatedAt: out.UpdatedAt}
	return s, err
}

// ---- notifications --------------------------------------------------------------

func (c *Client) notifications(ctx context.Context, path string) ([]domain.Notification, error) {
	var out struct {
		Notifications []struct {
			ID        string    `json:"id"`
			OrderID   string    `json:"order_id"`
			Kind      string    `json:"kind"`
			Message   string    `json:"message"`
			CreatedAt time.Time `json:"created_at"`
		} `json:"notifications"`
	}
	if err := c.do(ctx, http.MethodGet, c.urls.Notification, path, nil, &out); err != nil {
		return nil, err
	}
	ns := make([]domain.Notification, len(out.Notifications))
	for i, n := range out.Notifications {
		ns[i] = domain.Notification{ID: n.ID, OrderID: n.OrderID, Kind: n.Kind, Message: n.Message, CreatedAt: n.CreatedAt}
	}
	return ns, nil
}

func (c *Client) Notifications(ctx context.Context) ([]domain.Notification, error) {
	return c.notifications(ctx, "/v1/notifications")
}

func (c *Client) AdminAlerts(ctx context.Context) ([]domain.Notification, error) {
	return c.notifications(ctx, "/v1/notifications/admin")
}

// ---- coupons --------------------------------------------------------------------

type couponJSON struct {
	Code             string    `json:"code"`
	PercentOff       int       `json:"percent_off,omitempty"`
	AmountOffCents   int64     `json:"amount_off_cents,omitempty"`
	MinSubtotalCents int64     `json:"min_subtotal_cents,omitempty"`
	ExpiresAt        time.Time `json:"expires_at"`
	MaxRedemptions   int       `json:"max_redemptions"`
	Redemptions      int       `json:"redemptions,omitempty"`
}

func (c couponJSON) domain() domain.Coupon {
	return domain.Coupon{Code: c.Code, PercentOff: c.PercentOff, AmountOffCents: c.AmountOffCents,
		MinSubtotalCents: c.MinSubtotalCents, ExpiresAt: c.ExpiresAt, MaxRedemptions: c.MaxRedemptions, Redemptions: c.Redemptions}
}

func (c *Client) Coupons(ctx context.Context) ([]domain.Coupon, error) {
	var out struct {
		Coupons []couponJSON `json:"coupons"`
	}
	if err := c.do(ctx, http.MethodGet, c.urls.Order, "/v1/coupons", nil, &out); err != nil {
		return nil, err
	}
	cs := make([]domain.Coupon, len(out.Coupons))
	for i, cp := range out.Coupons {
		cs[i] = cp.domain()
	}
	return cs, nil
}

func (c *Client) CreateCoupon(ctx context.Context, in domain.Coupon) (domain.Coupon, error) {
	body := couponJSON{Code: in.Code, PercentOff: in.PercentOff, AmountOffCents: in.AmountOffCents,
		MinSubtotalCents: in.MinSubtotalCents, ExpiresAt: in.ExpiresAt, MaxRedemptions: in.MaxRedemptions}
	var out couponJSON
	err := c.do(ctx, http.MethodPost, c.urls.Order, "/v1/coupons", body, &out)
	return out.domain(), err
}

// ---- transport ------------------------------------------------------------------

type idempotencyKey struct{}

// withIdempotencyKey makes do send an Idempotency-Key header (if non-empty).
func withIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKey{}, key)
}

// do sends one request as the caller and decodes a 2xx JSON body into out.
// Any other status becomes a domain error carrying the service's own detail.
func (c *Client) do(ctx context.Context, method, base, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token, ok := auth.TokenFromContext(ctx); ok {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if id := httpx.RequestIDFromContext(ctx); id != "" {
		req.Header.Set(httpx.RequestIDHeader, id)
	}
	if v, _ := ctx.Value(idempotencyKey{}).(string); v != "" {
		req.Header.Set("Idempotency-Key", v)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %s %s: %v", domain.ErrUnavailable, method, base, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil || resp.StatusCode == http.StatusNoContent {
			return nil
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("%s %s%s: decoding response: %w", method, base, path, err)
		}
		return nil
	}
	return statusError(resp, method, base+path)
}

// statusError maps a non-2xx response to a domain error. 4xx details are the
// service talking to the user ("coupon used up") and are passed on; 5xx
// details stay internal.
func statusError(resp *http.Response, method, target string) error {
	var p httpx.Problem
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&p)
	kind := func(k error) error { return &domain.BackendError{Kind: k, Detail: p.Detail} }
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return kind(domain.ErrInvalidInput)
	case http.StatusUnauthorized:
		return kind(domain.ErrUnauthenticated)
	case http.StatusForbidden:
		return kind(domain.ErrForbidden)
	case http.StatusNotFound:
		return kind(domain.ErrNotFound)
	case http.StatusConflict:
		return kind(domain.ErrConflict)
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return &domain.BackendError{Kind: domain.ErrUnavailable}
	default:
		return fmt.Errorf("%s %s: status %d: %s", method, target, resp.StatusCode, p.Detail)
	}
}
