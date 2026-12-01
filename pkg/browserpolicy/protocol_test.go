package browserpolicy

import (
	"encoding/json"
	"testing"
)

func TestReceiptConfirmedNoSideEffect(t *testing.T) {
	for _, test := range []struct {
		body, encoded string
		confirmed     bool
	}{
		{body: `{}`, encoded: `null`},
		{body: `{"sideEffect":null}`, encoded: `null`},
		{body: `{"sideEffect":true}`, encoded: `true`},
		{body: `{"sideEffect":false}`, encoded: `false`, confirmed: true},
	} {
		var receipt Receipt
		if err := json.Unmarshal([]byte(test.body), &receipt); err != nil {
			t.Fatal(err)
		}
		if got := receipt.ConfirmedNoSideEffect(); got != test.confirmed {
			t.Fatalf("%s confirmed no side effect = %v, want %v", test.body, got, test.confirmed)
		}
		data, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		if got := string(fields["sideEffect"]); got != test.encoded {
			t.Fatalf("%s encoded sideEffect = %q, want %q", test.body, got, test.encoded)
		}
	}
}
