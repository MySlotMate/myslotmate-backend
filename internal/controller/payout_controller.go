package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	fbauth "firebase.google.com/go/v4/auth"

	"myslotmate-backend/internal/auth"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"
	"myslotmate-backend/internal/service"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type PayoutController struct {
	pro           *service.ProService // co-host invites need Pro; nil = no lock
	payoutService service.PayoutService
	userRepo      repository.UserRepository
	hostRepo      repository.HostRepository
	firebaseAuth  *fbauth.Client
	jwtSecret     string
}

func NewPayoutController(
	s service.PayoutService,
	ur repository.UserRepository,
	hr repository.HostRepository,
	fa *fbauth.Client,
	jwtSecret string,
) *PayoutController {
	return &PayoutController{
		payoutService: s,
		userRepo:      ur,
		hostRepo:      hr,
		firebaseAuth:  fa,
		jwtSecret:     jwtSecret,
	}
}

// WithPro locks co-host invites behind the host's Pro plan.
func (c *PayoutController) WithPro(p *service.ProService) *PayoutController {
	c.pro = p
	return c
}

func (c *PayoutController) RegisterRoutes(r chi.Router) {
	r.Route("/payouts", func(r chi.Router) {
		// All /payouts/* endpoints require an authenticated user. The host
		// identity is derived from the auth context (resolveHostID) — body
		// fields and URL params named host_id are IGNORED for ownership.
		// Closes bug C1 (unauthenticated payout drain).
		r.Use(auth.RequireUser(c.firebaseAuth, c.jwtSecret))

		// Payout Methods
		r.Post("/methods", c.AddPayoutMethod)
		r.Get("/methods/{hostID}", c.ListPayoutMethods)
		r.Put("/methods/{methodID}/primary", c.SetPrimaryMethod)
		r.Delete("/methods/{methodID}", c.DeletePayoutMethod)

		// Withdrawals
		r.Post("/withdraw", c.RequestWithdrawal)

		// Earnings
		r.Get("/earnings/{hostID}", c.GetEarningsSummary)

		// Sales — list of bookings on the host's events (buyer + event + amount)
		r.Get("/sales", c.GetHostSales)

		// Payout History
		r.Get("/history/{hostID}", c.GetPayoutHistory)

		// Tax profile (PAN/GSTIN) and statements — the caller's own only.
		r.Get("/tax-profile", c.GetTaxProfile)
		r.Put("/tax-profile", c.SaveTaxProfile)
		r.Get("/tax-statements", c.GetTaxStatements)
		r.Get("/event-earnings", c.GetEventEarnings)
	})

	// Co-hosting — sharing ONE event's earnings with another host.
	r.Route("/cohosts", func(r chi.Router) {
		r.Use(auth.RequireUser(c.firebaseAuth, c.jwtSecret))

		// Owner side
		r.Post("/invite", c.InviteCoHost)
		r.Get("/event/{eventID}", c.ListEventCoHosts)
		r.Patch("/{cohostID}/withdraw-permission", c.SetCoHostCanWithdraw)
		r.Delete("/{cohostID}", c.RevokeCoHost)
		r.Post("/{cohostID}/resend", c.ResendCoHostInvite)

		// Co-host side
		r.Get("/shared", c.ListSharedEvents)
		r.Get("/summary", c.GetCoHostSummary)
		r.Post("/{cohostID}/respond", c.RespondToCoHostInvite)
		r.Post("/{cohostID}/withdraw", c.RequestCoHostWithdrawal)
	})
}

// resolveHostID derives the caller's host UUID from the auth context. Returns
// an error if the caller is not authenticated or is not registered as a host.
// This is the SINGLE source of truth for "which host is acting" on /payouts/*.
// Body fields and URL params named host_id MUST be ignored — closes C1 / H5.
func (c *PayoutController) resolveHost(ctx context.Context) (*models.Host, error) {
	uid, ok := ctx.Value(auth.ContextKeyUID).(string)
	if !ok || uid == "" {
		return nil, errors.New("unauthenticated")
	}
	user, err := c.userRepo.GetByAuthUID(ctx, uid)
	if err != nil {
		return nil, fmt.Errorf("user lookup failed: %w", err)
	}
	if user == nil {
		return nil, errors.New("user not found")
	}
	host, err := c.hostRepo.GetByUserID(ctx, user.ID)
	if err != nil {
		return nil, fmt.Errorf("host lookup failed: %w", err)
	}
	if host == nil {
		return nil, errors.New("caller is not a host")
	}
	return host, nil
}

