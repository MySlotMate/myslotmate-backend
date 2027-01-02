package controller

import (
	"io"
	"net/http"

	"myslotmate-backend/internal/service"

	"github.com/google/uuid"
)

const maxProofBytes = 5 << 20

// UploadProof takes the guest's payment screenshot (multipart field "file").
func (c *UPIController) UploadProof(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.pro.caller(w, r)
	if !ok {
		return
	}
	bookingID, ok := pathUUID(w, r, "bookingID")
	if !ok {
		return
	}
	// Before reading the file: only the guest who booked may store one.
	if err := c.upi.CanAddProof(r.Context(), userID, bookingID); err != nil {
		respondPro(w, err)
		return
	}
	if c.files == nil {
		RespondError(w, http.StatusServiceUnavailable, "uploads are not available")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxProofBytes+4096)
	f, _, err := r.FormFile("file")
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Attach an image of up to 5 MB.")
		return
	}
	defer f.Close()
	body, err := io.ReadAll(f)
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Attach an image of up to 5 MB.")
		return
	}
	// The type comes from the bytes, never the file name: the host opens this.
	kind := http.DetectContentType(body)
	if len(body) > maxProofBytes || (kind != "image/jpeg" && kind != "image/png" && kind != "image/webp") {
		RespondError(w, http.StatusBadRequest, "Attach a JPG, PNG or WEBP image of up to 5 MB.")
		return
	}
	// A new key each time: unguessable, and a refused call overwrites nothing.
	key := service.UPIProofFolder + bookingID.String() + "/" + uuid.NewString()
	if err := c.files.PutPrivateObject(r.Context(), key, kind, body); err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := c.upi.SetProof(r.Context(), userID, bookingID, key); err != nil {
		respondPro(w, err)
		return
	}
	RespondSuccess(w, http.StatusOK, nil)
}

// Proof streams the screenshot to the event owner.
func (c *UPIController) Proof(w http.ResponseWriter, r *http.Request) {
	userID, ok := c.pro.caller(w, r)
	if !ok {
		return
	}
	bookingID, ok := pathUUID(w, r, "bookingID")
	if !ok {
		return
	}
	key, err := c.upi.ProofKey(r.Context(), userID, bookingID)
	if err != nil {
		respondPro(w, err)
		return
	}
	if c.files == nil {
		RespondError(w, http.StatusServiceUnavailable, "uploads are not available")
		return
	}
	body, err := c.files.GetPrivateObject(r.Context(), key)
	if err != nil {
		RespondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", http.DetectContentType(body))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(body)
}
