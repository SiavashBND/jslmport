package mockgateway

import (
	"testing"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

func TestShown(t *testing.T) {
	for in, want := range map[money.Money][2]string{
		{Amount: 1_250_000, Currency: "IRR"}: {"125,000", "تومان"},
		{Amount: 1250, Currency: "EUR"}:      {"12.50", "EUR"},
		{Amount: 12_345, Currency: "IRR"}:    {"12345", "IRR"}, // not whole toman: shown in rial, never rounded
	} {
		if a, u := shown(in); a != want[0] || u != want[1] {
			t.Errorf("%v: %q %q, want %v", in, a, u, want)
		}
	}
}
