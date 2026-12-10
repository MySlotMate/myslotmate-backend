package repository

import (
	"strings"
	"testing"
)

func TestUTMClean(t *testing.T) {
	empty := UTM{Source: "  ", Campaign: ""}
	if empty.Clean() {
		t.Fatal("blank tags should report nothing to save")
	}
	u := UTM{Source: " ig ", Campaign: strings.Repeat("ক", 250)}
	if !u.Clean() || u.Source != "ig" || len([]rune(u.Campaign)) != 200 {
		t.Fatalf("got %+v", u)
	}
}
