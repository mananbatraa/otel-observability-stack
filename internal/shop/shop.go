// Package shop holds the request/response types shared by the services and
// a small JSON client for calling one service from another.
package shop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Item is one line of a cart, reservation or order.
type Item struct {
	ProductID string `json:"product_id"`
	Quantity  int    `json:"quantity"`
}

// Product is a catalog entry.
type Product struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	PriceCents int64  `json:"price_cents"`
	Stock      int    `json:"stock"`
}

// Line is a priced order line.
type Line struct {
	Item
	UnitPriceCents int64 `json:"unit_price_cents"`
}

// ReservationRequest asks the catalog to hold stock.
type ReservationRequest struct {
	OrderID string `json:"order_id"`
	Items   []Item `json:"items"`
}

// Reservation is held stock with prices fixed at reservation time.
type Reservation struct {
	ID         string `json:"id"`
	OrderID    string `json:"order_id"`
	Lines      []Line `json:"lines"`
	TotalCents int64  `json:"total_cents"`
}

// OrderRequest is the body of POST /orders and POST /api/checkout.
type OrderRequest struct {
	CustomerID string `json:"customer_id"`
	Items      []Item `json:"items"`
}

// Order statuses.
const (
	StatusPlaced          = "placed"
	StatusPaymentDeclined = "payment_declined"
)

// Order is a placed order.
type Order struct {
	ID            string `json:"id"`
	CustomerID    string `json:"customer_id"`
	Status        string `json:"status"`
	Lines         []Line `json:"lines"`
	TotalCents    int64  `json:"total_cents"`
	ReservationID string `json:"reservation_id,omitempty"`
	TraceID       string `json:"trace_id,omitempty"`
}

// MaxItems bounds the number of lines in a request.
const MaxItems = 20

// Validate checks an order request.
func (r OrderRequest) Validate() error {
	if strings.TrimSpace(r.CustomerID) == "" {
		return errors.New("customer_id is required")
	}
	return ValidateItems(r.Items)
}

// ValidateItems checks a list of items: non-empty, bounded, positive
// quantities and no duplicate products.
func ValidateItems(items []Item) error {
	if len(items) == 0 {
		return errors.New("items must not be empty")
	}
	if len(items) > MaxItems {
		return fmt.Errorf("at most %d items allowed", MaxItems)
	}
	seen := make(map[string]bool, len(items))
	for i, it := range items {
		if strings.TrimSpace(it.ProductID) == "" {
			return fmt.Errorf("items[%d].product_id is required", i)
		}
		if it.Quantity <= 0 || it.Quantity > 100 {
			return fmt.Errorf("items[%d].quantity must be between 1 and 100", i)
		}
		if seen[it.ProductID] {
			return fmt.Errorf("items[%d]: duplicate product %q", i, it.ProductID)
		}
		seen[it.ProductID] = true
	}
	return nil
}

// UpstreamError is a non-2xx response from another service.
type UpstreamError struct {
	Service string
	Status  int
	Message string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("%s returned %d: %s", e.Service, e.Status, e.Message)
}

// StatusOf returns the HTTP status carried by an *UpstreamError in err's
// chain, or 0.
func StatusOf(err error) int {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		return ue.Status
	}
	return 0
}

// Client calls another service's JSON API.
type Client struct {
	Service string
	BaseURL string
	HTTP    *http.Client
}

// Do sends in (if non-nil) as JSON and decodes a 2xx response into out
// (if non-nil). Non-2xx responses become *UpstreamError.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("call %s: %w", c.Service, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var eb struct {
			Error string `json:"error"`
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		msg := strings.TrimSpace(string(raw))
		if json.Unmarshal(raw, &eb) == nil && eb.Error != "" {
			msg = eb.Error
		}
		return &UpstreamError{Service: c.Service, Status: resp.StatusCode, Message: msg}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s response: %w", c.Service, err)
	}
	return nil
}
