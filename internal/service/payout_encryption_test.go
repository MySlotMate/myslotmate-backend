package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"myslotmate-backend/internal/lib/payout"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

// Bank account numbers are stored encrypted and reach Cashfree decrypted.
// All values are made up.

const encTestNumber = "000123456789"

type fakeMethods struct {
	repository.PayoutRepository
	saved []*models.PayoutMethod
}

func (f *fakeMethods) ListPayoutMethodsByHostID(context.Context, uuid.UUID) ([]*models.PayoutMethod, error) {
	return f.saved, nil
}
func (f *fakeMethods) ListAdminPayoutMethods(context.Context) ([]*models.PayoutMethod, error) {
	return f.saved, nil
}
func (f *fakeMethods) CreatePayoutMethod(_ context.Context, pm *models.PayoutMethod) error {
	f.saved = append(f.saved, pm)
	return nil
}
func (f *fakeMethods) GetPrimaryPayoutMethod(context.Context, uuid.UUID) (*models.PayoutMethod, error) {
	return f.saved[0], nil
}
func (f *fakeMethods) GetAdminPrimaryPayoutMethod(context.Context) (*models.PayoutMethod, error) {
	return f.saved[0], nil
}
func (f *fakeMethods) GetTaxSettings(context.Context) (*models.TaxSettings, error) {
	return &models.TaxSettings{}, nil
}
func (f *fakeMethods) HasActiveFraudFlag(context.Context, uuid.UUID) (bool, error) { return false, nil }
func (f *fakeMethods) TaxLiability(context.Context) (int64, int64, error)          { return 0, 0, nil }

type fakePayoutAccounts struct{ repository.AccountRepository }

func (fakePayoutAccounts) GetByOwner(context.Context, models.AccountOwnerType, uuid.UUID) (*models.Account, error) {
	return &models.Account{ID: uuid.New(), BalanceCents: 100000}, nil
}

type fakePayoutPayments struct{ fakePayments }

func (*fakePayoutPayments) SumActivePayoutAmountByAccount(context.Context, uuid.UUID) (int64, error) {
	return 0, nil
}
func (*fakePayoutPayments) UpdateStatus(context.Context, uuid.UUID, models.PaymentStatus, *string) error {
	return nil
}

type fakePayoutHosts struct{ repository.HostRepository }

func (fakePayoutHosts) GetByID(_ context.Context, id uuid.UUID) (*models.Host, error) {
	return &models.Host{ID: id, UserID: uuid.New()}, nil
}

type fakeEarnings struct{ repository.BookingRepository }

func (fakeEarnings) GetHostEarningsBreakdown(context.Context, uuid.UUID) (*repository.HostEarningsBreakdown, error) {
	return &repository.HostEarningsBreakdown{EventPassedCents: 100000}, nil
}

type fakeProvider struct {
	payout.Provider
	registered, paid []string
}

func (f *fakeProvider) RegisterBeneficiary(_ context.Context, r payout.TransferRequest) error {
	f.registered = append(f.registered, r.AccountNumber)
	return nil
}
func (f *fakeProvider) InitiateTransfer(_ context.Context, r payout.TransferRequest) (*payout.TransferResponse, error) {
	f.paid = append(f.paid, r.AccountNumber)
	return &payout.TransferResponse{Status: "processing"}, nil
}

type encFixture struct {
	svc      *payoutService
	methods  *fakeMethods
	ledger   *fakeLedger
	payments *fakePayoutPayments
	provider *fakeProvider
	host     uuid.UUID
}

func newEncFixture(t *testing.T, key string) *encFixture {
	t.Helper()
	f := &encFixture{methods: &fakeMethods{}, ledger: &fakeLedger{}, payments: &fakePayoutPayments{}, provider: &fakeProvider{}, host: uuid.New()}
	f.svc = &payoutService{
		payoutRepo: f.methods, accountRepo: fakePayoutAccounts{}, paymentRepo: f.payments, bookingRepo: fakeEarnings{},
		hostRepo: fakePayoutHosts{}, ledgerRepo: f.ledger, provider: f.provider,
	}
	f.useKey(t, key)
	return f
}

func (f *encFixture) useKey(t *testing.T, key string) {
	t.Helper()
	c, err := payout.NewAccountCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.accounts = c
}

const (
	encKey      = "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="
	encWrongKey = "CAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAg="
)

