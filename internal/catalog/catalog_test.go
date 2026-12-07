package catalog

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/mananbatraa/otel-observability-stack/internal/shop"
)

func testStore() *Store {
	return NewStore([]shop.Product{
		{ID: "a", PriceCents: 100, Stock: 5},
		{ID: "b", PriceCents: 250, Stock: 2},
	})
}

func stock(t *testing.T, s *Store, id string) int {
	t.Helper()
	p, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return p.Stock
}

func TestReservePricesAndDecrements(t *testing.T) {
	s := testStore()
	res, err := s.Reserve("r1", "o1", []shop.Item{{ProductID: "a", Quantity: 2}, {ProductID: "b", Quantity: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalCents != 450 || len(res.Lines) != 2 || res.Lines[1].UnitPriceCents != 250 {
		t.Fatalf("reservation = %+v", res)
	}
	if stock(t, s, "a") != 3 || stock(t, s, "b") != 1 {
		t.Fatal("stock not decremented")
	}
}

func TestReserveIsAllOrNothing(t *testing.T) {
	s := testStore()
	_, err := s.Reserve("r1", "o1", []shop.Item{{ProductID: "a", Quantity: 2}, {ProductID: "b", Quantity: 3}})
	if !errors.Is(err, ErrOutOfStock) {
		t.Fatalf("err = %v", err)
	}
	if stock(t, s, "a") != 5 {
		t.Fatal("partial reservation leaked stock")
	}
	if _, err := s.Reserve("r2", "o2", []shop.Item{{ProductID: "zz", Quantity: 1}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown product err = %v", err)
	}
}

func TestReleaseRestoresStockOnce(t *testing.T) {
	s := testStore()
	if _, err := s.Reserve("r1", "o1", []shop.Item{{ProductID: "a", Quantity: 4}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Release("r1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Release("r1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second release err = %v", err)
	}
	if stock(t, s, "a") != 5 {
		t.Fatalf("stock = %d after release", stock(t, s, "a"))
	}
}

func TestConcurrentReservesNeverOversell(t *testing.T) {
	s := NewStore([]shop.Product{{ID: "a", PriceCents: 1, Stock: 50}})
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Reserve(fmt.Sprint("r", i), "o", []shop.Item{{ProductID: "a", Quantity: 1}}); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 50 || stock(t, s, "a") != 0 {
		t.Fatalf("reserved %d, stock %d; want 50 and 0", ok, stock(t, s, "a"))
	}
}

func TestRestock(t *testing.T) {
	s := testStore()
	_, _ = s.Reserve("r1", "o1", []shop.Item{{ProductID: "a", Quantity: 5}})
	if n := s.Restock(); n != 1 || stock(t, s, "a") != 5 {
		t.Fatalf("restocked %d, stock %d", n, stock(t, s, "a"))
	}
	if n := s.Restock(); n != 0 {
		t.Fatalf("second restock = %d", n)
	}
}

func TestListSorted(t *testing.T) {
	ps := NewStore(DefaultProducts()).List()
	for i := 1; i < len(ps); i++ {
		if ps[i-1].ID >= ps[i].ID {
			t.Fatalf("not sorted: %v", ps)
		}
	}
}
