package controller

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"myslotmate-backend/internal/repository"

	"github.com/go-chi/chi/v5"
	_ "github.com/lib/pq"
)

const goodEnquiry = `{"name":" Asha  Das ","email":"Asha@Example.com","phone":"98765 43210","city":"Guwahati"`

func TestHostEnquiryChecks(t *testing.T) {
	ok := hostEnquiryRequest{Name: "Asha\r\nBcc: x", Email: "Asha@Example.com", Phone: "098765 43210", City: "Guwahati"}
	e, problem := ok.enquiry()
	if problem != "" || e.Phone != "+919876543210" || e.Whatsapp != e.Phone || e.Email != "asha@example.com" {
		t.Fatalf("%+v %q", e, problem)
	}
	if strings.ContainsAny(e.Name, "\r\n") {
		t.Fatal("a name with line breaks would add email headers")
	}
	for why, change := range map[string]func(*hostEnquiryRequest){
		"no name":      func(q *hostEnquiryRequest) { q.Name = " " },
		"bad email":    func(q *hostEnquiryRequest) { q.Email = "asha@" },
		"named email":  func(q *hostEnquiryRequest) { q.Email = "Asha <a@b.in>" },
		"bad phone":    func(q *hostEnquiryRequest) { q.Phone = "12345" },
		"bad whatsapp": func(q *hostEnquiryRequest) { q.Whatsapp = "1234567890" },
		"no city":      func(q *hostEnquiryRequest) { q.City = "" },
		"long message": func(q *hostEnquiryRequest) { q.Message = strings.Repeat("a", 1001) },
	} {
		q := ok
		change(&q)
		if _, problem := q.enquiry(); problem == "" {
			t.Errorf("%s was accepted", why)
		}
	}
}

func TestHostEnquiryRoutes(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := sql.Open("postgres", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM host_enquiries WHERE email = 'asha@example.com'`)
		db.Close()
	})
	repo := repository.NewHostEnquiryRepository(db)
	c := NewHostEnquiryController(repo, nil, "", "secret", nil)
	r := chi.NewRouter()
	c.RegisterRoutes(r)
	send := func(method, path, body string) int {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec.Code
	}
	mine := func() []repository.HostEnquiry {
		list, err := repo.List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		out := []repository.HostEnquiry{}
		for _, e := range list {
			if e.Email == "asha@example.com" {
				out = append(out, e)
			}
		}
		return out
	}

	if code := send("POST", "/host-enquiries", goodEnquiry+`,"website":"spam.example"}`); code != http.StatusCreated || len(mine()) != 0 {
		t.Fatalf("a bot's enquiry was saved (%d)", code)
	}
	if code := send("POST", "/host-enquiries", goodEnquiry+`,"utm":{"utm_campaign":"jan-hosts"}}`); code != http.StatusCreated {
		t.Fatalf("send: %d", code)
	}
	got := mine()
	if len(got) != 1 || got[0].Name != "Asha Das" || got[0].UTM.Campaign != "jan-hosts" || got[0].ContactedAt != nil {
		t.Fatalf("%+v", got)
	}

	// Names and phone numbers: never without an admin login.
	if code := send("GET", "/admin/host-enquiries/", ""); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("list without login: %d", code)
	}
	if code := send("PATCH", "/admin/host-enquiries/"+got[0].ID.String(), `{"contacted":true}`); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("update without login: %d", code)
	}

	for _, contacted := range []bool{true, false} {
		if ok, err := repo.SetContacted(context.Background(), got[0].ID, contacted, "team"); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if e := mine()[0]; (e.ContactedAt != nil) != contacted || (e.ContactedBy != nil) != contacted {
			t.Fatalf("contacted=%v: %+v", contacted, e)
		}
	}

	codes := ""
	for range 6 {
		if send("POST", "/host-enquiries", goodEnquiry+`}`) == http.StatusTooManyRequests {
			codes += "x"
		}
	}
	if codes == "" {
		t.Fatal("no limit on repeated sends")
	}
}
