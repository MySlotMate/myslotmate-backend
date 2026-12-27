package service

import (
	"bytes"
	"fmt"
	"strings"

	"myslotmate-backend/internal/lib/timeutil"
	"myslotmate-backend/internal/models"

	"github.com/go-pdf/fpdf"
	"github.com/google/uuid"
	"github.com/skip2/go-qrcode"
)

// ticketFileName matches the web's, so tickets look the same in WhatsApp.
func ticketFileName(bookingID uuid.UUID) string {
	id := bookingID.String()
	return "slotmate-ticket-" + strings.ToUpper(id[len(id)-6:]) + ".pdf"
}

// renderTicketPDF draws a plain one-page ticket for when the guest's browser
// didn't send the designed one. The QR holds the same link the web's does, which
// the door scanner reads. Like the invoice it uses core fonts only, so letters
// outside cp1252 print as dots; the QR and booking ID always print.
func renderTicketPDF(b *models.Booking, evt *models.Event, guest string) ([]byte, error) {
	qr, err := qrcode.Encode(fmt.Sprintf("https://myslotmate.com/experience/%s/confirmation?booking=%s", evt.ID, b.ID), qrcode.Medium, 400)
	if err != nil {
		return nil, err
	}
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.SetTitle("Myslotmate ticket", true)
	pdf.SetMargins(18, 18, 18)
	pdf.AddPage()
	tr := pdf.UnicodeTranslatorFromDescriptor("")

	pdf.SetFillColor(22, 17, 58)
	pdf.Rect(0, 0, 210, 32, "F")
	pdf.SetTextColor(255, 255, 255)
	pdf.SetFont("Helvetica", "B", 20)
	pdf.SetXY(18, 9)
	pdf.CellFormat(174, 9, "Myslotmate", "", 2, "L", false, 0, "")
	pdf.SetFont("Helvetica", "", 10)
	pdf.CellFormat(174, 5, "Experience ticket", "", 1, "L", false, 0, "")

	pdf.SetTextColor(17, 24, 39)
	pdf.SetXY(18, 42)
	pdf.SetFont("Helvetica", "B", 18)
	pdf.MultiCell(174, 8, tr(evt.Title), "", "L", false)
	top := pdf.GetY() + 6

	venue := "To be announced"
	if evt.IsOnline {
		venue = "Online"
	} else if evt.Location != nil && strings.TrimSpace(*evt.Location) != "" {
		venue = *evt.Location
	}
	if strings.TrimSpace(guest) == "" {
		guest = "Guest"
	}
	when := b.OccurrenceDate
	if when.IsZero() {
		when = evt.Time
	}
	id := b.ID.String()
	pdf.SetY(top)
	for _, row := range [][2]string{
		{"When", timeutil.FormatIST(when, "Mon 2 Jan 2006, 3:04 PM")},
		{"Where", venue},
		{"Guest", guest},
		{"Tickets", fmt.Sprint(b.Quantity)},
		{"Booking ID", "XXXX" + strings.ToUpper(id[len(id)-6:])},
	} {
		pdf.SetTextColor(107, 114, 128)
		pdf.SetFont("Helvetica", "", 9)
		pdf.CellFormat(100, 5, row[0], "", 1, "L", false, 0, "")
		pdf.SetTextColor(17, 24, 39)
		pdf.SetFont("Helvetica", "B", 12)
		pdf.MultiCell(100, 6, tr(row[1]), "", "L", false)
		pdf.Ln(3)
	}
	bottom := max(pdf.GetY(), top+66)

	pdf.RegisterImageOptionsReader("qr", fpdf.ImageOptions{ImageType: "PNG"}, bytes.NewReader(qr))
	pdf.ImageOptions("qr", 132, top, 58, 58, false, fpdf.ImageOptions{ImageType: "PNG"}, 0, "")
	pdf.SetXY(132, top+59)
	pdf.SetFont("Helvetica", "", 9)
	pdf.SetTextColor(107, 114, 128)
	pdf.CellFormat(58, 5, "Show this QR at the entrance", "", 0, "C", false, 0, "")

	pdf.SetXY(18, bottom+8)
	pdf.CellFormat(174, 5, "Cancellation policy applies. Help: myslotmate.com/support", "", 1, "L", false, 0, "")

	var out bytes.Buffer
	if err := pdf.Output(&out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
