package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPatternGallery(t *testing.T) {
	t.Chdir("../..")
	d, err := loadPatterns("examples/logistics/patterns")
	if err != nil || len(d.Groups) != 5 || d.Count != 6 || d.Fare != 85000 || d.Cost != 25500 {
		t.Fatal(d, err)
	}
	for _, g := range d.Groups {
		for _, delivery := range g.Deliveries {
			if g.Cost == 0 && len(delivery.Entries) != 1 {
				t.Fatal("employee cost posted", g.Key)
			}
		}
	}
	for _, tc := range []struct {
		key, want string
		code      int
	}{
		{"", "85,000 円", 200}, {"partner", "18,000 円", 200}, {"bonus", "1,000 円", 200}, {"salary", "月給で別途集計", 200}, {"unknown", "404", 404},
	} {
		r := httptest.NewRequest("GET", "/patterns?pattern="+tc.key, nil)
		w := httptest.NewRecorder()
		showPatterns(w, r)
		b := w.Body.String()
		if w.Code != tc.code || !strings.Contains(b, tc.want) || tc.code == 200 && !strings.Contains(b, "</html>") {
			t.Fatal(tc, b)
		}
		if tc.key == "salary" && strings.Contains(b, "partner-cost") {
			t.Fatal("mixed groups")
		}
	}
}