func bankMethodReq() AddPayoutMethodRequest {
	return AddPayoutMethodRequest{Type: models.PayoutMethodBank, AccountNumber: strPtr(encTestNumber), IFSC: strPtr("TEST0001234")}
}

// The two ways to add and pay a method: a host's and the platform's own.
var encFlows = map[string]struct {
	add func(*encFixture) error
	pay func(*encFixture) error
}{
	"host": {
		func(f *encFixture) error {
			_, err := f.svc.AddPayoutMethod(context.Background(), f.host, bankMethodReq())
			return err
		},
		func(f *encFixture) error {
			_, err := f.svc.RequestWithdrawal(context.Background(), f.host, WithdrawalRequest{AmountCents: 5000})
			return err
		},
	},
	"platform": {
		func(f *encFixture) error {
			_, err := f.svc.AddAdminPayoutMethod(context.Background(), bankMethodReq())
			return err
		},
		func(f *encFixture) error {
			_, err := f.svc.RequestAdminWithdrawal(context.Background(), WithdrawalRequest{AmountCents: 5000})
			return err
		},
	},
}

func TestPayout_StoredEncryptedPaidDecrypted(t *testing.T) {
	for name, flow := range encFlows {
		t.Run(name, func(t *testing.T) {
			f := newEncFixture(t, encKey)
			if err := flow.add(f); err != nil {
				t.Fatal(err)
			}
			pm := f.methods.saved[0]
			if !strings.HasPrefix(*pm.AccountNumberEncrypted, "enc:v1:") || strings.Contains(*pm.AccountNumberEncrypted, encTestNumber) {
				t.Fatalf("stored in plain: %s", *pm.AccountNumberEncrypted)
			}
			if *pm.LastFourDigits != "6789" {
				t.Fatalf("last four = %s", *pm.LastFourDigits)
			}
			for _, n := range f.provider.registered {
				if n != encTestNumber {
					t.Fatalf("registered %q at Cashfree", n)
				}
			}
			if err := flow.pay(f); err != nil {
				t.Fatal(err)
			}
			if len(f.provider.paid) != 1 || f.provider.paid[0] != encTestNumber {
				t.Fatalf("Cashfree got %q", f.provider.paid)
			}
		})
	}
}

func TestPayout_OldPlainRowStillPaid(t *testing.T) {
	for name, flow := range encFlows {
		t.Run(name, func(t *testing.T) {
			f := newEncFixture(t, encKey)
			if err := flow.add(f); err != nil {
				t.Fatal(err)
			}
			f.methods.saved[0].AccountNumberEncrypted = strPtr(encTestNumber)
			if err := flow.pay(f); err != nil {
				t.Fatal(err)
			}
			if len(f.provider.paid) != 1 || f.provider.paid[0] != encTestNumber {
				t.Fatalf("Cashfree got %q", f.provider.paid)
			}
		})
	}
}

func TestPayout_MissingKeyStoresNothing(t *testing.T) {
	for name, flow := range encFlows {
		t.Run(name, func(t *testing.T) {
			f := newEncFixture(t, "")
			if err := flow.add(f); !errors.Is(err, ErrBankAccountsUnavailable) {
				t.Fatalf("err = %v", err)
			}
			if len(f.methods.saved) != 0 {
				t.Fatal("a method was stored without a key")
			}
		})
	}
}

func TestPayout_UPINeedsNoKey(t *testing.T) {
	f := newEncFixture(t, "")
	if _, err := f.svc.AddPayoutMethod(context.Background(), f.host, AddPayoutMethodRequest{Type: models.PayoutMethodUPI, UPIID: strPtr("a@b")}); err != nil {
		t.Fatal(err)
	}
}

// An unreadable account must stop the withdrawal before it leaves any trace.
func TestPayout_WrongOrMissingKeyRefusesWithdrawal(t *testing.T) {
	for name, flow := range encFlows {
		for keyName, key := range map[string]string{"wrong": encWrongKey, "missing": ""} {
			t.Run(name+"/"+keyName, func(t *testing.T) {
				f := newEncFixture(t, encKey)
				if err := flow.add(f); err != nil {
					t.Fatal(err)
				}
				f.useKey(t, key)
				if err := flow.pay(f); !errors.Is(err, ErrBankAccountUnreadable) {
					t.Fatalf("err = %v", err)
				}
				if len(f.provider.paid)+len(f.ledger.entries)+len(f.payments.created) != 0 {
					t.Fatal("the refused withdrawal left a transfer, ledger or payment row")
				}
			})
		}
	}
}