func (c *PayoutController) resolveHostID(ctx context.Context) (uuid.UUID, error) {
	host, err := c.resolveHost(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	return host.ID, nil
}

// resolveApprovedHostID is resolveHostID for the routes that move money out
// (payout methods, withdrawals). A hosts row exists for free hosts and draft
// applicants too; only an approved host may be paid. Reads stay open so the
// free host's dashboard can still load. Matches Node's payout.service hostContext.
func (c *PayoutController) resolveApprovedHostID(ctx context.Context) (uuid.UUID, error) {
	host, err := c.resolveHost(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	if host.ApplicationStatus != models.HostApplicationApproved {
		return uuid.Nil, errors.New("earnings and payouts open once your host application is approved")
	}
	return host.ID, nil
}

// ── Payout Methods ──────────────────────────────────────────────────────────

type AddPayoutMethodReq struct {
	HostID          uuid.UUID               `json:"host_id"`
	Type            models.PayoutMethodType `json:"type"`
	BankName        *string                 `json:"bank_name,omitempty"`
	AccountType     *string                 `json:"account_type,omitempty"`
	AccountNumber   *string                 `json:"account_number,omitempty"`
	IFSC            *string                 `json:"ifsc,omitempty"`
	BeneficiaryName *string                 `json:"beneficiary_name,omitempty"`
	UPIID           *string                 `json:"upi_id,omitempty"`
}

func (c *PayoutController) AddPayoutMethod(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveApprovedHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	var req AddPayoutMethodReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	svcReq := service.AddPayoutMethodRequest{
		Type:            req.Type,
		BankName:        req.BankName,
		AccountType:     req.AccountType,
		AccountNumber:   req.AccountNumber,
		IFSC:            req.IFSC,
		BeneficiaryName: req.BeneficiaryName,
		UPIID:           req.UPIID,
	}

	pm, err := c.payoutService.AddPayoutMethod(r.Context(), hostID, svcReq)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	RespondSuccess(w, http.StatusCreated, pm)
}

func (c *PayoutController) ListPayoutMethods(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}

	methods, err := c.payoutService.ListPayoutMethods(r.Context(), hostID)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	RespondSuccess(w, http.StatusOK, methods)
}

func (c *PayoutController) SetPrimaryMethod(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveApprovedHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	methodID, err := uuid.Parse(chi.URLParam(r, "methodID"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid method ID")
		return
	}

	if err := c.payoutService.SetPrimaryMethod(r.Context(), hostID, methodID); err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	RespondSuccess(w, http.StatusOK, map[string]string{"message": "primary method updated"})
}

func (c *PayoutController) DeletePayoutMethod(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveApprovedHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	methodID, err := uuid.Parse(chi.URLParam(r, "methodID"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid method ID")
		return
	}

	if err := c.payoutService.DeletePayoutMethod(r.Context(), hostID, methodID); err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	RespondSuccess(w, http.StatusOK, map[string]string{"message": "payout method deleted"})
}

// ── Withdrawal ──────────────────────────────────────────────────────────────

type WithdrawalReq struct {
	HostID         uuid.UUID  `json:"host_id"`
	AmountCents    int64      `json:"amount_cents"`
	PayoutMethodID *uuid.UUID `json:"payout_method_id,omitempty"`
	IdempotencyKey string     `json:"idempotency_key"`
}

func (c *PayoutController) RequestWithdrawal(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveApprovedHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	var req WithdrawalReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	// req.HostID is intentionally ignored — closes C1 (anyone-can-withdraw-as-any-host).

	svcReq := service.WithdrawalRequest{
		AmountCents:    req.AmountCents,
		PayoutMethodID: req.PayoutMethodID,
		IdempotencyKey: req.IdempotencyKey,
	}

	payment, err := c.payoutService.RequestWithdrawal(r.Context(), hostID, svcReq)
	if err != nil {
		RespondError(w, withdrawalErrorStatus(err), err.Error())
		return
	}

	RespondSuccess(w, http.StatusCreated, payment)
}

// ── Earnings ────────────────────────────────────────────────────────────────

func (c *PayoutController) GetEarningsSummary(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}

	summary, err := c.payoutService.GetEarningsSummary(r.Context(), hostID)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	RespondSuccess(w, http.StatusOK, summary)
}

// ── Sales (incoming bookings on host's events) ──────────────────────────────

func (c *PayoutController) GetHostSales(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	limit := 50
	offset := 0
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}
	// Optional `from_date` (RFC 3339) — default range for the UI is last 90d.
	var fromDate *time.Time
	if s := r.URL.Query().Get("from_date"); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			fromDate = &t
		}
	}
	sales, err := c.payoutService.GetHostSales(r.Context(), hostID, limit, offset, fromDate)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, sales)
}

// ── Payout History ──────────────────────────────────────────────────────────

