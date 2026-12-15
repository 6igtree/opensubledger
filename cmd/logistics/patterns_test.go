package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPatternGallery(t *testing.T) {
	t.Chdir("../..")
	t.Setenv("OSL_PREVIEW_DIR", "")
	d, err := loadPatterns("examples/logistics/patterns")
	if err != nil || len(d.Groups) != 5 || d.Count != 6 || d.Totals[0] != 85000 || d.Totals[1] != 25500 {
		t.Fatal(d, err)
	}
	for _, g := range d.Groups {
		for _, delivery := range g.Events {
			if g.Totals[1] == 0 && len(delivery.Decision.Recognitions) != 1 {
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

func TestMultiLinePreview(t *testing.T) {
	t.Chdir("../..")
	for _, dir := range []string{"", "examples/marketplace/patterns"} {
		t.Setenv("OSL_PREVIEW_DIR", dir)
		url := "/marketplace?pattern=retail"
		if dir != "" {
			url = "/patterns?pattern=retail"
		}
		w := httptest.NewRecorder()
		showPatterns(w, httptest.NewRequest("GET", url, nil))
		for _, want := range []string{"事業者未払金", "10,000 円", "9,000 円", "1,000 円", "</html>"} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatal(want, w.Body.String())
			}
		}
		if strings.Contains(w.Body.String(), "給与") {
			t.Fatal("industry-specific column leaked")
		}
	}
}
