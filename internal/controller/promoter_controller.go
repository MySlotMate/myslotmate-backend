package controller

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"myslotmate-backend/internal/auth"
	"myslotmate-backend/internal/lib/ratelimit"
	"myslotmate-backend/internal/repository"
	"myslotmate-backend/internal/service"

	fbauth "firebase.google.com/go/v4/auth"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// PromoterController serves promoter links (Phase 1): the public /r/CODE
// resolve, the host's Promoters page, the promoter's "My promoter links" and
// the admin's read-only report. Every route 404s while PROMOTERS_ENABLED is off.
type PromoterController struct {
	promoters    *service.PromoterService
	userRepo     repository.UserRepository
	hostRepo     repository.HostRepository
	firebaseAuth *fbauth.Client
	jwtSecret    string
	adminEmail   string
	resolveLimit *ratelimit.KeyedLimiter
}

func NewPromoterController(p *service.PromoterService, ur repository.UserRepository, hr repository.HostRepository,
	fa *fbauth.Client, jwtSecret, adminEmail string) *PromoterController {
	return &PromoterController{promoters: p, userRepo: ur, hostRepo: hr, firebaseAuth: fa,
		jwtSecret: jwtSecret, adminEmail: adminEmail, resolveLimit: ratelimit.NewKeyedLimiter(30, 30)}
}