func (c *PayoutController) GetPayoutHistory(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}

	limit := 20
	offset := 0
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	payments, err := c.payoutService.GetPayoutHistory(r.Context(), hostID, limit, offset)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	RespondSuccess(w, http.StatusOK, payments)
}

// ── Co-hosting ──────────────────────────────────────────────────────────────

type InviteCoHostReq struct {
	EventID uuid.UUID `json:"event_id"`
	Email   string    `json:"email"`
	// CanWithdraw grants earnings access up front, so the owner does not have to
	// come back and flip the toggle after the invite is accepted.
	CanWithdraw bool `json:"can_withdraw"`
}

func (c *PayoutController) InviteCoHost(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	if !allowPro(w, r, c.pro, hostID, service.ProCoHosting) {
		return
	}
	var req InviteCoHostReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		RespondError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	ch, err := c.payoutService.InviteCoHost(r.Context(), hostID, req.EventID, req.Email, req.CanWithdraw)
	if err != nil {
		RespondError(w, http.StatusBadRequest, err.Error())
		return
	}
	RespondSuccess(w, http.StatusCreated, ch)
}

func (c *PayoutController) ListEventCoHosts(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	eventID, err := uuid.Parse(chi.URLParam(r, "eventID"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "invalid event id")
		return
	}
	rows, err := c.payoutService.ListEventCoHosts(r.Context(), hostID, eventID)
	if err != nil {
		RespondError(w, http.StatusBadRequest, err.Error())
		return
	}
	if rows == nil {
		rows = []*repository.CoHostRow{}
	}
	RespondSuccess(w, http.StatusOK, rows)
}

type SetCoHostCanWithdrawReq struct {
	CanWithdraw bool `json:"can_withdraw"`
}

