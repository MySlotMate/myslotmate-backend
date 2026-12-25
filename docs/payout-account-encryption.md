# Bank account number encryption

Host (and platform) bank account numbers in `payout_methods.account_number_encrypted`
are encrypted. They are decrypted only to send a payout to Cashfree. The Go
Backend and the Node port share the column, so both use the same key and format.

## The new environment variable

`PAYOUT_ENCRYPTION_KEY`: 32 random bytes in base64. Make it once:

```bash
openssl rand -base64 32
```

- Use the **same value** in the Go Backend and the Node port.
- Use a different value for each separate database (test, live).
- **Keep a copy in the team's password manager.** If it is lost, the saved
  account numbers cannot be recovered and every host must add their bank again.
- Do not change it later. There is no key rotation yet: a new key cannot read
  numbers saved with the old one.

| Key is… | What happens |
|---|---|
| set | New bank accounts are saved encrypted. |
| missing | The app starts with a warning. Adding a bank account is refused and nothing is saved, in every environment. Old plain accounts and UPI still pay out. Encrypted accounts are refused. |
| malformed | The app does not start. |
| wrong | Payouts to encrypted accounts are refused before any payment or ledger row is written. |

## Release order

The old version of either app does not understand encrypted numbers. So neither
app may save one until both can read it.

1. Back up the database, and save the key in the password manager.
2. Release the new version of **both** apps **without** the key. From here until
   step 3 hosts cannot add a bank account; payouts keep working.
3. When both new versions are live and the old ones have stopped, set
   `PAYOUT_ENCRYPTION_KEY` in both and restart them.
4. Add a test bank account and check that it saves.
5. Run the one-off step below.

After step 3 **do not go back to an older version** of either app: it would send
the encrypted text to Cashfree as the account number. Fix forward instead.

## The one-off step: encrypt existing rows

Run once from the Go Backend folder, with `DATABASE_URL` and
`PAYOUT_ENCRYPTION_KEY` for the target database in `.env`. It covers both apps.
It prints the database host first; check that it is the right one.

Check only, writes nothing:

```bash
go run ./cmd/encrypt-account-numbers
```

Write:

```bash
go run ./cmd/encrypt-account-numbers -apply
```

It is all or nothing, safe to run again, and never prints a number. If some rows
are already encrypted with a different key, it stops and changes nothing.
Finished means the check says `plain: 0`.

## Old copies to clean up

This does not reach copies made before it:

- **Server logs.** The Go Backend used to print full account numbers when it
  registered an account with Cashfree. Delete old logs (Render, `logs/`).
- **Saved Cashfree errors** can quote a number. This counts them without showing them:

  ```sql
  SELECT count(*) FROM payments WHERE last_error ILIKE '%account_number%';
  ```
- **Older database backups** still hold plain numbers until they expire.

## Format

`enc:v1:` + base64(12-byte nonce, AES-256-GCM ciphertext, 16-byte tag). A value
without `enc:` is an old plain number. Code: `internal/lib/payout/account_cipher.go`
and, in the Node port, `src/lib/payout/account-cipher.ts`. Both test suites read
the same sample value, so a one-sided format change fails a test.
