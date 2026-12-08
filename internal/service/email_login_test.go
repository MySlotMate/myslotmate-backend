package service

import (
	"testing"
	"time"
)

func TestEmailOTPSession(t *testing.T) {
	now := time.Now()
	sid, err := sealEmailOTPSession("secret", "a@b.co", "123456", now.Add(emailOTPTTL))
	if err != nil {
		t.Fatal(err)
	}
	if !openEmailOTPSession("secret", sid, "a@b.co", "123456", now) {
		t.Fatal("right code rejected")
	}
	cases := map[string]bool{
		"wrong code":   openEmailOTPSession("secret", sid, "a@b.co", "654321", now),
		"other email":  openEmailOTPSession("secret", sid, "x@b.co", "123456", now),
		"other secret": openEmailOTPSession("other", sid, "a@b.co", "123456", now),
		"expired":      openEmailOTPSession("secret", sid, "a@b.co", "123456", now.Add(emailOTPTTL+time.Second)),
		"tampered":     openEmailOTPSession("secret", "9999999999."+sid[len("9999999999."):], "a@b.co", "123456", now),
		"empty secret": openEmailOTPSession("", sid, "a@b.co", "123456", now),
	}
	for name, ok := range cases {
		if ok {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoginEmail(t *testing.T) {
	good := map[string]string{" Me@Example.COM ": "me@example.com", "a.b+c@x.in": "a.b+c@x.in"}
	for in, want := range good {
		if got, ok := loginEmail(in); !ok || got != want {
			t.Errorf("loginEmail(%q) = %q, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "nope", "a@b", "Me <me@x.com>", "a@@x.com"} {
		if _, ok := loginEmail(in); ok {
			t.Errorf("loginEmail(%q) accepted", in)
		}
	}
	if !isPlaceholderAuthUID("email:a@b.co") || !isPlaceholderAuthUID("phone:+919999999999") || isPlaceholderAuthUID("firebaseUID") {
		t.Error("isPlaceholderAuthUID")
	}
}
