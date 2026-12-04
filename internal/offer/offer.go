// Package offer holds the domain model: a supplier's offer for a SKU and the
// rules for validating offers and choosing the best one. These rules live here
// and nowhere else.
package offer

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
)

// ErrNoOffer means the supplier answered but has nothing to sell for the SKU.
// It is a valid answer, not a failure.
var ErrNoOffer = errors.New("no offer")

// ErrInvalid means the supplier sent an offer that breaks our rules.
var ErrInvalid = errors.New("invalid offer")

// Offer is a supplier's price for a SKU. Price is in minor units (cents),
// so prices are compared exactly, without floating-point rounding.
type Offer struct {
	Supplier string `json:"supplier"`
	SKU      string `json:"sku"`
	Price    int64  `json:"price"`
	Currency string `json:"currency"`
	Stock    int    `json:"stock"`
}

// Validate checks an offer received from a supplier.
func (o Offer) Validate(currency string) error {
	switch {
	case o.Price <= 0:
		return fmt.Errorf("%w: price %d", ErrInvalid, o.Price)
	case o.Stock < 0:
		return fmt.Errorf("%w: stock %d", ErrInvalid, o.Stock)
	case o.Currency != currency:
		return fmt.Errorf("%w: currency %q, want %q", ErrInvalid, o.Currency, currency)
	}
	return nil
}

// Compare ranks offers, best first: in stock before out of stock, then
// cheaper, then more stock, then by supplier name. The last step makes the
// ranking independent of the order in which suppliers answered.
func Compare(a, b Offer) int {
	if aIn, bIn := a.Stock > 0, b.Stock > 0; aIn != bIn {
		if aIn {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(a.Price, b.Price); c != 0 {
		return c
	}
	if c := cmp.Compare(b.Stock, a.Stock); c != 0 {
		return c
	}
	return cmp.Compare(a.Supplier, b.Supplier)
}

// Best returns the best offer that is in stock.
func Best(offers []Offer) (Offer, bool) {
	if len(offers) == 0 {
		return Offer{}, false
	}
	best := slices.MinFunc(offers, Compare)
	if best.Stock <= 0 {
		return Offer{}, false
	}
	return best, true
}
