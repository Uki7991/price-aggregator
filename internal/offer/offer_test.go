package offer_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/Uki7991/price-aggregator/internal/offer"
)

func TestBest(t *testing.T) {
	tests := []struct {
		name   string
		offers []offer.Offer
		want   string // supplier of the best offer, "" if none
	}{
		{name: "no offers", offers: nil, want: ""},
		{
			name: "all out of stock",
			offers: []offer.Offer{
				{Supplier: "alpha", Price: 100, Stock: 0},
				{Supplier: "beta", Price: 90, Stock: 0},
			},
			want: "",
		},
		{
			name: "cheapest in stock wins",
			offers: []offer.Offer{
				{Supplier: "alpha", Price: 120, Stock: 5},
				{Supplier: "beta", Price: 100, Stock: 1},
				{Supplier: "gamma", Price: 110, Stock: 9},
			},
			want: "beta",
		},
		{
			name: "cheaper but out of stock loses",
			offers: []offer.Offer{
				{Supplier: "alpha", Price: 50, Stock: 0},
				{Supplier: "beta", Price: 100, Stock: 1},
			},
			want: "beta",
		},
		{
			name: "same price: more stock wins",
			offers: []offer.Offer{
				{Supplier: "alpha", Price: 100, Stock: 1},
				{Supplier: "beta", Price: 100, Stock: 7},
			},
			want: "beta",
		},
		{
			name: "same price and stock: supplier name decides",
			offers: []offer.Offer{
				{Supplier: "gamma", Price: 100, Stock: 3},
				{Supplier: "alpha", Price: 100, Stock: 3},
			},
			want: "alpha",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := offer.Best(tt.offers)
			if tt.want == "" {
				if ok {
					t.Fatalf("Best() = %+v, want no offer", got)
				}
				return
			}
			if !ok || got.Supplier != tt.want {
				t.Fatalf("Best() = %+v, %v; want supplier %q", got, ok, tt.want)
			}
		})
	}
}

// The answer must not depend on the order in which suppliers responded.
func TestBestIgnoresOrder(t *testing.T) {
	offers := []offer.Offer{
		{Supplier: "alpha", Price: 100, Stock: 3},
		{Supplier: "beta", Price: 100, Stock: 3},
		{Supplier: "gamma", Price: 100, Stock: 3},
	}
	reversed := slices.Clone(offers)
	slices.Reverse(reversed)

	a, _ := offer.Best(offers)
	b, _ := offer.Best(reversed)
	if a != b {
		t.Fatalf("Best depends on order: %+v vs %+v", a, b)
	}
}

func TestValidate(t *testing.T) {
	valid := offer.Offer{Supplier: "alpha", Price: 100, Currency: "USD", Stock: 1}
	if err := valid.Validate("USD"); err != nil {
		t.Fatalf("valid offer rejected: %v", err)
	}

	bad := map[string]offer.Offer{
		"zero price":     {Price: 0, Currency: "USD"},
		"negative stock": {Price: 100, Currency: "USD", Stock: -1},
		"wrong currency": {Price: 100, Currency: "EUR"},
	}
	for name, o := range bad {
		t.Run(name, func(t *testing.T) {
			if err := o.Validate("USD"); !errors.Is(err, offer.ErrInvalid) {
				t.Fatalf("Validate() = %v, want ErrInvalid", err)
			}
		})
	}
}
