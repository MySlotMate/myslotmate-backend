package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"myslotmate-backend/internal/lib/event"
	"myslotmate-backend/internal/lib/notification"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

type BookingService interface {
	CreateBooking(ctx context.Context, userID uuid.UUID, req BookingCreateRequest) (*models.Booking, error)
	ConfirmBooking(ctx context.Context, bookingID uuid.UUID) (*models.Booking, error)
	// ConfirmBookingSilent confirms a booking without sending the guest any
	// WhatsApp/email confirmation. Used by admin on-spot bookings, whose guest
	// has only a synthetic contact on file.
	ConfirmBookingSilent(ctx context.Context, bookingID uuid.UUID) (*models.Booking, error)
	CancelBooking(ctx context.Context, bookingID uuid.UUID, userID uuid.UUID, refundDestination RefundDestination) (*models.Booking, error)
	CancelBookingByHost(ctx context.Context, bookingID uuid.UUID) (*models.Booking, error)
	GetUserBookings(ctx context.Context, userID uuid.UUID) ([]*models.Booking, error)
	GetBooking(ctx context.Context, bookingID uuid.UUID) (*models.Booking, error)
	// Direct UPI — see booking_upi.go.
	ClaimUPIPayment(ctx context.Context, userID, bookingID uuid.UUID, reference string) (*models.Booking, error)
	AnswerUPIPayment(ctx context.Context, userID, bookingID uuid.UUID, received bool) (*models.Booking, error)
	ListHostUPIPayments(ctx context.Context, userID uuid.UUID) (*UPIPayments, error)
	RefundUPIPayment(ctx context.Context, userID, bookingID uuid.UUID, reference string) (*models.Booking, error)
	DisputeUPIRefund(ctx context.Context, userID, bookingID uuid.UUID) (*models.Booking, error)
	ConfirmUPIRefund(ctx context.Context, userID, bookingID uuid.UUID, received bool) (*models.Booking, error)
	AdminListUPIPayments(ctx context.Context) ([]AdminUPIPayment, error)
	AdminDecideUPIRefund(ctx context.Context, admin string, bookingID uuid.UUID, outcome, note string) error
	RunUPITimers(ctx context.Context)
	SendTicketNotification(ctx context.Context, bookingID uuid.UUID, fileName string, pdfBytes []byte, auto bool) error
	SendMissedTickets(ctx context.Context) (int, error)
	// VerifyScannedTicket judges a scanned ticket against the event and
	// occurrence the host is currently manning, without changing anything.
	VerifyScannedTicket(ctx context.Context, req ScanVerifyRequest) (*ScanResult, error)
	// CheckInScannedTicket admits guests against a scanned ticket, re-running
	// every check first so it is safe to call directly.
	CheckInScannedTicket(ctx context.Context, req ScanCheckInRequest) (*ScanResult, error)
	// ValidateCoupon is the dry-run behind the checkout "Apply coupon" preview.
	// It returns the coupon when valid for this event+user, or a user-facing
	// error; it never redeems (redemption happens atomically in CreateBooking).
	ValidateCoupon(ctx context.Context, eventID, userID uuid.UUID, code string) (*models.Coupon, error)
}

// ScanVerdict is why a scanned ticket was accepted or turned away. The door UI
// switches on this, so the reason shown is always the specific one.
type ScanVerdict string

const (
	ScanValid          ScanVerdict = "valid"            // admit — guests still to come in
	ScanNotFound       ScanVerdict = "not_found"        // no booking with that ID
	ScanWrongEvent     ScanVerdict = "wrong_event"      // a real ticket, but for another event
	ScanWrongOccurence ScanVerdict = "wrong_occurrence" // right event, different date
	ScanNotConfirmed   ScanVerdict = "not_confirmed"    // cancelled, or never paid for
	ScanAlreadyIn      ScanVerdict = "already_checked_in"
	ScanTooMany        ScanVerdict = "too_many"       // asked to admit more than remain
	ScanForeignHost    ScanVerdict = "not_your_event" // someone else's event entirely
)

type ScanVerifyRequest struct {
	HostID         uuid.UUID
	BookingID      uuid.UUID
	EventID        uuid.UUID
	OccurrenceDate time.Time
}

type ScanCheckInRequest struct {
	ScanVerifyRequest
	Count int
}

// ScanResult is what the door screen renders. Booking details are filled in
// whenever the booking was found, even for a rejection, so the host can see
// what they scanned and explain it to the guest.
type ScanResult struct {
	Verdict        ScanVerdict `json:"verdict"`
	Message        string      `json:"message"`
	BookingID      *uuid.UUID  `json:"booking_id,omitempty"`
	GuestName      string      `json:"guest_name,omitempty"`
	GuestEmail     string      `json:"guest_email,omitempty"`
	EventTitle     string      `json:"event_title,omitempty"`
	OccurrenceDate *time.Time  `json:"occurrence_date,omitempty"`
	Quantity       int         `json:"quantity,omitempty"`
	CheckedInCount int         `json:"checked_in_count"`
	Remaining      int         `json:"remaining"`
	// JustCheckedIn is how many guests this particular scan admitted. Zero for
	// a plain verify.
	JustCheckedIn int `json:"just_checked_in"`
}

type BookingCreateRequest struct {
	EventID        uuid.UUID
	Quantity       int
	IdempotencyKey string
	OccurrenceDate *time.Time // which specific date the user is booking for
	PriceTierID    *uuid.UUID // chosen ticket tier; required when the event has tiers

	// PassID reserves this session against a monthly pass the guest already
	// bought. The money moved once, at purchase; this booking is written at
	// amount_cents = 0 so the host is not credited a second time. Quantity must
	// be 1 — a pass covers its holder, not a group.
	PassID *uuid.UUID

	// Passkey unlocks a private event and, when the event's PasskeyGrantsFree is
	// set, also comps the booking to free. Required (and re-validated here, not
	// just client-side) whenever the event is private.
	Passkey string
	// CouponCode is an optional host-issued comp code; a valid one waives the
	// whole booking to free. Server-validated and redeemed inside the booking tx.
	CouponCode string
	// BypassPasskey skips the private-event passkey gate for trusted, host-driven
	// server flows (e.g. on-spot walk-in bookings the host makes for their own
	// event). Never set from the guest HTTP request.
	BypassPasskey bool

	// AutoConfirm makes the booking commit as `confirmed` in the same transaction
	// instead of `pending`, removing the fragile separate confirm call that could
	// leave a paid booking stuck at pending. Notify controls whether the guest
	// gets the WhatsApp/email confirmation (false for admin on-spot bookings).
	AutoConfirm bool
	Notify      bool

	// PaymentCollectedOffline records that the host already took the money for
	// this booking OUTSIDE the platform (cash/UPI at the door), so the booking is
	// written at amount_cents = 0.
	//
	// This is NOT "the booking is free" — money changed hands, the platform just
	// never touched it. The consequences are deliberate and must stay true:
	// no wallet debit, no transaction_ledger rows, no IncrementEarnings, no
	// AddPendingClearance — the host is not owed a payout for money they already
	// hold. Crediting earnings here would invent funds the platform never
	// received and would later be paid out for real.
	//
	// The seat's value is still recorded: UnitPriceCents is snapshotted before
	// the zeroing, so amount_cents = 0 with unit_price_cents > 0 is exactly the
	// signature of a paid-offline seat.
	//
	// Set only by trusted server flows (bulk import). Never from an HTTP request
	// — see the note on BypassPasskey; the controller builds this struct field by
	// field from a separate body type, so it is not reachable from JSON.
	PaymentCollectedOffline bool

	// DirectUPI means the caller can take the guest through paying the host's
	// own UPI. Without it such an event is refused (ErrDirectUPI), so an app
	// that doesn't know about it never shows a held seat as a booking.
	DirectUPI bool

	// Source records how the booking was made (models.BookingSource*). Empty
	// defaults to "online". ImportJobID links a bulk-imported booking back to its
	// upload. Both are server-set only.
	Source      string
	ImportJobID *uuid.UUID
}

// bookingSource defaults an unset source to the normal guest checkout, so every
// booking row carries a meaningful value without every call site setting one.
func bookingSource(s string) string {
	if s == "" {
		return models.BookingSourceOnline
	}
	return s
}

// RefundDestination is where the refund money ends up on a user-initiated
// booking cancellation. "wallet" (default) keeps it in the user's wallet —
// the F4 flow alone. "source" additionally chains a Razorpay source-refund
// against the user's most-recent refundable top-up so the money goes back
// to the original card/UPI. See skill flows.md §4.
type RefundDestination string

const (
	RefundDestinationWallet RefundDestination = "wallet"
	RefundDestinationSource RefundDestination = "source"
)

type bookingService struct {
	db                  *sql.DB
	bookingRepo         repository.BookingRepository
	eventRepo           repository.EventRepository
	accountRepo         repository.AccountRepository
	paymentRepo         repository.PaymentRepository
	payoutRepo          repository.PayoutRepository
	hostRepo            repository.HostRepository
	userRepo            repository.UserRepository
	ledgerRepo          repository.TransactionLedgerRepository
	tierRepo            repository.EventPriceTierRepository
	attendeeRepo        repository.AttendeeProfileRepository
	couponRepo          repository.CouponRepository
	joinRequestRepo     repository.JoinRequestRepository
	passRepo            repository.PassRepository
	userService         UserService // for chaining source-refund on cancel
	dispatcher          *event.Dispatcher
	notificationService notification.NotificationService
}

