package models

import "testing"

// The website's 1:1 session picker sends these; every one must be accepted.
func TestSessionMoodsAccepted(t *testing.T) {
	cases := map[string]EventMood{
		"career": EventMoodCareer, "mentorship": EventMoodCareer,
		"tutoring": EventMoodTutoring, "languages": EventMoodLanguages, "language": EventMoodLanguages,
		"music": EventMoodMusic, "coaching": EventMoodCoaching, "Mindfulness": EventMoodMindfulness,
		"design": EventMoodDesign, "tech": EventMoodTech, "coding": EventMoodTech,
		"business": EventMoodBusiness, "finance": EventMoodBusiness, "cooking": EventMoodCooking,
		"wellness": EventMoodWellness, "chill": EventMoodRelaxing,
	}
	for in, want := range cases {
		m := EventMood(in)
		got, err := NormalizeEventMood(&m)
		if err != nil || got == nil || *got != want {
			t.Errorf("%q -> %v, %v; want %q", in, got, err, want)
		}
	}
	bad := EventMood("astrology")
	if _, err := NormalizeEventMood(&bad); err == nil {
		t.Error("unknown mood should be refused")
	}
}
