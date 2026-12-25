package controller

import (
	"errors"
	"net/http"

	"myslotmate-backend/internal/auth"
	"myslotmate-backend/internal/repository"
	"myslotmate-backend/internal/service"

	fbauth "firebase.google.com/go/v4/auth"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// ProController serves a host's Pro plan: what they have, and buying it.
type ProController struct {
	pro          *service.ProService
	userRepo     repository.UserRepository
	firebaseAuth *fbauth.Client
	jwtSecret    string
}

func NewProController(p *service.ProService, ur repository.UserRepository, fa *fbauth.Client, jwtSecret string) *ProController {
	return &ProController{pro: p, userRepo: ur, firebaseAuth: fa, jwtSecret: jwtSecret}
}

func (c *ProController) RegisterRoutes(r chi.Router) {
	r.Route("/host/pro", func(r chi.Router) {
		r.Use(auth.RequireUser(c.firebaseAuth, c.jwtSecret))
		r.Get("/", c.Status)
		r.Post("/checkout", c.Checkout)
		r.Post("/payments/{paymentID}/verify", c.Verify)
		r.Post("/autopay", c.StartAutopay)
		r.Post("/autopay/{autopayID}/verify", c.VerifyAutopay)
		r.Post("/autopay/cancel", c.CancelAutopay)
	})
}

func (c *ProController) caller(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	uid, _ := r.Context().Value(auth.ContextKeyUID).(string)
	if uid != "" {
		if u, err := c.userRepo.GetByAuthUID(r.Context(), uid); err == nil && u != nil {
			return u.ID, true
		}
	}
	RespondError(w, http.StatusUnauthorized, "unauthorized")
	return uuid.Nil, false
}

// respondPro writes a ProError as {error: code, message}, else a 500.
func respondPro(w http.ResponseWriter, err error) {
	var pe *service.ProError
	if errors.As(err, &pe) {
		RespondJSON(w, pe.Status, APIResponse{Success: false, Error: pe.Code, Message: pe.Message})
		return
	}
	RespondError(w, http.StatusInternalServerError, err.Error())
}

// allowPro reports whether the host may use a Pro feature, answering the
// request when not. Admins act for hosts, so they are never locked out. A nil
// service (tests, other entry points) locks nothing.
func allowPro(w http.ResponseWriter, r *http.Request, p *service.ProService, hostID uuid.UUID, f service.ProFeature) bool {
	if p == nil || auth.IsAdminCaller(r) {
		return true
	}
	if err := p.Require(r.Context(), hostID, f); err != nil {
		respondPro(w, err)
		return false
	}
	return true
}

func (c *ProController) Status(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.caller(w, r)
	if !ok {
		return
	}
	st, err := c.pro.Status(r.Context(), userID)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, st)
}

func (c *ProController) Checkout(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.caller(w, r)
	if !ok {
		return
	}
	var body struct {
		Plan string `json:"plan"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	order, err := c.pro.Checkout(r.Context(), userID, body.Plan)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusCreated, order)
}

func (c *ProController) Verify(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.caller(w, r)
	if !ok {
		return
	}
	paymentID, ok := pathUUID(w, r, "paymentID")
	if !ok {
		return
	}
	var body service.VerifyRequest
	if !decodeBody(w, r, &body) {
		return
	}
	st, err := c.pro.Verify(r.Context(), userID, paymentID, body)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, st)
}

// StartAutopay prepares automatic renewal for the host to approve.
func (c *ProController) StartAutopay(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.caller(w, r)
	if !ok {
		return
	}
	var body struct {
		Plan string `json:"plan"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	order, err := c.pro.StartAutopay(r.Context(), userID, body.Plan)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusCreated, order)
}

func (c *ProController) VerifyAutopay(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.caller(w, r)
	if !ok {
		return
	}
	id, ok := pathUUID(w, r, "autopayID")
	if !ok {
		return
	}
	var body service.VerifyRequest
	if !decodeBody(w, r, &body) {
		return
	}
	st, err := c.pro.VerifyAutopay(r.Context(), userID, id, body)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, st)
}

// CancelAutopay turns automatic renewal off; Pro stays until its end date.
func (c *ProController) CancelAutopay(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.caller(w, r)
	if !ok {
		return
	}
	st, err := c.pro.CancelAutopay(r.Context(), userID)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, st)
}
