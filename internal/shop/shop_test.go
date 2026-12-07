package shop

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestValidateItems(t *testing.T) {
	many := make([]Item, MaxItems+1)
	for i := range many {
		many[i] = Item{ProductID: fmt.Sprint("p", i), Quantity: 1}
	}
	cases := map[string][]Item{
		"empty":     nil,
		"too many":  many,
		"no id":     {{Quantity: 1}},
		"zero qty":  {{ProductID: "a"}},
		"huge qty":  {{ProductID: "a", Quantity: 101}},
		"duplicate": {{ProductID: "a", Quantity: 1}, {ProductID: "a", Quantity: 2}},
	}
	for name, items := range cases {
		if err := ValidateItems(items); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if err := (OrderRequest{CustomerID: " ", Items: []Item{{ProductID: "a", Quantity: 1}}}).Validate(); err == nil {
		t.Error("blank customer should fail")
	}
	if err := (OrderRequest{CustomerID: "c", Items: []Item{{ProductID: "a", Quantity: 1}}}).Validate(); err != nil {
		t.Error(err)
	}
}

func TestClientDo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			if r.Header.Get("Content-Type") != "application/json" {
				http.Error(w, "no content type", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"id":"x"}`))
		case "/conflict":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"out of stock"}`))
		case "/plain":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "/garbage":
			_, _ = w.Write([]byte(`{`))
		}
	}))
	defer srv.Close()
	c := &Client{Service: "svc", BaseURL: srv.URL + "/", HTTP: srv.Client()}
	ctx := context.Background()

	var out struct{ ID string }
	if err := c.Do(ctx, http.MethodPost, "/ok", map[string]int{"a": 1}, &out); err != nil || out.ID != "x" {
		t.Fatalf("ok: %v %+v", err, out)
	}
	err := c.Do(ctx, http.MethodGet, "/conflict", nil, nil)
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.Status != 409 || ue.Message != "out of stock" || StatusOf(err) != 409 {
		t.Fatalf("conflict: %v", err)
	}
	if err := c.Do(ctx, http.MethodGet, "/plain", nil, nil); StatusOf(err) != 500 || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("plain: %v", err)
	}
	if err := c.Do(ctx, http.MethodGet, "/garbage", nil, &out); err == nil || StatusOf(err) != 0 {
		t.Fatalf("garbage: %v", err)
	}
	if StatusOf(errors.New("x")) != 0 {
		t.Fatal("StatusOf plain error")
	}
	bad := &Client{Service: "down", BaseURL: "http://127.0.0.1:1", HTTP: http.DefaultClient}
	if err := bad.Do(ctx, http.MethodGet, "/", nil, nil); err == nil || StatusOf(err) != 0 {
		t.Fatalf("transport error: %v", err)
	}
}