func (c *PromoterController) on(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !c.promoters.Enabled(r.Context()) {
			RespondError(w, http.StatusNotFound, "not found")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (c *PromoterController) RegisterRoutes(r chi.Router) {
	r.With(c.on).Get("/promoters/resolve/{code}", c.Resolve)
	r.With(c.on, auth.RequireUser(c.firebaseAuth, c.jwtSecret)).Get("/me/promoter-links", c.MyLinks)
	r.With(c.on, auth.RequireAdmin(c.firebaseAuth, c.adminEmail, c.jwtSecret)).Get("/admin/promoters/report", c.AdminReport)
}

// RegisterHostRoutes adds /hosts/me/promoters/* to the hosts router.
// ponytail: owner host only. Co-hosts are per event with no "manager" role
// yet; add one when a co-host needs to run promoters.
func (c *PromoterController) RegisterHostRoutes(r chi.Router) {
	// Whether the signed-in host has Promoters, for the dashboard menu. Never 404s.
	r.With(auth.RequireUser(c.firebaseAuth, c.jwtSecret)).Get("/me/promoters-access", c.Access)
	r.Route("/me/promoters", func(r chi.Router) {
		r.Use(c.on, auth.RequireUser(c.firebaseAuth, c.jwtSecret))
		r.Get("/", c.List)
		r.Post("/", c.Create)
		r.Get("/report", c.Report)
		r.Patch("/{id}", c.Update)
		r.Post("/{id}/mark-paid", c.MarkPaid)
	})
}

func (c *PromoterController) respond(w http.ResponseWriter, err error) {
	var pe *service.PromoterError
	if errors.As(err, &pe) {
		RespondError(w, pe.Status, pe.Msg)
		return
	}
	RespondError(w, http.StatusInternalServerError, err.Error())
}

// caller is the signed-in user, and their host id (uuid.Nil if not a host).
func (c *PromoterController) caller(w http.ResponseWriter, r *http.Request, needHost bool) (userID, hostID uuid.UUID, ok bool) {
	uid, _ := r.Context().Value(auth.ContextKeyUID).(string)
	u, err := c.userRepo.GetByAuthUID(r.Context(), uid)
	if uid == "" || err != nil || u == nil {
		RespondError(w, http.StatusUnauthorized, "unauthorized")
		return uuid.Nil, uuid.Nil, false
	}
	if !needHost {
		return u.ID, uuid.Nil, true
	}
	h, err := c.hostRepo.GetByUserID(r.Context(), u.ID)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return uuid.Nil, uuid.Nil, false
	}
	if h == nil {
		RespondError(w, http.StatusForbidden, "you are not a host")
		return uuid.Nil, uuid.Nil, false
	}
	if !c.promoters.HostEnabled(r.Context(), h.ID) {
		RespondError(w, http.StatusForbidden, "Promoters isn't open for your account yet.")
		return uuid.Nil, uuid.Nil, false
	}
	return u.ID, h.ID, true
}

// Access tells the dashboard whether to show Promoters to this host.
func (c *PromoterController) Access(w http.ResponseWriter, r *http.Request) {
	uid, _ := r.Context().Value(auth.ContextKeyUID).(string)
	u, err := c.userRepo.GetByAuthUID(r.Context(), uid)
	enabled := false
	if err == nil && u != nil {
		if h, herr := c.hostRepo.GetByUserID(r.Context(), u.ID); herr == nil && h != nil {
			enabled = c.promoters.HostEnabled(r.Context(), h.ID)
		}
	}
	RespondSuccess(w, http.StatusOK, map[string]bool{"enabled": enabled})
}

// period reads ?from&to as RFC3339 or YYYY-MM-DD (IST); to is exclusive.
func period(r *http.Request) (from, to *time.Time, err error) {
	parse := func(s string) (*time.Time, error) {
		if s == "" {
			return nil, nil
		}
		if t, e := time.Parse(time.RFC3339, s); e == nil {
			return &t, nil
		}
		t, e := time.ParseInLocation("2006-01-02", s, istZone)
		if e != nil {
			return nil, errors.New("from/to must be YYYY-MM-DD or RFC3339")
		}
		return &t, nil
	}
	if from, err = parse(r.URL.Query().Get("from")); err != nil {
		return
	}
	to, err = parse(r.URL.Query().Get("to"))
	return
}

var istZone = time.FixedZone("IST", 5*3600+1800)

func optUUID(s string) (*uuid.UUID, error) {
	if s == "" {
		return nil, nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func (c *PromoterController) Resolve(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !c.resolveLimit.Allow(ip) {
		RespondError(w, http.StatusTooManyRequests, "Too many requests. Please try again in a minute.")
		return
	}
	t, err := c.promoters.Resolve(r.Context(), chi.URLParam(r, "code"), ip)
	if err != nil {
		c.respond(w, err)
		return
	}
	if t == nil {
		RespondError(w, http.StatusNotFound, "unknown code")
		return
	}
	RespondSuccess(w, http.StatusOK, t)
}

func (c *PromoterController) List(w http.ResponseWriter, r *http.Request) {
	_, hostID, ok := c.caller(w, r, true)
	if !ok {
		return
	}
	out, err := c.promoters.Summaries(r.Context(), service.PromoterFilter{HostID: &hostID})
	if err != nil {
		c.respond(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, out)
}

func (c *PromoterController) Create(w http.ResponseWriter, r *http.Request) {
	_, hostID, ok := c.caller(w, r, true)
	if !ok {
		return
	}
	var in service.PromoterInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	id, err := c.promoters.Create(r.Context(), hostID, in)
	if err != nil {
		c.respond(w, err)
		return
	}
	out, err := c.promoters.Summaries(r.Context(), service.PromoterFilter{HostID: &hostID, PromoterID: &id})
	if err != nil || len(out) == 0 {
		RespondSuccess(w, http.StatusCreated, map[string]uuid.UUID{"id": id})
		return
	}
	RespondSuccess(w, http.StatusCreated, out[0])
}

func (c *PromoterController) Update(w http.ResponseWriter, r *http.Request) {
	_, hostID, ok := c.caller(w, r, true)
	if !ok {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid promoter id")
		return
	}
	var in service.PromoterInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	if err := c.promoters.Update(r.Context(), hostID, id, in); err != nil {
		c.respond(w, err)
		return
	}
	out, err := c.promoters.Summaries(r.Context(), service.PromoterFilter{HostID: &hostID, PromoterID: &id})
	if err != nil || len(out) == 0 {
		RespondSuccess(w, http.StatusOK, map[string]uuid.UUID{"id": id})
		return
	}
	RespondSuccess(w, http.StatusOK, out[0])
}

type promoterReport struct {
	Promoters []service.PromoterSummary `json:"promoters"`
	Bookings  []service.PromoterBooking `json:"bookings"`
}

func (c *PromoterController) report(w http.ResponseWriter, r *http.Request, f service.PromoterFilter) {
	var err error
	if f.From, f.To, err = period(r); err != nil {
		RespondError(w, http.StatusBadRequest, err.Error())
		return
	}
	var out promoterReport
	if out.Promoters, err = c.promoters.Summaries(r.Context(), f); err == nil {
		out.Bookings, err = c.promoters.Bookings(r.Context(), f)
	}
	if err != nil {
		c.respond(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, out)
}

// Report is the host's report; ?promoter_id narrows it to one promoter's page.
func (c *PromoterController) Report(w http.ResponseWriter, r *http.Request) {
	_, hostID, ok := c.caller(w, r, true)
	if !ok {
		return
	}
	pid, err := optUUID(r.URL.Query().Get("promoter_id"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid promoter_id")
		return
	}
	c.report(w, r, service.PromoterFilter{HostID: &hostID, PromoterID: pid})
}

func (c *PromoterController) AdminReport(w http.ResponseWriter, r *http.Request) {
	hid, err := optUUID(r.URL.Query().Get("host_id"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid host_id")
		return
	}
	c.report(w, r, service.PromoterFilter{HostID: hid})
}

func (c *PromoterController) MyLinks(w http.ResponseWriter, r *http.Request) {
	userID, _, ok := c.caller(w, r, false)
	if !ok {
		return
	}
	c.report(w, r, service.PromoterFilter{UserID: &userID})
}

func (c *PromoterController) MarkPaid(w http.ResponseWriter, r *http.Request) {
	userID, hostID, ok := c.caller(w, r, true)
	if !ok {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid promoter id")
		return
	}
	var body struct {
		BookingIDs []uuid.UUID `json:"booking_ids"`
		Note       string      `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	n, err := c.promoters.MarkPaid(r.Context(), hostID, id, userID, body.BookingIDs, body.Note)
	if err != nil {
		c.respond(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, map[string]int{"marked": n})
}
