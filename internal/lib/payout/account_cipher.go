package payout

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Bank account numbers at rest.
//
// payout_methods.account_number_encrypted holds
//
//	enc:v1:<base64( 12-byte nonce | AES-256-GCM ciphertext | 16-byte tag )>
//
// The Node port (src/lib/payout/account-cipher.ts) reads and writes the same
// rows, so this format cannot change on one side only. Rows from before
// encryption hold the bare number; they stay readable until
// cmd/encrypt-account-numbers has rewritten them.
const (
	encryptedMark     = "enc:"
	accountNumberV1   = encryptedMark + "v1:"
	accountKeyEnvName = "PAYOUT_ENCRYPTION_KEY"
)

var (
	// ErrNoAccountKey: the operation needs PAYOUT_ENCRYPTION_KEY and it is unset.
	ErrNoAccountKey = errors.New(accountKeyEnvName + " is not set")
	// ErrAccountDecrypt: wrong key, damaged value, or a format this build does not know.
	ErrAccountDecrypt = errors.New("stored account number could not be decrypted (wrong " + accountKeyEnvName + " or damaged value)")
)

// AccountCipher encrypts and decrypts bank account numbers. The zero value has
// no key: it still reads old plain rows, and refuses everything else.
type AccountCipher struct {
	aead cipher.AEAD
}

// NewAccountCipher takes the base64 form of a 32-byte key
// (`openssl rand -base64 32`). An empty key gives a keyless cipher; a malformed
// one is an error, so a typo is caught at startup.
func NewAccountCipher(key string) (*AccountCipher, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return &AccountCipher{}, nil
	}
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 {
		// Never include the value: this ends up in a log.
		return nil, errors.New(accountKeyEnvName + " must be 32 bytes in base64 (openssl rand -base64 32)")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &AccountCipher{aead: aead}, nil
}

// HasKey reports whether account numbers can be encrypted.
func (c *AccountCipher) HasKey() bool { return c != nil && c.aead != nil }

// Encrypt returns the value to store. Without a key it fails; it never falls
// back to the plain number.
func (c *AccountCipher) Encrypt(number string) (string, error) {
	if !c.HasKey() {
		return "", ErrNoAccountKey
	}
	return accountNumberV1 + base64.StdEncoding.EncodeToString(c.aead.Seal(nil, nil, []byte(number), nil)), nil
}

// Decrypt returns the account number behind a stored value. An old plain value
// comes back as it is.
func (c *AccountCipher) Decrypt(stored string) (string, error) {
	if !IsEncryptedAccount(stored) {
		return stored, nil
	}
	if !c.HasKey() {
		return "", ErrNoAccountKey
	}
	encoded, ok := strings.CutPrefix(stored, accountNumberV1)
	if !ok {
		return "", ErrAccountDecrypt
	}
	sealed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", ErrAccountDecrypt
	}
	number, err := c.aead.Open(nil, nil, sealed, nil)
	if err != nil {
		return "", ErrAccountDecrypt
	}
	return string(number), nil
}

// IsEncryptedAccount tells an encrypted value (of any version) from an old plain one.
func IsEncryptedAccount(stored string) bool { return strings.HasPrefix(stored, encryptedMark) }

// ── Keeping the number out of logs and stored errors ────────────────────────

// accountField matches an account number next to its field name, in JSON
// ("bank_account_number":"123") and in URLs/forms (bank_account_number=123).
var accountField = regexp.MustCompile(`(?i)(account(?:_?(?:number|no))?\\?"?\s*[:=]\s*\\?"?)[0-9][0-9 -]{3,}`)

// RedactAccountNumbers hides account numbers in text bound for a log line or
// payments.last_error: any that sit in an account field, and `known` anywhere.
func RedactAccountNumbers(text string, known ...string) string {
	for _, n := range known {
		if n = strings.TrimSpace(n); n != "" {
			text = strings.ReplaceAll(text, n, "[redacted]")
		}
	}
	return accountField.ReplaceAllString(text, "${1}[redacted]")
}

func redactError(err error, known ...string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s", RedactAccountNumbers(err.Error(), known...))
}
