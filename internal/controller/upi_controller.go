package controller

import (
	"net/http"

	"myslotmate-backend/internal/auth"
	"myslotmate-backend/internal/lib/storage"
	"myslotmate-backend/internal/service"

	"github.com/go-chi/chi/v5"
)

// UPIController serves the UPI account a host's guests can pay directly.
type UPIController struct {
	upi      *service.UPIService
	bookings service.BookingService
	pro      *ProController // finds the signed-in caller the same way
	// adminEmail is who may use the admin list besides admin logins.
	adminEmail string
	files      *storage.UploadService // nil when S3 is not set up
}

// WithFiles turns on payment screenshots.
func (c *UPIController) WithFiles(s *storage.UploadService) *UPIController {
	c.files = s
	return c
}

func NewUPIController(u *service.UPIService, b service.BookingService, p *ProController, adminEmail string) *UPIController {
	return &UPIController{upi: u, bookings: b, pro: p, adminEmail: adminEmail}
}

func (c *UPIController) RegisterRoutes(r chi.Router) {
	r.Route("/host/upi", func(r chi.Router) {
		r.Use(auth.RequireUser(c.pro.firebaseAuth, c.pro.jwtSecret))
		r.Get("/", c.Get)
		r.Put("/", c.Save)
		r.Post("/code", c.SendCode)
		r.Get("/payments", c.Payments)
		r.Get("/payments/{bookingID}/proof", c.Proof)
		r.Post("/payments/{bookingID}/received", c.answer(true))
		r.Post("/payments/{bookingID}/not-received", c.answer(false))
		r.Post("/payments/{bookingID}/refunded", c.Refunded)
		r.Post("/payments/{bookingID}/never-arrived", c.NeverArrived)
	})
	// Outside /bookings, which BookingController mounts.
	r.With(auth.RequireUser(c.pro.firebaseAuth, c.pro.jwtSecret)).Post("/upi-proofs/{bookingID}", c.UploadProof)
	r.Route("/admin/upi-payments", func(r chi.Router) {
		r.Use(auth.RequireAdmin(c.pro.firebaseAuth, c.adminEmail, c.pro.jwtSecret))
		r.Get("/", c.AdminList)
		r.Post("/{bookingID}/decision", c.AdminDecide)
	})
}

func (c *UPIController) Get(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.pro.caller(w, r)
	if !ok {
		return
	}
	st, err := c.upi.Status(r.Context(), userID)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, st)
}

func (c *UPIController) Save(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.pro.caller(w, r)
	if !ok {
		return
	}
	var body service.UPIUpdate
	if !decodeBody(w, r, &body) {
		return
	}
	st, err := c.upi.Save(r.Context(), userID, body)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, st)
}

func (c *UPIController) SendCode(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.pro.caller(w, r)
	if !ok {
		return
	}
	sessionID, err := c.upi.SendCode(r.Context(), userID)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, map[string]string{"session_id": sessionID})
}

// Payments lists the guest payments waiting for this host's answer.
func (c *UPIController) Payments(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.pro.caller(w, r)
	if !ok {
		return
	}
	list, err := c.bookings.ListHostUPIPayments(r.Context(), userID)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, list)
}

func (c *UPIController) answer(received bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, ok := c.pro.caller(w, r)
		if !ok {
			return
		}
		bookingID, ok := pathUUID(w, r, "bookingID")
		if !ok {
			return
		}
		b, err := c.bookings.AnswerUPIPayment(r.Context(), userID, bookingID, received)
		if err != nil {
			respondPro(w, err)
			return
		}
		RespondSuccess(w, http.StatusOK, b)
	}
}

// Refunded records the refund the host sent, by its transaction number.
func (c *UPIController) Refunded(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.pro.caller(w, r)
	if !ok {
		return
	}
	bookingID, ok := pathUUID(w, r, "bookingID")
	if !ok {
		return
	}
	var body struct {
		Reference string `json:"reference"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	b, err := c.bookings.RefundUPIPayment(r.Context(), userID, bookingID, body.Reference)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, b)
}

// NeverArrived is the host refusing a refund for money they didn't get.
func (c *UPIController) NeverArrived(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.pro.caller(w, r)
	if !ok {
		return
	}
	bookingID, ok := pathUUID(w, r, "bookingID")
	if !ok {
		return
	}
	b, err := c.bookings.DisputeUPIRefund(r.Context(), userID, bookingID)
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, b)
}

func (c *UPIController) AdminList(w http.ResponseWriter, r *http.Request) {
	list, err := c.bookings.AdminListUPIPayments(r.Context())
	if err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, list)
}

func (c *UPIController) AdminDecide(w http.ResponseWriter, r *http.Request) {
	bookingID, ok := pathUUID(w, r, "bookingID")
	if !ok {
		return
	}
	var body struct {
		Outcome string `json:"outcome"`
		Note    string `json:"note"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if err := c.bookings.AdminDecideUPIRefund(r.Context(), adminName(r), bookingID, body.Outcome, body.Note); err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, nil)
}
