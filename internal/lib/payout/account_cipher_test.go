package payout

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// Made-up test values. The Node port's tests use the same three, so a format
// change on either side fails on both.
const (
	testKey      = "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="
	otherKey     = "CAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAg="
	testNumber   = "000123456789"
	writtenByJS  = "enc:v1:AAECAwQFBgcICQoLKLHZQS867XxBhd2lB6pc2kj7FIn81J/tvFfC0Q=="
	redactedMark = "[redacted]"
)

func mustCipher(t *testing.T, key string) *AccountCipher {
	t.Helper()
	c, err := NewAccountCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAccountCipher_RoundTrip(t *testing.T) {
	c := mustCipher(t, testKey)
	a, err := c.Encrypt(testNumber)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := c.Encrypt(testNumber)
	if !strings.HasPrefix(a, "enc:v1:") || strings.Contains(a, testNumber) {
		t.Fatalf("not an encrypted value: %s", a)
	}
	if a == b {
		t.Fatal("same number must not encrypt to the same value twice")
	}
	if got, err := c.Decrypt(a); err != nil || got != testNumber {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestAccountCipher_ReadsNodeValue(t *testing.T) {
	if got, err := mustCipher(t, testKey).Decrypt(writtenByJS); err != nil || got != testNumber {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestAccountCipher_OldPlainValue(t *testing.T) {
	for _, key := range []string{testKey, ""} {
		if got, err := mustCipher(t, key).Decrypt(testNumber); err != nil || got != testNumber {
			t.Fatalf("key set=%v: got %q, %v", key != "", got, err)
		}
	}
}

func TestAccountCipher_WrongKeyOrDamaged(t *testing.T) {
	damaged := strings.Replace(writtenByJS, "KLHZ", "KLHa", 1)
	for name, tc := range map[string]struct{ key, stored string }{
		"wrong key":       {otherKey, writtenByJS},
		"damaged":         {testKey, damaged},
		"truncated":       {testKey, "enc:v1:AAEC"},
		"not base64":      {testKey, "enc:v1:***"},
		"unknown version": {testKey, "enc:v2:AAEC"},
	} {
		if got, err := mustCipher(t, tc.key).Decrypt(tc.stored); !errors.Is(err, ErrAccountDecrypt) || got != "" {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
}

func TestAccountCipher_MissingKey(t *testing.T) {
	for _, c := range []*AccountCipher{mustCipher(t, ""), {}, nil} {
		if got, err := c.Encrypt(testNumber); !errors.Is(err, ErrNoAccountKey) || got != "" {
			t.Fatalf("Encrypt: got %q, %v", got, err)
		}
		if got, err := c.Decrypt(writtenByJS); !errors.Is(err, ErrNoAccountKey) || got != "" {
			t.Fatalf("Decrypt: got %q, %v", got, err)
		}
	}
}

func TestNewAccountCipher_BadKeyIsAnError(t *testing.T) {
	for _, key := range []string{"hunter2", "c2hvcnQ=", strings.Repeat("a", 32)} {
		if _, err := NewAccountCipher(key); err == nil {
			t.Errorf("accepted %q", key)
		} else if strings.Contains(err.Error(), key) {
			t.Error("the error prints the key")
		}
	}
}

func TestRedactAccountNumbers(t *testing.T) {
	for _, in := range []string{
		`{"bank_account_number":"000123456789","ifsc":"X"}`,
		`{"bank_account_number": 123456789}`,
		`{\"bankAccount\":\"000123456789\"}`,
		`https://x/payout/beneficiary?bank_account_number=000123456789&bank_ifsc=X`,
	} {
		if got := RedactAccountNumbers(in); strings.Contains(got, "123456789") || !strings.Contains(got, redactedMark) {
			t.Errorf("%s -> %s", in, got)
		}
	}
	if got := RedactAccountNumbers("no such account 000123456789", testNumber); strings.Contains(got, testNumber) {
		t.Error(got)
	}
	keep := `{"cf_transfer_id":"1234567","transfer_amount":"1896.00"}`
	if got := RedactAccountNumbers(keep); got != keep {
		t.Errorf("changed unrelated text: %s", got)
	}
}

// captureStdout returns what fn prints; the provider logs with fmt.Printf.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string)
	go func() { b, _ := io.ReadAll(r); done <- string(b) }()
	fn()
	os.Stdout = old
	w.Close()
	return <-done
}

// Neither the logs nor the error (which is saved to payments.last_error) may
// carry the number, whatever Cashfree sends back.
func TestEnsureBeneficiary_NeverLeaksAccountNumber(t *testing.T) {
	n := bankReq.AccountNumber
	echo := `{"beneficiary_id":"other","beneficiary_instrument_details":{"bank_account_number":"` + n + `"},"message":"account ` + n + ` refused"}`
	conflict := `{"code":"beneficiary_already_exists","message":"` + n + ` exists"}`

	t.Run("created", func(t *testing.T) { checkNoLeak(t, n, 201, echo, 500, ``, false) })
	t.Run("refused", func(t *testing.T) { checkNoLeak(t, n, 400, echo, 500, ``, true) })
	t.Run("looked up", func(t *testing.T) { checkNoLeak(t, n, 409, conflict, 200, echo, false) })
	t.Run("lookup refused", func(t *testing.T) { checkNoLeak(t, n, 409, conflict, 400, echo, true) })
	t.Run("lookup unreachable", func(t *testing.T) {
		// Go's HTTP errors quote the URL, and the lookup URL holds the number.
		srv := httptest.NewServer(nil)
		p := NewCashfreeProvider(CashfreeConfig{BaseURL: srv.URL}).(*CashfreeProvider)
		srv.Close()
		_, _, err := p.fetchBeneficiary(context.Background(), map[string][]string{"bank_account_number": {n}})
		if err == nil || !strings.Contains(err.Error(), n) {
			t.Skip("Go no longer quotes the URL")
		}
		if got := redactError(err, n).Error(); strings.Contains(got, n) {
			t.Fatal(got)
		}
	})
}

func checkNoLeak(t *testing.T, number string, createStatus int, createBody string, getStatus int, getBody string, wantErr bool) {
	t.Helper()
	p, _ := fakeCashfree(t, createStatus, createBody, getStatus, getBody)
	var err error
	out := captureStdout(t, func() { _, err = p.ensureBeneficiary(context.Background(), bankReq) })
	if (err != nil) != wantErr {
		t.Fatalf("err = %v", err)
	}
	if err != nil && strings.Contains(err.Error(), number) {
		t.Errorf("error leaks the number: %v", err)
	}
	if strings.Contains(out, number) {
		t.Errorf("log leaks the number:\n%s", out)
	}
}
