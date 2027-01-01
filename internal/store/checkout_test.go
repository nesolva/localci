package store

import (
	"encoding/json"
	"testing"
)

func TestInCheckoutNamesTheFileAReaderCanEdit(t *testing.T) {
	mine := Run{Suite: "e2e", Heads: json.RawMessage(`[{"repo":"acme/api","pr":7},{"repo":"acme/shop","dir":"/home/ana/shop"}]`)}
	pr := Run{Suite: "e2e", Heads: json.RawMessage(`[{"repo":"acme/shop","pr":3}]`)}
	for _, c := range []struct {
		run       Run
		loc, want string
	}{
		{mine, "/data/localci/workspaces/e2e/acme__shop/tests/cart.spec.ts:21", "/home/ana/shop/tests/cart.spec.ts:21"},
		{mine, "/data/localci/workspaces/e2e/acme__api/tests/a.spec.ts:2", "tests/a.spec.ts:2"}, // another repository, no checkout
		{pr, "/data/localci/workspaces/e2e/acme__shop/tests/cart.spec.ts:21", "tests/cart.spec.ts:21"},
		{pr, "/data/localci/workspaces/e2e/acme__shop/../../../x:1", "/data/localci/workspaces/e2e/acme__shop/../../../x:1"},
		{mine, "/src/workspaces/web/acme__shop/a.ts:1", "/src/workspaces/web/acme__shop/a.ts:1"}, // not this suite's copy
		{mine, "tests/cart.spec.ts:21", "tests/cart.spec.ts:21"},
		{mine, "", ""},
	} {
		if got := c.run.InCheckout(c.loc); got != c.want {
			t.Errorf("InCheckout(%q) = %q, want %q", c.loc, got, c.want)
		}
	}
}
