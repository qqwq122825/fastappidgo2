package server

import (
	"fmt"
	"testing"
)

func TestValidateAccountsHasNoCountLimit(t *testing.T) {
	values := make([]string, MaxTotal+1)
	for i := range values {
		values[i] = fmt.Sprintf("account-%d@example.test----password", i)
	}
	accounts, labels, err := validateAccounts(values)
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != len(values) || len(labels) != len(values) {
		t.Fatalf("accounts=%d labels=%d", len(accounts), len(labels))
	}
}