func NewBookingService(
	db *sql.DB,
	br repository.BookingRepository,
	er repository.EventRepository,
	ar repository.AccountRepository,
	pmr repository.PaymentRepository,
	pr repository.PayoutRepository,
	hr repository.HostRepository,
	ur repository.UserRepository,
	lr repository.TransactionLedgerRepository,
	tr repository.EventPriceTierRepository,
	apr repository.AttendeeProfileRepository,
	cr repository.CouponRepository,
	jrr repository.JoinRequestRepository,
	pr2 repository.PassRepository,
	us UserService,
	d *event.Dispatcher,
	ns notification.NotificationService,
) BookingService {
	return &bookingService{
		db:                  db,
		bookingRepo:         br,
		eventRepo:           er,
		accountRepo:         ar,
		paymentRepo:         pmr,
		payoutRepo:          pr,
		hostRepo:            hr,
		userRepo:            ur,
		ledgerRepo:          lr,
		tierRepo:            tr,
		attendeeRepo:        apr,
		couponRepo:          cr,
		joinRequestRepo:     jrr,
		passRepo:            pr2,
		userService:         us,
		dispatcher:          d,
		notificationService: ns,
	}
}

func (s *bookingService) CreateBooking(ctx context.Context, userID uuid.UUID, req BookingCreateRequest) (*models.Booking, error) {
	idempotencyKey := req.IdempotencyKey
	if idempotencyKey == "" {
		idempotencyKey = fmt.Sprintf("booking_%s_%d", userID, time.Now().UnixNano())
	}

	// ── Validation & lookups — read-only, before the transaction opens ───

	// 1. Idempotency check via ledger (prevents duplicate ledger entries).
	actualLedger, err := s.ledgerRepo.GetByIdempotencyKey(ctx, idempotencyKey)
	if err != nil {
		return nil, err
	}
	if actualLedger != nil && actualLedger.ReferenceID != nil {
		// Already processed this booking, return the original.
		return s.bookingRepo.GetByID(ctx, *actualLedger.ReferenceID)
	}

	// 2. Fraud check
	flagged, err := s.payoutRepo.HasActiveFraudFlag(ctx, userID)
	if err != nil {
		return nil, err
	}
	if flagged {
		return nil, errors.New("your account is blocked due to suspicious activity")
	}

	// 3. Validate event exists
	evt, err := s.eventRepo.GetByID(ctx, req.EventID)
	if err != nil {
		return nil, err
	}
	if evt == nil {
		return nil, errors.New("event not found")
	}

	if req.DirectUPI && paidByUPI(evt) {
		// A retry of the same request gets the seat it already holds.
		held, err := s.upiBookingIDs(ctx, `SELECT p.booking_id FROM upi_payments p JOIN bookings b ON b.id = p.booking_id WHERE b.user_id = $1 AND b.idempotency_key = $2`, userID, idempotencyKey)
		if err != nil {
			return nil, err
		}
		if len(held) > 0 {
			return s.GetBooking(ctx, held[0])
		}
		if err := s.dropHeldSeats(ctx, userID, evt.ID); err != nil {
			return nil, err
		}
	}

	// 3b. Attendee-details gate — if this event requires extra attendee details,
	// the guest's saved attendee profile must have every required field. This is
	// the server-side guard behind the booking-form; the client collects + upserts
	// the profile before calling this.
	if evt.RequiresAttendeeDetails && len(evt.AttendeeFields) > 0 {
		profile, err := s.attendeeRepo.GetByUserID(ctx, userID)
		if err != nil {
			return nil, err
		}
		for _, field := range evt.AttendeeFields {
			if !profile.HasField(field) {
				return nil, errors.New("please complete attendee details before booking")
			}
		}
	}

	// 3b-bis. Resolve the occurrence first: the RSVP gate below is per-session,
	// so it has to know which session is being booked. For recurring and
	// custom-date events the client sends the date the guest picked; otherwise
	// the event has exactly one and that is it.
	occurrenceDate := evt.Time
	if req.OccurrenceDate != nil {
		occurrenceDate = *req.OccurrenceDate
	}

	// 3c. Private-event gate — the authoritative check behind the client's unlock
	// prompt. Never trust a client-side "unlocked" flag; trusted host flows
	// (walk-in) bypass this deliberately, because a host admitting someone at the
	// door IS the approval.
	//
	// Which gate applies depends on the event's PrivateAccessMode:
	//
	//   rsvp    — the guest must hold an APPROVED join request FOR THIS SLOT. A
	//             passkey or coupon must NOT open this door, or the host's
	//             vetting could be bypassed by anyone holding a code, and an
	//             approval on one date must not carry to another.
	//   passkey — the original behaviour: the shared access passkey, or a valid
	//             per-guest code (a coupon), whichever the guest entered. The
	//             code may arrive in coupon_code or the passkey field, and a code
	//             that unlocks also comps the booking (see step 6b).
	var gateCoupon *models.Coupon
	if evt.IsPrivate && !req.BypassPasskey && evt.PrivateAccessMode == models.PrivateAccessModeRSVP {
		approved := false
		if s.joinRequestRepo != nil {
			jr, err := s.joinRequestRepo.GetLiveForUser(ctx, evt.ID, userID, occurrenceDate)
			if err != nil {
				return nil, err
			}
			approved = jr != nil && jr.Status == models.JoinRequestApproved
		}
		if !approved {
			return nil, errors.New("your request to join this session hasn't been approved yet")
		}
	} else if evt.IsPrivate && !req.BypassPasskey {
		unlocked := passkeyMatches(evt, req.Passkey)
		if !unlocked {
			candidate := strings.TrimSpace(req.CouponCode)
			if candidate == "" {
				candidate = strings.TrimSpace(req.Passkey)
			}
			if candidate != "" {
				// A promoter's code is posted publicly, so it never opens a
				// private event; the host shares the passkey separately.
				if c, verr := s.validateCoupon(ctx, evt, userID, candidate); verr == nil && !s.isPromoterCoupon(ctx, c.ID) {
					gateCoupon = c
					unlocked = true
				}
			}
		}
		if !unlocked {
			return nil, errors.New("invalid passkey")
		}
	}

	// 4. Occurrence date was resolved at step 3b-bis, above the private gate.

	// 5. Overbooking prevention — check capacity per occurrence date.
	// This is a cheap early rejection so an obviously-full slot never reaches the
	// wallet debit. It is NOT the guard: two concurrent requests can both pass it.
	// The authoritative check runs under a row lock inside the transaction below
	// (bug C4).
	currentBooked, err := s.bookingRepo.GetTotalBookedQuantityForOccurrence(ctx, req.EventID, occurrenceDate)
	if err != nil {
		return nil, err
	}
	if currentBooked+req.Quantity > evt.Capacity {
		return nil, errors.New("event capacity exceeded")
	}

	// 6. Price calculation. The unit price is always server-derived — the client
	//    only chooses WHICH tier, never the amount. Resolution order:
	//    - a tier was chosen → validate it belongs to this event & is active, use it;
	//    - the event has tiers but none chosen → reject (must pick a ticket type);
	//    - no tiers → legacy single event price.
	var pricePerTicketCents int64 = 0
	var priceTierID *uuid.UUID
	var priceTierName *string // matches the ticket type to an Event Boost rate
	if req.PriceTierID != nil {
		tier, err := s.tierRepo.GetByID(ctx, *req.PriceTierID)
		if err != nil {
			return nil, err
		}
		if tier == nil || tier.EventID != evt.ID || !tier.IsActive {
			return nil, errors.New("invalid ticket tier for this event")
		}
		pricePerTicketCents = tier.PriceCents
		priceTierID = &tier.ID
		priceTierName = &tier.Name
	} else {
		tiers, err := s.tierRepo.ListByEventID(ctx, evt.ID)
		if err != nil {
			return nil, err
		}
		// A pass covers the session whatever tiers the event sells — the guest
		// already paid, so there is no ticket type left to choose.
		if len(tiers) > 0 && req.PassID == nil {
			return nil, errors.New("please select a ticket type")
		}
		if evt.PriceCents != nil && *evt.PriceCents > 0 {
			pricePerTicketCents = *evt.PriceCents
		}
	}
	totalAmount := pricePerTicketCents * int64(req.Quantity)
	unitPriceCents := pricePerTicketCents

	// 6b. Resolve the code used (for redemption) and whether it waives payment.
	// Access and payment are decoupled: a code that unlocked a private event
	// (gateCoupon) or an explicit code (req.CouponCode) is recorded and redeemed —
	// single-use — regardless. It waives the price ONLY when it's a free-booking
	// code (GrantsFree), or partly when it's a percentage-discount code
	// (DiscountPercent); an access code (a per-guest passkey) just unlocks and the
	// guest pays. The shared passkey never comps — "free for everyone" is instead
	// the event being priced free (which already makes totalAmount 0 above).
	var couponID *uuid.UUID
	comp := gateCoupon
	if comp == nil && strings.TrimSpace(req.CouponCode) != "" {
		c, err := s.validateCoupon(ctx, evt, userID, req.CouponCode)
		if err != nil {
			return nil, err
		}
		comp = c
	}
	if comp != nil {
		couponID = &comp.ID // redeem the single-use code, whether access or free
		if totalAmount > 0 && comp.GrantsFree {
			totalAmount = 0
		}
		// A percentage-discount code lowers the ticket total. It runs before the
		// fee split below, so commission and the guest booking fee are both taken
		// on what the guest actually pays — the host absorbs the discount.
		totalAmount -= comp.DiscountCents(totalAmount)
	}

	// 6c. Paid-offline (bulk import): the host already collected this money
	// themselves, so nothing may move through the platform. Zeroing the total
	// here — after unitPriceCents was snapshotted above — routes the rest of this
	// function down the same no-money path a free event takes: no wallet debit,
	// no ledger entries, no host earnings, no pending clearance. See the field
	// comment on PaymentCollectedOffline for why crediting earnings would be a
	// money-invention bug rather than a convenience.
	if req.PaymentCollectedOffline {
		totalAmount = 0
	}

	// 6d. Pass-covered reservation. The guest already paid for this session when
	// they bought the pass — the wallet debit, the ledger split and the host's
	// earning all happened then. So this seat is written at amount_cents = 0 and
	// takes the same no-money path a free event takes. Crediting the host here
	// would pay them twice for one pass.
	//
	// The checks below are the readable rejection; the authoritative one is the
	// guarded UPDATE in passRepo.ConsumeSession inside the transaction, which is
	// what stops two concurrent reservations spending the same last session.
	var pass *models.UserPass
	if req.PassID != nil {
		if s.passRepo == nil {
			return nil, errors.New("monthly passes are not available")
		}
		if couponID != nil {
			return nil, errors.New("a code can't be combined with a pass session")
		}
		p, err := s.passRepo.GetByID(ctx, *req.PassID)
		if err != nil {
			return nil, err
		}
		if p == nil || p.UserID != userID || p.EventID != evt.ID {
			return nil, errors.New("pass not found")
		}
		if req.Quantity != 1 {
			return nil, errors.New("a monthly pass covers one guest per session")
		}
		if !p.IsUsable(occurrenceDate) {
			return nil, errors.New("your pass does not cover this session")
		}
		pass = p
		// A pass session covers the event's BASIC ticket — its cheapest active
		// tier, or the single price when there are no tiers. Choosing a pricier
		// tier (Gold over Bronze) charges only the difference, through the
		// normal money path below: that difference is new money the pass never
		// paid for, so crediting the host for it is not a double payment.
		upgradeCents, baseTierID, err := s.passUpgradeCents(ctx, evt.ID, pricePerTicketCents, priceTierID)
		if err != nil {
			return nil, err
		}
		if priceTierID == nil {
			priceTierID = baseTierID // record which ticket the pass covered
		}
		totalAmount = upgradeCents
		unitPriceCents = upgradeCents // 0 = fully covered; pass_id explains why
	}

	// 7. Get user account (must exist)
	userAccount, err := s.accountRepo.GetByOwner(ctx, models.AccountOwnerUser, userID)
	if err != nil {
		return nil, err
	}
	if userAccount == nil {
		return nil, errors.New("user account not found")
	}

	// 7b. Direct UPI: the guest pays the host's own account, so from here on the
	// booking moves no money (like a paid-offline one) and carries no fee. It
	// only holds the seat until the host confirms the payment.
	var directPayment *models.UPIPayment
	if totalAmount > 0 && paidByUPI(evt) {
		if !req.DirectUPI || req.PassID != nil || bookingSource(req.Source) != models.BookingSourceOnline {
			return nil, ErrDirectUPI
		}
		if h, err := s.hostRepo.GetByID(ctx, evt.HostID); err != nil {
			return nil, fmt.Errorf("host lookup failed: %w", err)
		} else if h == nil || h.ApplicationStatus != models.HostApplicationApproved {
			return nil, ErrHostCannotSell
		}
		if !occurrenceDate.After(time.Now()) {
			return nil, upiErr(http.StatusConflict, "event_started", "This event has already started.")
		}
		if paused, err := s.upiPaused(ctx, evt.HostID); err != nil {
			return nil, err
		} else if paused {
			return nil, upiErr(http.StatusConflict, "upi_paused", "This host can't take new bookings right now.")
		}
		if directPayment, err = s.hostUPI(ctx, evt.HostID); err != nil {
			return nil, err
		}
		directPayment.AmountCents = totalAmount
		totalAmount = 0
		req.AutoConfirm = false
	}

	// 8. Platform & host accounts + fee split (paid events only). Each host may
	// have its own platform_fee_percentage override (set by admin); it falls
	// back to the global platform_settings default when unset.
	var platformAccount, hostAccount *models.Account
	var host *models.Host
	var platformFee, hostEarning, ticketCents int64
	var appliedPlatformPercentage int
	var boostCharge *BoostCharge // set when the event's Event Boost is live
	var taxSettings *models.TaxSettings
	if totalAmount > 0 {
		platformAccount, err = s.accountRepo.GetByOwner(ctx, models.AccountOwnerPlatform, uuid.Nil)
		if err != nil {
			return nil, fmt.Errorf("platform account not found: %w", err)
		}
		host, err = s.hostRepo.GetByID(ctx, evt.HostID)
		if err != nil {
			return nil, fmt.Errorf("host lookup failed: %w", err)
		}
		// Only a verified host's event can take money, even one that was
		// already live when the host lost approval.
		if host == nil || host.ApplicationStatus != models.HostApplicationApproved {
			return nil, ErrHostCannotSell
		}
		hostAccount, err = s.accountRepo.GetByOwner(ctx, models.AccountOwnerHost, host.ID)
		if err != nil {
			return nil, fmt.Errorf("host account not found: %w", err)
		}

		feeConfig, err := s.payoutRepo.GetPlatformFeeConfig(ctx)
		if err != nil {
			return nil, err
		}
		feeConfig = models.EffectiveFeeConfig(feeConfig, host.PlatformFeePercentage)
		appliedPlatformPercentage = feeConfig.PlatformPercentage
		platformFee = totalAmount * int64(feeConfig.PlatformPercentage) / 100
		hostEarning = totalAmount - platformFee
		ticketCents = totalAmount // post-coupon ticket value, before the guest fee

		// Event Boost: while the event's Boost is live, its commission replaces
		// the per-host / global commission above for this booking. Guest
		// self-serve ticket bookings only: never passes, walk-ins or imports.
		if bookingSource(req.Source) == models.BookingSourceOnline && req.PassID == nil {
			charge, err := boostCommissionFor(ctx, s.db, evt.ID, priceTierName, pricePerTicketCents, totalAmount, time.Now())
			if err != nil {
				return nil, fmt.Errorf("booking: event boost: %w", err)
			}
			if charge != nil {
				boostCharge = charge
				appliedPlatformPercentage = charge.RateBps / 100
				platformFee = charge.CommissionCents
				hostEarning = totalAmount - platformFee
			}
		}

		if taxSettings, err = s.payoutRepo.GetTaxSettings(ctx); err != nil {
			return nil, fmt.Errorf("load tax settings: %w", err)
		}

		// Guest-paid booking fee, on top of the ticket total. Commission above is
		// taken on the tickets only; the fee goes to the platform whole, so
		// amount = service_fee + net_earning still holds for the cancel reversal.
		// Guest self-serve bookings only: walk-ins and imports are host-driven,
		// the guest never sees a total, and walk-in sizes its own top-up.
		if bookingSource(req.Source) == models.BookingSourceOnline {
			bookingFeeConfig, err := s.payoutRepo.GetBookingFeeConfig(ctx)
			if err != nil {
				return nil, err
			}
			bookingFee := bookingFeeConfig.FeeCents(totalAmount)
			totalAmount += bookingFee
			platformFee += bookingFee
		}
	}

	// ── Transaction — every write below commits all-or-nothing ───────────
	// A crash or error at any point rolls the whole booking back: no orphan
	// debit, no partial ledger, no booking without its payment row (bug C3).
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("booking: begin transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	ledgerTx := s.ledgerRepo.WithTx(tx)
	accountTx := s.accountRepo.WithTx(tx)
	bookingTx := s.bookingRepo.WithTx(tx)
	paymentTx := s.paymentRepo.WithTx(tx)
	payoutTx := s.payoutRepo.WithTx(tx)

	// ── Capacity re-check under a row lock (closes bug C4) ────────────────
	// Locking the event row serialises every concurrent booking for this event,
	// so the count below cannot be stale by the time we insert. The step-5 check
	// above only avoids doing work for an already-full slot; this one is what
	// actually prevents the overbook. It matters most for one-on-one events,
	// where capacity is 1 and an off-by-one means two guests hold the same slot.
	// Capacity is re-read from the locked row rather than reused from the copy
	// fetched at step 4, so a host shrinking capacity mid-flight is respected.
	var lockedCapacity int
	var venueStateCode *string // GST state of the venue, for the TCS split
	if err := tx.QueryRowContext(ctx,
		`SELECT capacity, state_code FROM events WHERE id = $1 FOR UPDATE`, evt.ID,
	).Scan(&lockedCapacity, &venueStateCode); err != nil {
		return nil, fmt.Errorf("booking: lock event: %w", err)
	}
	if err := checkSeats(ctx, tx, req.EventID, occurrenceDate, req.Quantity, lockedCapacity, priceTierID); err != nil {
		return nil, err
	}

	// ── Statutory tax lines (TCS/TDS) ────────────────────────────────────
	// Lock order: event row (above), then host row (inside stampTax).
	var tax TaxLines
	if totalAmount > 0 {
		if tax, err = stampTax(ctx, payoutTx, host.ID, TaxInput{TicketCents: ticketCents, NetEarningCents: hostEarning,
			ServiceFeeCents: platformFee, EventStateCode: venueStateCode, Settings: *taxSettings}); err != nil {
			return nil, fmt.Errorf("booking: %w", err)
		}
	}

	// ─────────────────────────────────────────────────────────────────────
	// SWIGGY-STYLE LEDGER FLOW (Immutable Journal)
	// Only process ledger entries for paid events (totalAmount > 0)
	// ─────────────────────────────────────────────────────────────────────
	if totalAmount > 0 {
		// Debit the user's wallet (the DB CHECK rejects an insufficient balance).
		if err := accountTx.Debit(ctx, userAccount.ID, totalAmount); err != nil {
			if errors.Is(err, repository.ErrInsufficientBalance) {
				return nil, errors.New("insufficient wallet balance; please top up first")
			}
			return nil, err
		}

		// The four ledger entries + host earnings. Shared with the monthly-pass
		// purchase so both move money through exactly one implementation.
		if err := creditSplit(ctx, ledgerTx, payoutTx, purchaseSplit{
			UserID:              userID,
			UserAccountID:       userAccount.ID,
			PlatformAccountID:   platformAccount.ID,
			HostAccountID:       hostAccount.ID,
			HostID:              host.ID,
			TotalCents:          totalAmount,
			HostEarningCents:    tax.HostPayoutCents, // net earning less TCS/TDS the platform withholds
			ReferenceID:         req.EventID,
			ReferenceType:       "event",
			IdempotencyKey:      idempotencyKey,
			UserDescription:     fmt.Sprintf("Event registration: %d tickets", req.Quantity),
			PlatformDescription: "Payment received for event registration",
			HostDescription:     fmt.Sprintf("Booking earning (after %d%% commission)", appliedPlatformPercentage),
			PlatformPercentage:  appliedPlatformPercentage,
		}); err != nil {
			return nil, err
		}
	}

	// Create the booking record. When AutoConfirm is set the booking is written
	// as `confirmed` directly in this transaction — so a paid booking is never
	// left stranded at `pending` if a later, separate confirm call fails.
	bookingStatus := models.BookingStatusPending
	if req.AutoConfirm {
		bookingStatus = models.BookingStatusConfirmed
	}
	newBooking := &models.Booking{
		ID:              uuid.New(),
		EventID:         req.EventID,
		UserID:          userID,
		OccurrenceDate:  occurrenceDate,
		Quantity:        req.Quantity,
		Status:          bookingStatus,
		IdempotencyKey:  &idempotencyKey,
		AmountCents:     &totalAmount,
		ServiceFeeCents: &platformFee,
		NetEarningCents: &hostEarning,
		PriceTierID:     priceTierID,
		UnitPriceCents:  &unitPriceCents,
		CouponID:        couponID,
		Source:          bookingSource(req.Source),
		ImportJobID:     req.ImportJobID,
		PassID:          req.PassID,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	if boostCharge != nil {
		newBooking.BoostID = &boostCharge.BoostID
		newBooking.BoostRateBps = &boostCharge.RateBps
		newBooking.BoostCommissionCents = boostCharge.CommissionCents
		newBooking.BoostCommissionGSTCents = boostCharge.GSTCents
	}
	if totalAmount > 0 {
		newBooking.TicketCents = &ticketCents
		newBooking.PlatformFeeGSTCents = tax.PlatformFeeGSTCents
		newBooking.TCSCents = tax.TCSCents
		newBooking.TCSInterstate = tax.TCSInterstate
		newBooking.TDSCents = tax.TDSCents
		newBooking.HostPayoutCents = &tax.HostPayoutCents
	}
	if err := bookingTx.Create(ctx, newBooking); err != nil {
		return nil, fmt.Errorf("failed to create booking: %w", err)
	}
	if directPayment != nil {
		if err := startUPIPayment(ctx, tx, newBooking, directPayment); err != nil {
			return nil, fmt.Errorf("booking: hold seat for UPI payment: %w", err)
		}
	}

	// Atomically redeem the coupon inside the booking tx — the UPDATE guard
	// refuses to exceed max_redemptions, so two concurrent bookings can't both
	// claim the last comp. Rolls back the whole booking if the cap was hit.
	if couponID != nil {
		if err := s.couponRepo.WithTx(tx).Redeem(ctx, *couponID); err != nil {
			if errors.Is(err, repository.ErrCouponExhausted) {
				return nil, errors.New("this coupon has reached its redemption limit")
			}
			return nil, fmt.Errorf("failed to redeem coupon: %w", err)
		}
	}

	// Spend one session off the pass, in the same transaction as the booking.
	// The guards live in the UPDATE, so the last included session cannot be
	// taken twice; a rejection rolls the whole reservation back.
	if pass != nil {
		if err := s.passRepo.WithTx(tx).ConsumeSession(ctx, pass.ID, occurrenceDate); err != nil {
			if errors.Is(err, repository.ErrPassUnusable) {
				return nil, errors.New("your pass does not cover this session")
			}
			return nil, fmt.Errorf("failed to use pass session: %w", err)
		}
	}

	// Create the payment record and link it to the booking (bookings.payment_id).
	displayRef := fmt.Sprintf("BK-%05d", time.Now().UnixMilli()%100000)
	bookingPayment := &models.Payment{
		ID:               uuid.New(),
		IdempotencyKey:   idempotencyKey,
		AccountID:        userAccount.ID,
		Type:             models.PaymentTypeBooking,
		ReferenceID:      &newBooking.ID,
		AmountCents:      totalAmount,
		Status:           models.PaymentStatusCompleted,
		RetryCount:       0,
		DisplayReference: &displayRef,
		CreatedAt:        time.Now(),
		UpdatedAt:        time.Now(),
	}
	if err := paymentTx.Create(ctx, bookingPayment); err != nil {
		return nil, fmt.Errorf("failed to create payment record: %w", err)
	}
	if err := bookingTx.UpdatePaymentID(ctx, newBooking.ID, bookingPayment.ID); err != nil {
		return nil, fmt.Errorf("failed to link payment to booking: %w", err)
	}
	newBooking.PaymentID = &bookingPayment.ID

	// ── Fee invoice (billing core) ───────────────────────────────────────
	// The guest booking fee is what was paid on top of the tickets. Written in
	// this transaction so a booking and its invoice number commit together.
	if totalAmount > 0 {
		tickets := "1 ticket"
		if req.Quantity != 1 {
			tickets = fmt.Sprintf("%d tickets", req.Quantity)
		}
		if _, err := issueFeeInvoice(ctx, tx, FeeSale{
			SourceType: models.InvoiceSourceBooking, SourceID: newBooking.ID, UserID: userID,
			EventID: &evt.ID, EventTitle: evt.Title, FeeCents: totalAmount - ticketCents, At: newBooking.CreatedAt,
			Description: fmt.Sprintf("Platform fee for booking %s (%s)", evt.Title, tickets),
		}); err != nil {
			return nil, fmt.Errorf("booking: %w", err)
		}
	}

	// ── Commit ───────────────────────────────────────────────────────────
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("booking: commit transaction: %w", err)
	}
	committed = true

	s.dispatcher.Publish(event.BookingCreated, newBooking)

	fmt.Printf("[BOOKING] CreateBooking SUCCESS: id=%s, user=%s, event=%s, total=%d, host_earning=%d, platform_fee=%d, autoconfirm=%t\n",
		newBooking.ID, userID, req.EventID, totalAmount, hostEarning, platformFee, req.AutoConfirm)

	// Auto-confirm side effects: the status is already `confirmed` (committed
	// above), so here we only bump the event's booking counter, optionally notify
	// the guest, and publish the confirmed event. These are non-fatal — the
	// booking is already valid and paid.
	if req.AutoConfirm {
		if err := s.eventRepo.IncrementBookingCount(ctx, newBooking.EventID, newBooking.Quantity); err != nil {
			fmt.Printf("[BOOKING] ERROR: IncrementBookingCount failed: %v\n", err)
		}
		if req.Notify {
			s.sendConfirmationNotificationsAsync(newBooking)
		}
		s.dispatcher.Publish(event.BookingConfirmed, newBooking)
	}

	return newBooking, nil
}

var (
	errEventFull     = errors.New("event capacity exceeded")
	errTicketSoldOut = errors.New("this ticket type is sold out")
)

// checkSeats reports whether quantity more seats fit the session and, when a
// ticket type is chosen, that type's own limit (e.g. only 10 Gold seats). Call
// it with the event row locked, so two guests can't both take the last seat.
// A pass booking that records the basic ticket counts against that ticket too.
func checkSeats(ctx context.Context, tx *sql.Tx, eventID uuid.UUID, occurrence time.Time, quantity, capacity int, tierID *uuid.UUID) error {
	booked, err := repository.NewBookingRepository(nil).WithTx(tx).GetTotalBookedQuantityForOccurrence(ctx, eventID, occurrence)
	if err != nil {
		return err
	}
	if booked+quantity > capacity {
		return errEventFull
	}
	if tierID == nil {
		return nil
	}
	var tierCapacity sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT capacity FROM event_price_tiers WHERE id = $1`, *tierID,
	).Scan(&tierCapacity); err != nil {
		return fmt.Errorf("booking: read ticket limit: %w", err)
	}
	if !tierCapacity.Valid {
		return nil
	}
	var tierBooked int
	if err := tx.QueryRowContext(ctx,
		// Counted by ticket name, so seats booked on an older row of
		// the same ticket type (before the host edited the event) count.
		`SELECT COALESCE(SUM(b.quantity), 0)
		   FROM bookings b
		   JOIN event_price_tiers t ON t.id = b.price_tier_id
		  WHERE b.event_id = $1 AND b.occurrence_date = $2
		    AND b.status IN ('pending', 'confirmed')
		    AND lower(trim(t.name)) = (SELECT lower(trim(name)) FROM event_price_tiers WHERE id = $3)`,
		eventID, occurrence, *tierID,
	).Scan(&tierBooked); err != nil {
		return fmt.Errorf("booking: count ticket seats: %w", err)
	}
	if int64(tierBooked+quantity) > tierCapacity.Int64 {
		return errTicketSoldOut
	}
	return nil
}

// Helper to create string pointers
func strPtr(s string) *string {
	return &s
}

// passUpgradeCents is what a pass holder pays on top of their pass for the
// ticket they picked: the chosen tier's price minus the basic (cheapest active)
// tier's price. It also returns the basic tier's id, so a pass booking with no
// tier chosen still records which ticket it took. No tiers → nothing to pay.
func (s *bookingService) passUpgradeCents(ctx context.Context, eventID uuid.UUID, chosenCents int64, chosenTierID *uuid.UUID) (int64, *uuid.UUID, error) {
	tiers, err := s.tierRepo.ListByEventID(ctx, eventID)
	if err != nil {
		return 0, nil, err
	}
	var base *models.EventPriceTier
	for i := range tiers {
		t := &tiers[i]
		if !t.IsActive {
			continue
		}
		if base == nil || t.PriceCents < base.PriceCents {
			base = t
		}
	}
	if base == nil {
		return 0, nil, nil
	}
	if chosenTierID == nil {
		return 0, &base.ID, nil
	}
	if diff := chosenCents - base.PriceCents; diff > 0 {
		return diff, &base.ID, nil
	}
	return 0, &base.ID, nil
}

// passkeyMatches reports whether the provided value equals the event's shared
// access passkey (trimmed, case-insensitive).
func passkeyMatches(evt *models.Event, provided string) bool {
	if evt.AccessPasskey == nil {
		return false
	}
	want := strings.TrimSpace(*evt.AccessPasskey)
	return want != "" && strings.EqualFold(strings.TrimSpace(provided), want)
}

// isPromoterCoupon reports whether a coupon is a promoter's linked code. Its
// own query, so a database without the promoter_links migration reads false
// instead of breaking checkout.
func (s *bookingService) isPromoterCoupon(ctx context.Context, couponID uuid.UUID) bool {
	if s.db == nil {
		return false
	}
	var is bool
	if err := s.db.QueryRowContext(ctx, `SELECT promoter_id IS NOT NULL FROM coupons WHERE id = $1`, couponID).Scan(&is); err != nil {
		return false
	}
	return is
}

// validateCoupon resolves and validates a comp code for this event+user WITHOUT
// redeeming it (the atomic increment happens inside the booking tx via
// couponRepo.Redeem). It returns the coupon when the code is valid, or a
// user-facing error explaining why it isn't. Also used by the dry-run validate
// endpoint so the checkout UI can preview before booking.
func (s *bookingService) validateCoupon(ctx context.Context, evt *models.Event, userID uuid.UUID, code string) (*models.Coupon, error) {
	coupon, err := s.couponRepo.FindForCode(ctx, evt.HostID, evt.ID, strings.TrimSpace(code))
	if err != nil {
		return nil, err
	}
	if coupon == nil {
		return nil, errors.New("invalid coupon code")
	}
	if !coupon.IsActive {
		return nil, errors.New("this coupon is no longer active")
	}
	now := time.Now()
	if coupon.ValidFrom != nil && now.Before(*coupon.ValidFrom) {
		return nil, errors.New("this coupon is not valid yet")
	}
	if coupon.ValidUntil != nil && now.After(*coupon.ValidUntil) {
		return nil, errors.New("this coupon has expired")
	}
	if coupon.MaxRedemptions != nil && coupon.TimesRedeemed >= *coupon.MaxRedemptions {
		return nil, errors.New("this coupon has reached its redemption limit")
	}
	if coupon.PerUserLimit != nil {
		used, err := s.couponRepo.CountUserRedemptions(ctx, coupon.ID, userID)
		if err != nil {
			return nil, err
		}
		if used >= *coupon.PerUserLimit {
			return nil, errors.New("you have already used this coupon")
		}
	}
	return coupon, nil
}

// ValidateCoupon is the exported dry-run used by the checkout UI to preview a
// code before booking. The authoritative check re-runs inside CreateBooking.
func (s *bookingService) ValidateCoupon(ctx context.Context, eventID, userID uuid.UUID, code string) (*models.Coupon, error) {
	evt, err := s.eventRepo.GetByID(ctx, eventID)
	if err != nil {
		return nil, err
	}
	if evt == nil {
		return nil, errors.New("event not found")
	}
	return s.validateCoupon(ctx, evt, userID, code)
}

func (s *bookingService) ConfirmBooking(ctx context.Context, bookingID uuid.UUID) (*models.Booking, error) {
	return s.confirmBooking(ctx, bookingID, true)
}

// ConfirmBookingSilent confirms a booking but skips the guest notifications.
func (s *bookingService) ConfirmBookingSilent(ctx context.Context, bookingID uuid.UUID) (*models.Booking, error) {
	return s.confirmBooking(ctx, bookingID, false)
}

func (s *bookingService) confirmBooking(ctx context.Context, bookingID uuid.UUID, notify bool) (*models.Booking, error) {
	fmt.Printf("[BOOKING] ConfirmBooking: bookingID=%s notify=%t\n", bookingID, notify)

	booking, err := s.bookingRepo.GetByID(ctx, bookingID)
	if err != nil {
		fmt.Printf("[BOOKING] ConfirmBooking: GetByID error: %v\n", err)
		return nil, err
	}
	if booking == nil {
		fmt.Printf("[BOOKING] ConfirmBooking: booking not found\n")
		return nil, errors.New("booking not found")
	}
	// Idempotent: an already-confirmed booking is a no-op success. This makes the
	// frontend's separate confirm call harmless now that paid bookings are
	// auto-confirmed at creation (no double-notify, no error).
	if booking.Status == models.BookingStatusConfirmed {
		fmt.Printf("[BOOKING] ConfirmBooking: already confirmed, no-op\n")
		return booking, nil
	}
	if booking.Status != models.BookingStatusPending {
		fmt.Printf("[BOOKING] ConfirmBooking: cannot confirm from status=%s\n", booking.Status)
		return nil, fmt.Errorf("booking cannot be confirmed from status: %s", booking.Status)
	}

	// Paid straight to the host: only the host's own answer confirms it
	// (AnswerUPIPayment). Guests can reach this call for their own booking.
	if err := s.attachUPI(ctx, booking); err != nil {
		return nil, err
	} else if booking.DirectPayment != nil {
		return nil, ErrDirectUPI
	}

	fmt.Printf("[BOOKING] ConfirmBooking: status=%s -> confirmed, quantity=%d\n", booking.Status, booking.Quantity)
	booking.Status = models.BookingStatusConfirmed
	booking.UpdatedAt = time.Now()

	if err := s.bookingRepo.UpdateStatus(ctx, bookingID, models.BookingStatusConfirmed); err != nil {
		fmt.Printf("[BOOKING] ConfirmBooking: UpdateStatus error: %v\n", err)
		return nil, err
	}

	// Increment event's total_bookings counter
	fmt.Printf("[BOOKING] ConfirmBooking: incrementing event %s by %d\n", booking.EventID, booking.Quantity)
	if err := s.eventRepo.IncrementBookingCount(ctx, booking.EventID, booking.Quantity); err != nil {
		fmt.Printf("[BOOKING] ERROR: IncrementBookingCount failed: %v\n", err)
		// Non-critical — booking already confirmed, counter reconciliation can happen in background
	}

	// Send booking confirmation notification (async, non-blocking). Skipped for
	// silent confirmations (admin on-spot bookings have only a synthetic contact).
	if notify {
		s.sendConfirmationNotificationsAsync(booking)
	}

	fmt.Printf("[BOOKING] ConfirmBooking: SUCCESS (notify=%t)\n", notify)
	s.dispatcher.Publish(event.BookingConfirmed, booking)
	return booking, nil
}

// sendConfirmationNotificationsAsync sends the WhatsApp + email booking
// confirmation in the background. Best-effort; failures are logged, not fatal.
func (s *bookingService) sendConfirmationNotificationsAsync(booking *models.Booking) {
	// Unconfigured notifications (no Twilio/Kapso keys) leave this nil; calling
	// through it would panic in the goroutine and take the whole server down.
	if s.notificationService == nil {
		return
	}
	go func() {
		user, err := s.userRepo.GetByID(context.Background(), booking.UserID)
		if err != nil || user == nil {
			fmt.Printf("[BOOKING] ERROR: Failed to fetch user for notification: %v\n", err)
			return
		}
		evt, err := s.eventRepo.GetByID(context.Background(), booking.EventID)
		if err != nil || evt == nil {
			fmt.Printf("[BOOKING] ERROR: Failed to fetch event for notification: %v\n", err)
			return
		}
		if s.notificationService.GetKapsoClient() == nil {
			if err := s.notificationService.SendBookingConfirmationWhatsapp(context.Background(), booking, user, evt); err != nil {
				fmt.Printf("[BOOKING] ERROR: Failed to send WhatsApp notification: %v\n", err)
			}
		}
		if err := s.notificationService.SendBookingConfirmationEmail(context.Background(), booking, user, evt); err != nil {
			fmt.Printf("[BOOKING] ERROR: Failed to send Email notification: %v\n", err)
		}
	}()
}

func (s *bookingService) CancelBooking(ctx context.Context, bookingID uuid.UUID, userID uuid.UUID, refundDestination RefundDestination) (*models.Booking, error) {
	booking, err := s.bookingRepo.GetByID(ctx, bookingID)
	if err != nil {
		return nil, err
	}
	if booking == nil {
		return nil, errors.New("booking not found")
	}
	if booking.UserID != userID {
		return nil, errors.New("not authorized to cancel this booking")
	}
	if booking.Status == models.BookingStatusCancelled || booking.Status == models.BookingStatusRefunded {
		return nil, errors.New("booking is already cancelled or refunded")
	}
	// Guard: cannot cancel after the event has already happened. The buyer has
	// either attended or missed the event; refunding now would create money out
	// of thin air on the host's side. (Same reason CancelEvent skips past
	// bookings — see eventService.CancelEvent.)
	if booking.OccurrenceDate.Before(time.Now()) {
		return nil, errors.New("this event has already happened — cancellation is no longer available")
	}
	// A guest who already gave up the seat under a no-refund policy (see below).
	if booking.CancelledAt != nil {
		return nil, errors.New("booking is already cancelled or refunded")
	}

	// A guest cancel outside the policy's refund window gives up the seat and
	// keeps no money back. Same rule and same row shape as the Node backend
	// (booking/PARITY.md): the booking stays `confirmed` with cancelled_at set,
	// because hosts are paid from confirmed rows, and a ₹0 refund_credit ledger
	// row claims the refund idempotency key so no later cancel can refund it.
	//
	// A pass session follows the same window even when it cost ₹0: inside it,
	// the session goes back on the pass (performCancellation releases it);
	// outside it, the guest gives up the seat and the session stays used —
	// exactly what a paid ticket would lose.
	if (booking.AmountCents != nil && *booking.AmountCents > 0) || booking.PassID != nil {
		evt, err := s.eventRepo.GetByID(ctx, booking.EventID)
		if err != nil {
			return nil, fmt.Errorf("cancel: load event: %w", err)
		}
		var policy *string
		if evt != nil && evt.CancellationPolicy != nil {
			p := string(*evt.CancellationPolicy)
			policy = &p
		}
		if !RefundDueOnCancel(policy, booking.OccurrenceDate, time.Now()) {
			return s.cancelWithoutRefund(ctx, booking, policy)
		}
	}

	cancelled, err := s.performCancellation(ctx, booking, false)
	if err != nil {
		return nil, err
	}

	// If the user picked "refund to source", additionally chain a Razorpay
	// refund of the funding top-up — money goes from their wallet back to the
	// original card/UPI. Best-effort: if it fails (no eligible top-up, gateway
	// rejection, etc.), the F4 wallet refund stands and the booking is still
	// correctly cancelled — the user just keeps the money in their wallet.
	if refundDestination == RefundDestinationSource {
		s.tryChainSourceRefundOnCancel(ctx, cancelled)
	}
	return cancelled, nil
}

// cancelWithoutRefund releases a guest's seat with no money moving: a ₹0
// refund_credit ledger row (claiming the refund idempotency key) plus
// cancelled_at on the still-confirmed booking, in one transaction.
func (s *bookingService) cancelWithoutRefund(ctx context.Context, booking *models.Booking, policy *string) (*models.Booking, error) {
	userAccount, err := s.accountRepo.GetByOwner(ctx, models.AccountOwnerUser, booking.UserID)
	if err != nil {
		return nil, fmt.Errorf("cancel: load user account: %w", err)
	}
	if userAccount == nil {
		return nil, errors.New("cancel: user account not found")
	}
	policyName := "policy"
	if policy != nil {
		policyName = *policy
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("cancel: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	key := "refund_credit_" + booking.ID.String()
	if existing, err := s.ledgerRepo.WithTx(tx).GetByIdempotencyKey(ctx, key); err != nil {
		return nil, fmt.Errorf("cancel: refund idempotency check: %w", err)
	} else if existing != nil {
		return nil, errors.New("booking is already cancelled or refunded")
	}
	if _, err := s.ledgerRepo.WithTx(tx).Create(ctx, &models.TransactionLedger{
		ID:             uuid.New(),
		AccountID:      userAccount.ID,
		Type:           models.LedgerTypeRefundCredit,
		AmountCents:    0,
		ReferenceID:    &booking.ID,
		ReferenceType:  strPtr("booking"),
		IdempotencyKey: &key,
		Description:    strPtr(fmt.Sprintf("Cancelled by guest — non-refundable (%s)", policyName)),
		Status:         models.LedgerStatusCompleted,
		CreatedAt:      time.Now(),
		CreatedBy:      &booking.UserID,
	}); err != nil {
		return nil, fmt.Errorf("cancel: write no-refund ledger entry: %w", err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE bookings SET cancelled_at = NOW(), updated_at = NOW()
		  WHERE id = $1 AND status = 'confirmed' AND cancelled_at IS NULL`, booking.ID)
	if err != nil {
		return nil, fmt.Errorf("cancel: mark booking cancelled: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, errors.New("booking is already cancelled or refunded")
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("cancel: commit: %w", err)
	}

	now := time.Now()
	booking.CancelledAt = &now
	return booking, nil
}

// tryChainSourceRefundOnCancel attempts to source-refund the booking amount
// against the user's most-recent refundable top-up. Best-effort — any failure
// is logged and ignored; the booking-cancel + wallet-credit already committed
// so the user is whole either way.
//
// Lot selection is LIFO (newest top-up first), matching the policy documented
// in skill flows.md §11 / bugs-and-risks.md F7.
func (s *bookingService) tryChainSourceRefundOnCancel(ctx context.Context, b *models.Booking) {
	if b == nil || b.AmountCents == nil || *b.AmountCents <= 0 {
		return // free booking — nothing to source-refund
	}
	if s.userService == nil {
		fmt.Printf("[CANCEL/SOURCE] userService not wired — skipping source refund for booking %s\n", b.ID)
		return
	}
	amountCents := *b.AmountCents

	userAccount, err := s.accountRepo.GetByOwner(ctx, models.AccountOwnerUser, b.UserID)
	if err != nil || userAccount == nil {
		fmt.Printf("[CANCEL/SOURCE] user account lookup failed for %s: %v — keeping wallet refund\n", b.UserID, err)
		return
	}
	topup, err := s.paymentRepo.FindMostRecentRefundableTopup(ctx, userAccount.ID, amountCents)
	if err != nil {
		fmt.Printf("[CANCEL/SOURCE] top-up lookup error for user %s: %v — keeping wallet refund\n", b.UserID, err)
		return
	}
	if topup == nil {
		fmt.Printf("[CANCEL/SOURCE] no refundable top-up for user %s with >= %d cents headroom — keeping wallet refund\n", b.UserID, amountCents)
		return
	}

	if _, err := s.userService.RefundTopUpToSource(ctx, topup.ID, SourceRefundRequest{
		AmountCents:    amountCents,
		Reason:         fmt.Sprintf("User-requested source refund on booking cancellation %s", b.ID),
		IdempotencyKey: "source_refund_" + b.ID.String(),
	}); err != nil {
		fmt.Printf("[CANCEL/SOURCE] source refund failed for booking %s (top-up %s): %v — wallet refund retained\n", b.ID, topup.ID, err)
	}
}

func (s *bookingService) CancelBookingByHost(ctx context.Context, bookingID uuid.UUID) (*models.Booking, error) {
	booking, err := s.bookingRepo.GetByID(ctx, bookingID)
	if err != nil {
		return nil, err
	}
	if booking == nil {
		return nil, errors.New("booking not found")
	}
	if booking.Status == models.BookingStatusCancelled || booking.Status == models.BookingStatusRefunded {
		return nil, errors.New("booking is already cancelled or refunded")
	}

	// For host-initiated cancellations, we could trigger a specific "Host Cancelled" event
	return s.performCancellation(ctx, booking, true)
}

// performCancellation cancels a booking and reverses its money movements.
//
// It reverses the booking's effect through the transaction ledger so that
// accounts.balance_cents stays in sync with SUM(transaction_ledger) — the
// previous implementation moved balances directly with no ledger entries,
// which permanently drifted the ledger (bug H2).
//
// The four reversal effects:
//   - user:     refund_credit  (+amount)   ledger entry + wallet credit
//   - host:     cancellation_debit (-net)  ledger entry; host_earnings reduced
//   - platform: cancellation_debit (-fee)  ledger entry
//   - the original `booking` payment row is marked `reversed`
//
// Host/platform accounts.balance_cents are intentionally NOT touched: the
// booking flow never credits them (host money lives in host_earnings), so
// debiting them here would only recreate drift. See bugs-and-risks.md "3c".
//
// All writes run on one *sql.Tx and commit together, or roll back together —
// a crash or error mid-way leaves the booking entirely uncancelled rather than
// in a partial state.
// bookingReversalAmounts is what a full cancellation takes back from the host
// and from the platform. The host was credited only host_payout (net − TCS −
// TDS); the platform holds the fee plus the withheld tax, so it gives back
// both. The two always add up to amount_cents.
func bookingReversalAmounts(b *models.Booking) (hostCents, platformCents int64) {
	if b.ServiceFeeCents != nil {
		platformCents = *b.ServiceFeeCents
	}
	return b.PayableCents(), platformCents + b.TCSCents + b.TDSCents
}

// hostCancel marks a refund the host chose (cancelling the event, pausing its
// sessions): the guest is still refunded in full, but a booking's Event Boost
// commission stays owed by the host, because the ads already ran. It moves from
// the platform's reversal to the host's, so the books still balance, and the
// booking is flagged boost_commission_kept for earnings, invoices and reports.
// keptBoostCommission is the Event Boost commission a cancellation leaves owed
// by the host: all of it when the host refunds a paid boosted booking, else 0.
func keptBoostCommission(b *models.Booking, hostCancel bool) int64 {
	if !hostCancel || b.AmountCents == nil || *b.AmountCents <= 0 || b.BoostCommissionCents <= 0 {
		return 0
	}
	return b.BoostCommissionCents
}

func (s *bookingService) performCancellation(ctx context.Context, booking *models.Booking, hostCancel bool) (*models.Booking, error) {
	now := time.Now()

	amountCents := int64(0)
	if booking.AmountCents != nil {
		amountCents = *booking.AmountCents
	}
	netEarningCents, serviceFeeCents := bookingReversalAmounts(booking)
	isRefund := amountCents > 0
	keptBoost := keptBoostCommission(booking, hostCancel)
	netEarningCents += keptBoost
	serviceFeeCents -= keptBoost

	// A paid cancellation becomes `refunded`; a free booking becomes `cancelled`.
	finalStatus := models.BookingStatusCancelled
	if isRefund {
		finalStatus = models.BookingStatusRefunded
	}

	// ── Read-only lookups — done before the transaction opens ────────────
	var userAccount *models.Account
	if isRefund {
		ua, err := s.accountRepo.GetByOwner(ctx, models.AccountOwnerUser, booking.UserID)
		if err != nil {
			return nil, fmt.Errorf("cancel: load user account: %w", err)
		}
		if ua == nil {
			return nil, errors.New("cancel: user account not found")
		}
		userAccount = ua
	}

	var hostID uuid.UUID
	var hostAccount *models.Account
	if netEarningCents != 0 { // may be negative: see bookingReversalAmounts
		evt, err := s.eventRepo.GetByID(ctx, booking.EventID)
		if err != nil {
			return nil, fmt.Errorf("cancel: load event: %w", err)
		}
		if evt != nil {
			hostID = evt.HostID
			ha, err := s.accountRepo.GetByOwner(ctx, models.AccountOwnerHost, evt.HostID)
			if err != nil {
				return nil, fmt.Errorf("cancel: load host account: %w", err)
			}
			hostAccount = ha
		}
	}

	var platformAccount *models.Account
	if serviceFeeCents > 0 {
		pa, err := s.accountRepo.GetByOwner(ctx, models.AccountOwnerPlatform, uuid.Nil)
		if err != nil {
			return nil, fmt.Errorf("cancel: load platform account: %w", err)
		}
		platformAccount = pa
	}

	// ── Transaction — everything below commits all-or-nothing ────────────
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("cancel: begin transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	ledgerTx := s.ledgerRepo.WithTx(tx)
	accountTx := s.accountRepo.WithTx(tx)
	bookingTx := s.bookingRepo.WithTx(tx)
	paymentTx := s.paymentRepo.WithTx(tx)
	payoutTx := s.payoutRepo.WithTx(tx)

	// ── Reverse the money, exactly as it was credited ────────────────────
	userAccountID := uuid.Nil
	if userAccount != nil {
		userAccountID = userAccount.ID
	}
	hostAccountID := uuid.Nil
	if hostAccount != nil {
		hostAccountID = hostAccount.ID
	}
	if err := reverseSplit(ctx, ledgerTx, accountTx, paymentTx, payoutTx, refundSplit{
		UserID:          booking.UserID,
		UserAccountID:   userAccountID,
		HostID:          hostID,
		HostAccountID:   hostAccountID,
		PlatformAccount: platformAccount,
		AmountCents:     amountCents,
		NetEarningCents: netEarningCents,
		ServiceFeeCents: serviceFeeCents,
		ReferenceID:     booking.ID,
		ReferenceType:   "booking",
		Noun:            "booking",
	}); err != nil {
		if errors.Is(err, ErrAlreadyRefunded) {
			return nil, errors.New("booking has already been refunded")
		}
		return nil, err
	}

	// The fee is refunded with the booking, so its invoice gets a credit note.
	if _, err := issueCreditNote(ctx, tx, models.InvoiceSourceBooking, booking.ID, now); err != nil {
		return nil, fmt.Errorf("cancel: %w", err)
	}

	if err := cancelUPIPayment(ctx, tx, booking, hostCancel); err != nil {
		return nil, fmt.Errorf("cancel: UPI payment: %w", err)
	}

	// ── Mark the booking ─────────────────────────────────────────────────
	if err := bookingTx.UpdateStatus(ctx, booking.ID, finalStatus); err != nil {
		return nil, fmt.Errorf("cancel: update booking status: %w", err)
	}
	if keptBoost > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE bookings SET boost_commission_kept = true WHERE id = $1`, booking.ID); err != nil {
			return nil, fmt.Errorf("cancel: keep boost commission: %w", err)
		}
	}

	// ── Hand the session back to the pass ────────────────────────────────
	// A pass-covered seat consumed one of the pass's included sessions, and a
	// cancellation that reaches here (host cancel, or a guest inside the refund
	// window) must return it. Any tier-upgrade money is reversed above.
	if booking.PassID != nil && s.passRepo != nil {
		if err := s.passRepo.WithTx(tx).ReleaseSession(ctx, *booking.PassID); err != nil {
			return nil, fmt.Errorf("cancel: release pass session: %w", err)
		}
	}

	// ── Reverse the original booking payment record ──────────────────────
	if bookingPayment, err := paymentTx.GetByReferenceAndType(ctx, booking.ID, models.PaymentTypeBooking); err != nil {
		return nil, fmt.Errorf("cancel: load booking payment: %w", err)
	} else if bookingPayment != nil && bookingPayment.Status != models.PaymentStatusReversed {
		if err := paymentTx.UpdateStatus(ctx, bookingPayment.ID, models.PaymentStatusReversed, nil); err != nil {
			return nil, fmt.Errorf("cancel: reverse booking payment: %w", err)
		}
	}

	// ── Commit ───────────────────────────────────────────────────────────
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("cancel: commit transaction: %w", err)
	}
	committed = true

	booking.Status = finalStatus
	booking.CancelledAt = &now
	s.dispatcher.Publish(event.BookingCancelled, booking)
	// A host who cancelled was told what they owe before they did it.
	if hostCancel {
		return booking, nil
	}
	if err := s.attachUPI(ctx, booking); err != nil {
		fmt.Printf("[UPI] booking %s cancelled, host not emailed: %v\n", booking.ID, err)
	} else if booking.DirectPayment != nil && booking.DirectPayment.Status == models.UPIRefundDue {
		s.notifyUPIAsync(booking, upiMailRefundDue)
	}
	return booking, nil
}

func (s *bookingService) GetUserBookings(ctx context.Context, userID uuid.UUID) ([]*models.Booking, error) {
	all, err := s.bookingRepo.ListByUserID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if err := s.attachUPI(ctx, all...); err != nil {
		return nil, err
	}
	now := time.Now()
	return slices.DeleteFunc(all, func(b *models.Booking) bool { return hidesFromGuest(b.DirectPayment, now) }), nil
}

func (s *bookingService) GetBooking(ctx context.Context, bookingID uuid.UUID) (*models.Booking, error) {
	b, err := s.bookingRepo.GetByID(ctx, bookingID)
	if err != nil || b == nil {
		return b, err
	}
	return b, s.attachUPI(ctx, b)
}

// evaluateScan resolves a scanned ticket into a verdict. Shared by verify and
// check-in so both judge a ticket by exactly the same rules.
func (s *bookingService) evaluateScan(ctx context.Context, req ScanVerifyRequest) (*ScanResult, *repository.BookingScanTarget, error) {
	target, err := s.bookingRepo.GetScanTarget(ctx, req.BookingID)
	if err != nil {
		return nil, nil, err
	}
	if target == nil {
		return &ScanResult{
			Verdict: ScanNotFound,
			Message: "No booking matches this ticket.",
		}, nil, nil
	}

	res := &ScanResult{
		BookingID:      &target.ID,
		GuestName:      target.GuestName,
		GuestEmail:     target.GuestEmail,
		EventTitle:     target.EventTitle,
		OccurrenceDate: &target.OccurrenceDate,
		Quantity:       target.Quantity,
		CheckedInCount: target.CheckedInCount,
		Remaining:      target.Quantity - target.CheckedInCount,
	}

	// A co-host works the same door as the owner, so the scan is judged on
	// "may this host manage the event", not on raw ownership.
	canManage, err := s.eventRepo.HostCanManage(ctx, target.EventID, req.HostID)
	if err != nil {
		return nil, nil, err
	}

	switch {
	case !canManage:
		res.Verdict = ScanForeignHost
		res.Message = "This ticket is for another host's experience."
	case target.EventID != req.EventID:
		res.Verdict = ScanWrongEvent
		res.Message = fmt.Sprintf("This ticket is for a different experience (%s).", target.EventTitle)
	case !target.OccurrenceDate.Equal(req.OccurrenceDate):
		res.Verdict = ScanWrongOccurence
		res.Message = "This ticket is for a different date of this experience."
	case target.Status != models.BookingStatusConfirmed:
		res.Verdict = ScanNotConfirmed
		res.Message = fmt.Sprintf("This booking is %s, not confirmed.", target.Status)
	case target.CheckedInCount >= target.Quantity:
		res.Verdict = ScanAlreadyIn
		res.Message = fmt.Sprintf("All %d guests on this booking are already checked in.", target.Quantity)
	default:
		res.Verdict = ScanValid
		res.Message = fmt.Sprintf("%d of %d guests still to check in.", res.Remaining, target.Quantity)
	}
	return res, target, nil
}

func (s *bookingService) VerifyScannedTicket(ctx context.Context, req ScanVerifyRequest) (*ScanResult, error) {
	res, _, err := s.evaluateScan(ctx, req)
	return res, err
}

func (s *bookingService) CheckInScannedTicket(ctx context.Context, req ScanCheckInRequest) (*ScanResult, error) {
	if req.Count < 1 {
		return nil, errors.New("check-in count must be at least 1")
	}

	res, target, err := s.evaluateScan(ctx, req.ScanVerifyRequest)
	if err != nil {
		return nil, err
	}
	// Anything the verify step rejects is refused here too, unchanged.
	if res.Verdict != ScanValid {
		return res, nil
	}
	if req.Count > res.Remaining {
		res.Verdict = ScanTooMany
		res.Message = fmt.Sprintf("Only %d of %d guests are left to check in.", res.Remaining, target.Quantity)
		return res, nil
	}

	affected, err := s.bookingRepo.CheckInGuests(ctx, repository.CheckInParams{
		BookingID:      req.BookingID,
		HostID:         req.HostID,
		EventID:        req.EventID,
		OccurrenceDate: req.OccurrenceDate,
		Count:          req.Count,
	})
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		// Another door admitted guests between the read and the write. Re-read so
		// the host is told the real remaining count rather than a stale one.
		fresh, _, ferr := s.evaluateScan(ctx, req.ScanVerifyRequest)
		if ferr != nil {
			return nil, ferr
		}
		if fresh.Verdict == ScanValid {
			fresh.Verdict = ScanTooMany
			fresh.Message = fmt.Sprintf("Only %d guests are left to check in — try again.", fresh.Remaining)
		}
		return fresh, nil
	}

	res.CheckedInCount += req.Count
	res.Remaining = target.Quantity - res.CheckedInCount
	res.JustCheckedIn = req.Count
	res.Verdict = ScanValid
	if res.Remaining == 0 {
		res.Message = fmt.Sprintf("Checked in %d — all %d guests are now in.", req.Count, target.Quantity)
	} else {
		res.Message = fmt.Sprintf("Checked in %d — %d still to come.", req.Count, res.Remaining)
	}
	return res, nil
}

func (s *bookingService) SendTicketNotification(ctx context.Context, bookingID uuid.UUID, fileName string, pdfBytes []byte, auto bool) error {
	booking, err := s.bookingRepo.GetByID(ctx, bookingID)
	if err != nil {
		return fmt.Errorf("failed to fetch booking: %w", err)
	}
	if booking == nil {
		return fmt.Errorf("booking not found")
	}
	if booking.Status == models.BookingStatusPending {
		return errors.New("this booking isn't confirmed yet")
	}

	user, err := s.userRepo.GetByID(ctx, booking.UserID)
	if err != nil {
		return fmt.Errorf("failed to fetch user: %w", err)
	}
	if user == nil {
		return fmt.Errorf("user not found")
	}

	event, err := s.eventRepo.GetByID(ctx, booking.EventID)
	if err != nil {
		return fmt.Errorf("failed to fetch event: %w", err)
	}
	if event == nil {
		return fmt.Errorf("event not found")
	}

	send := func(ctx context.Context) error {
		return s.notificationService.SendBookingConfirmationWhatsappWithPDF(ctx, booking, user, event, fileName, pdfBytes)
	}
	if !auto {
		return send(ctx)
	}
	return sendTicketOnce(ctx, s.bookingRepo, bookingID, send)
}

// SendMissedTickets sends the WhatsApp tickets that never went out: the guest
// closed the page before it could send one, or WhatsApp refused the first copy.
// It returns how many were handed over.
func (s *bookingService) SendMissedTickets(ctx context.Context) (int, error) {
	if s.notificationService == nil || s.notificationService.GetKapsoClient() == nil {
		return 0, nil // the plain-text path can't carry a PDF
	}
	missed, err := s.bookingRepo.ListMissedWhatsappTickets(ctx, 50)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, b := range missed {
		if ctx.Err() != nil {
			return sent, ctx.Err()
		}
		if err := s.sendMissedTicket(ctx, b); err != nil {
			log.Printf("[BOOKING] WhatsApp ticket for %s: %v", b.ID, err)
			continue
		}
		sent++
	}
	return sent, nil
}

func (s *bookingService) sendMissedTicket(ctx context.Context, b *models.Booking) error {
	evt, err := s.eventRepo.GetByID(ctx, b.EventID)
	if err != nil {
		return err
	}
	user, err := s.userRepo.GetByID(ctx, b.UserID)
	if err != nil {
		return err
	}
	if evt == nil || user == nil {
		return errors.New("event or guest not found")
	}
	pdf, err := renderTicketPDF(b, evt, user.Name)
	if err != nil {
		return err
	}
	return s.SendTicketNotification(ctx, b.ID, ticketFileName(b.ID), pdf, true)
}

type whatsappClaimer interface {
	ClaimWhatsappNotification(ctx context.Context, id uuid.UUID) (bool, error)
	ReleaseWhatsappNotification(ctx context.Context, id uuid.UUID) error
}

// sendTicketOnce runs send only if no ticket has gone out for this booking. The
// confirmation page asks on every open, so the server has to be the one to refuse.
func sendTicketOnce(ctx context.Context, repo whatsappClaimer, id uuid.UUID, send func(context.Context) error) error {
	// A closed or reloaded page must not abort a send halfway.
	ctx = context.WithoutCancel(ctx)
	claimed, err := repo.ClaimWhatsappNotification(ctx, id)
	if err != nil || !claimed {
		return err
	}
	if err := send(ctx); err != nil {
		if errors.Is(err, notification.ErrMaybeSent) {
			return err // keep the claim, so the guest never gets it twice
		}
		if rerr := repo.ReleaseWhatsappNotification(ctx, id); rerr != nil {
			log.Printf("[BOOKING] release WhatsApp claim for %s: %v", id, rerr)
		}
		return err
	}
	return nil
}
