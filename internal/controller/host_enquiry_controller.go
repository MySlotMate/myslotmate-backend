package controller

import (
	"context"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"myslotmate-backend/internal/auth"
	"myslotmate-backend/internal/lib/bookingimport"
	"myslotmate-backend/internal/lib/ratelimit"
	"myslotmate-backend/internal/repository"

	fbauth "firebase.google.com/go/v4/auth"
	"github.com/go-chi/chi/v5"
)

// HostEnquiryController takes questions from the ads page (/for-hosts) and
// lists them for our team in Admin.
type HostEnquiryController struct {
	repo         *repository.HostEnquiryRepository
	firebaseAuth *fbauth.Client
	adminEmail   string
	jwtSecret    string
	limit        *ratelimit.KeyedLimiter
	// sendEmail tells the team about a new enquiry; nil = no email set up.
	sendEmail func(ctx context.Context, to, subject, htmlBody string) error
}

func NewHostEnquiryController(repo *repository.HostEnquiryRepository, fa *fbauth.Client, adminEmail, jwtSecret string,
	sendEmail func(ctx context.Context, to, subject, htmlBody string) error) *HostEnquiryController {
	return &HostEnquiryController{repo: repo, firebaseAuth: fa, adminEmail: adminEmail, jwtSecret: jwtSecret,
		limit: ratelimit.NewKeyedLimiter(1, 5), sendEmail: sendEmail}
}

func (c *HostEnquiryController) RegisterRoutes(r chi.Router) {
	r.Post("/host-enquiries", c.Create)
	// Full admins and the marketing login, who runs the ads.
	r.Route("/admin/host-enquiries", func(r chi.Router) {
		r.Use(auth.OrStaff(c.jwtSecret, auth.RequireAdmin(c.firebaseAuth, c.adminEmail, c.jwtSecret)))
		r.Get("/", c.List)
		r.Patch("/{enquiryID}", c.Update)
	})
}

type hostEnquiryRequest struct {
	Name     string         `json:"name"`
	Email    string         `json:"email"`
	Phone    string         `json:"phone"`
	Whatsapp string         `json:"whatsapp"` // empty = same as phone
	City     string         `json:"city"`
	Message  string         `json:"message"`
	UTM      repository.UTM `json:"utm"`
	// Website is hidden on the form, so only bots fill it in.
	Website string `json:"website"`
}

// enquiry checks the form and returns what to save, or what to tell the sender.
func (q hostEnquiryRequest) enquiry() (*repository.HostEnquiry, string) {
	oneLine := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	e := &repository.HostEnquiry{
		Name: oneLine(q.Name), Email: strings.ToLower(strings.TrimSpace(q.Email)),
		City: oneLine(q.City), Message: strings.TrimSpace(q.Message), UTM: q.UTM,
	}
	e.UTM.Clean()
	if e.Name == "" || utf8.RuneCountInString(e.Name) > 100 {
		return nil, "Enter your name."
	}
	if a, err := mail.ParseAddress(e.Email); err != nil || a.Address != e.Email || len(e.Email) > 254 {
		return nil, "Enter a valid email address."
	}
	var err error
	if e.Phone, err = bookingimport.NormalizePhone(q.Phone); err != nil {
		return nil, "Enter a valid 10-digit phone number."
	}
	e.Whatsapp = e.Phone
	if strings.TrimSpace(q.Whatsapp) != "" {
		if e.Whatsapp, err = bookingimport.NormalizePhone(q.Whatsapp); err != nil {
			return nil, "Enter a valid 10-digit WhatsApp number."
		}
	}
	if e.City == "" || utf8.RuneCountInString(e.City) > 100 {
		return nil, "Enter your city."
	}
	if utf8.RuneCountInString(e.Message) > 1000 {
		return nil, "Keep your question under 1,000 characters."
	}
	return e, ""
}

func (c *HostEnquiryController) Create(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	var req hostEnquiryRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Website != "" {
		RespondSuccess(w, http.StatusCreated, nil)
		return
	}
	e, problem := req.enquiry()
	if problem != "" {
		RespondError(w, http.StatusBadRequest, problem)
		return
	}
	if !c.limit.Allow(clientIP(r)) {
		RespondError(w, http.StatusTooManyRequests, "Too many tries. Wait a minute and send it again.")
		return
	}
	if err := c.repo.Create(r.Context(), e); err != nil {
		log.Printf("[Host enquiry] save: %v", err)
		RespondError(w, http.StatusInternalServerError, "We couldn't send this. Try again.")
		return
	}
	go c.tellTeam(*e)
	RespondSuccess(w, http.StatusCreated, nil)
}

func (c *HostEnquiryController) tellTeam(e repository.HostEnquiry) {
	if c.sendEmail == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	body := `<div style="font-family:Arial,sans-serif;font-size:15px;line-height:1.6;color:#1f2937">`
	for _, l := range [][2]string{{"Name", e.Name}, {"City", e.City}, {"Phone", e.Phone}, {"WhatsApp", e.Whatsapp},
		{"Email", e.Email}, {"Question", e.Message}, {"Ad campaign", e.UTM.Campaign}} {
		if l[1] != "" {
			body += "<p><strong>" + l[0] + ":</strong> " + html.EscapeString(l[1]) + "</p>"
		}
	}
	body += "<p>Mark it as contacted in Admin › Host enquiries.</p></div>"
	for _, to := range strings.Split(c.adminEmail, ",") {
		if to = strings.TrimSpace(to); to == "" {
			continue
		}
		if err := c.sendEmail(ctx, to, fmt.Sprintf("New host enquiry from %s, %s", e.Name, e.City), body); err != nil {
			log.Printf("[Host enquiry] email: %v", err)
		}
	}
}

func (c *HostEnquiryController) List(w http.ResponseWriter, r *http.Request) {
	list, err := c.repo.List(r.Context())
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	RespondSuccess(w, http.StatusOK, list)
}

// Update marks an enquiry as contacted, or not.
func (c *HostEnquiryController) Update(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "enquiryID")
	if !ok {
		return
	}
	var req struct {
		Contacted bool `json:"contacted"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	by, _ := r.Context().Value(auth.ContextKeyEmail).(string)
	found, err := c.repo.SetContacted(r.Context(), id, req.Contacted, by)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found {
		RespondError(w, http.StatusNotFound, "Enquiry not found")
		return
	}
	RespondSuccess(w, http.StatusOK, nil)
}