func (c *PayoutController) SetCoHostCanWithdraw(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	cohostID, err := uuid.Parse(chi.URLParam(r, "cohostID"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "invalid co-host id")
		return
	}
	var req SetCoHostCanWithdrawReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		RespondError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := c.payoutService.SetCoHostCanWithdraw(r.Context(), hostID, cohostID, req.CanWithdraw); err != nil {
		RespondError(w, http.StatusBadRequest, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, map[string]bool{"can_withdraw": req.CanWithdraw})
}

func (c *PayoutController) RevokeCoHost(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	cohostID, err := uuid.Parse(chi.URLParam(r, "cohostID"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "invalid co-host id")
		return
	}
	if err := c.payoutService.RevokeCoHost(r.Context(), hostID, cohostID); err != nil {
		RespondError(w, http.StatusBadRequest, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, map[string]string{"status": "revoked"})
}

func (c *PayoutController) ResendCoHostInvite(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	cohostID, err := uuid.Parse(chi.URLParam(r, "cohostID"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "invalid co-host id")
		return
	}
	if err := c.payoutService.ResendCoHostInvite(r.Context(), hostID, cohostID); err != nil {
		RespondError(w, http.StatusBadRequest, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, map[string]string{"status": "sent"})
}

func (c *PayoutController) GetCoHostSummary(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	summary, err := c.payoutService.CoHostSummary(r.Context(), hostID)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, summary)
}

func (c *PayoutController) ListSharedEvents(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	rows, err := c.payoutService.ListSharedEvents(r.Context(), hostID)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rows == nil {
		rows = []*repository.SharedEventRow{}
	}
	RespondSuccess(w, http.StatusOK, rows)
}

type RespondCoHostReq struct {
	Accept bool `json:"accept"`
}

func (c *PayoutController) RespondToCoHostInvite(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	cohostID, err := uuid.Parse(chi.URLParam(r, "cohostID"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "invalid co-host id")
		return
	}
	var req RespondCoHostReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		RespondError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := c.payoutService.RespondToCoHostInvite(r.Context(), hostID, cohostID, req.Accept); err != nil {
		RespondError(w, http.StatusBadRequest, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, map[string]bool{"accepted": req.Accept})
}

type CoHostWithdrawReq struct {
	AmountCents    int64      `json:"amount_cents"` // 0 = whole available pool
	PayoutMethodID *uuid.UUID `json:"payout_method_id,omitempty"`
	IdempotencyKey string     `json:"idempotency_key,omitempty"`
}

func (c *PayoutController) RequestCoHostWithdrawal(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveApprovedHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	cohostID, err := uuid.Parse(chi.URLParam(r, "cohostID"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "invalid co-host id")
		return
	}
	var req CoHostWithdrawReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		RespondError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	payment, err := c.payoutService.RequestCoHostWithdrawal(r.Context(), hostID, cohostID, service.WithdrawalRequest{
		AmountCents:    req.AmountCents,
		PayoutMethodID: req.PayoutMethodID,
		IdempotencyKey: req.IdempotencyKey,
	})
	if err != nil {
		RespondError(w, withdrawalErrorStatus(err), err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, payment)
}

// withdrawalErrorStatus: a missing tax profile is 409 with the bare
// "tax_profile_required" message, which web and mobile match on to open the
// PAN form; every other withdrawal refusal stays 400.
func withdrawalErrorStatus(err error) int {
	if errors.Is(err, service.ErrTaxProfileRequired) {
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

// ── Tax profile ─────────────────────────────────────────────────────────────

// GetTaxProfile returns the caller's tax profile with the PAN masked, or
// null data when none is saved yet.
func (c *PayoutController) GetTaxProfile(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	view, err := c.payoutService.GetTaxProfile(r.Context(), hostID)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, view)
}

func (c *PayoutController) SaveTaxProfile(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	var in service.TaxProfileInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	view, err := c.payoutService.SaveTaxProfile(r.Context(), hostID, in)
	if err != nil {
		RespondError(w, http.StatusBadRequest, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, view)
}

// GetTaxStatements: ?fy=2026 (default: the current financial year).
func (c *PayoutController) GetTaxStatements(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	fy := service.FinancialYearStart(time.Now()).Year()
	if v := r.URL.Query().Get("fy"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 2020 || n > 2100 {
			RespondError(w, http.StatusBadRequest, "fy must be a year like 2026")
			return
		}
		fy = n
	}
	st, err := c.payoutService.GetTaxStatements(r.Context(), hostID, fy)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, st)
}

// GetEventEarnings: per-event gross, deductions and net for the caller.
func (c *PayoutController) GetEventEarnings(w http.ResponseWriter, r *http.Request) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return
	}
	rows, err := c.payoutService.GetEventEarnings(r.Context(), hostID)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, rows)
}

// ── /hosts/{hostID}/tax-profile (the web frontend's contract) ───────────────
//
// Same data as /payouts/tax-profile, at the path and in the shape the web
// TaxDetails component calls (frontend docs/backend-spec-boost-and-payouts.md):
// always an object, nulls until a PAN is saved. The caller may only read or
// write their own host.

type hostTaxProfileResponse struct {
	EntityType   string     `json:"entity_type"`
	PANMasked    *string    `json:"pan_masked"`
	PANName      *string    `json:"pan_name"`
	GSTIN        *string    `json:"gstin"`
	GSTStateCode *string    `json:"gst_state_code"`
	UpdatedAt    *time.Time `json:"updated_at"`
}

func hostTaxProfileDTO(v *service.TaxProfileView) hostTaxProfileResponse {
	if v == nil {
		return hostTaxProfileResponse{EntityType: models.EntityIndividual}
	}
	out := hostTaxProfileResponse{EntityType: v.EntityType, PANMasked: &v.PANMasked, PANName: &v.PANName, GSTIN: v.GSTIN, UpdatedAt: &v.UpdatedAt}
	if v.GSTIN != nil && len(*v.GSTIN) >= 2 {
		state := (*v.GSTIN)[:2]
		out.GSTStateCode = &state
	}
	return out
}

// RegisterHostRoutes is called inside the /hosts route.
func (c *PayoutController) RegisterHostRoutes(r chi.Router) {
	r.With(auth.RequireUser(c.firebaseAuth, c.jwtSecret)).Get("/{hostID}/tax-profile", c.GetHostTaxProfile)
	r.With(auth.RequireUser(c.firebaseAuth, c.jwtSecret)).Put("/{hostID}/tax-profile", c.PutHostTaxProfile)
}

// ownHostFromPath returns the caller's host id when it matches {hostID}.
func (c *PayoutController) ownHostFromPath(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	hostID, err := c.resolveHostID(r.Context())
	if err != nil {
		RespondError(w, http.StatusForbidden, err.Error())
		return uuid.Nil, false
	}
	if chi.URLParam(r, "hostID") != hostID.String() {
		RespondError(w, http.StatusForbidden, "you can only manage your own tax profile")
		return uuid.Nil, false
	}
	return hostID, true
}

func (c *PayoutController) GetHostTaxProfile(w http.ResponseWriter, r *http.Request) {
	hostID, ok := c.ownHostFromPath(w, r)
	if !ok {
		return
	}
	view, err := c.payoutService.GetTaxProfile(r.Context(), hostID)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, hostTaxProfileDTO(view))
}

func (c *PayoutController) PutHostTaxProfile(w http.ResponseWriter, r *http.Request) {
	hostID, ok := c.ownHostFromPath(w, r)
	if !ok {
		return
	}
	var in service.TaxProfileInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	view, err := c.payoutService.SaveTaxProfile(r.Context(), hostID, in)
	if err != nil {
		RespondError(w, http.StatusBadRequest, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, hostTaxProfileDTO(view))
}
