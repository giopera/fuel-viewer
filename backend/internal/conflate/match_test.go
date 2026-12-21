package conflate

import "testing"

func TestBrands(t *testing.T) {
	cases := map[string]string{
		"Agip Eni": "Eni", "Api-Ip": "IP", "TotalErg": "IP", "Q8": "Q8", "Esso": "Esso",
		"Tamoil": "Tamoil", "Shell": "Shell", "Costantin": "Costantin",
	}
	for in, want := range cases {
		b := LookupBrand(in)
		if b == nil || b.Brand != want {
			t.Errorf("LookupBrand(%q) = %+v, want %s", in, b, want)
		}
	}
	if LookupBrand("Pompe Bianche") != nil || !IsUnbranded("POMPE BIANCHE") {
		t.Error("pompe bianche is not a brand")
	}
	// Agip Eni, Eni and Enilive are the same company.
	if BrandGroup("Agip Eni", "") != BrandGroup("Enilive", "") || BrandGroup("Eni", "") != "eni" {
		t.Error("eni group", BrandGroup("Agip Eni", ""), BrandGroup("Enilive", ""))
	}
	if BrandGroup("Q8", "") == BrandGroup("Esso", "") {
		t.Error("q8 = esso")
	}
}

func TestBrandSimilarity(t *testing.T) {
	m := Tags{"brand": "Agip Eni", "brand:wikidata": "Q377915"}
	if s := BrandSimilarity(m, Tags{"brand": "Enilive"}); s == nil || *s != 1 {
		t.Error("enilive", s)
	}
	if s := BrandSimilarity(m, Tags{"brand:wikidata": "Q4119207"}); s == nil || *s != 0 {
		t.Error("q8", s)
	}
	if s := BrandSimilarity(Tags{}, Tags{"brand": "Q8"}); s != nil {
		t.Error("no mimit brand", s)
	}
	if s := BrandSimilarity(m, Tags{"name": "Distributore Eni"}); s == nil || *s == 0 {
		t.Error("name", s)
	}
}

func TestCategory(t *testing.T) {
	cases := []struct {
		in      string
		cat     string
		premium bool
	}{
		{"Benzina", "benzina", false}, {"Gasolio", "gasolio", false}, {"GPL", "gpl", false},
		{"Metano", "metano", false}, {"Blue Super", "benzina", true}, {"Hi-Q Diesel", "gasolio", true},
		{"Blue Diesel", "gasolio", true}, {"L-GNC", "metano", true}, {"GNL", "gnl", false},
		{"HVOlution", "hvo", true}, {"Gasolio Premium", "gasolio", true}, {"Benzina speciale", "benzina", true},
		{"DieselMax", "gasolio", true}, {"Excellium Diesel", "gasolio", true},
	}
	for _, c := range cases {
		cat, prem := Category(c.in)
		if cat != c.cat || prem != c.premium {
			t.Errorf("Category(%q) = %s %v, want %s %v", c.in, cat, prem, c.cat, c.premium)
		}
	}
}

func TestTagCheck(t *testing.T) {
	m := Tags{"amenity": "fuel", "ref:mise": "1234", "brand": "Agip Eni", "brand:wikidata": "Q377915",
		"fuel:diesel": "yes", "fuel:octane_95": "yes", "self_service": "yes", "name": "ENI 1234",
		"operator": "ROSSI MARIO", "addr:city": "Roma"}
	st, d := TagCheck(m, Tags{"amenity": "fuel", "ref:mise": "1234", "brand": "Enilive", "brand:wikidata": "Q125246327",
		"fuel:diesel": "yes", "fuel:octane_95": "yes", "self_service": "yes", "name": "Enilive", "operator": "Enilive"})
	if st != "ok" || d["brand"][2] != "equiv" || len(d) != 2 {
		t.Error("ok", st, d)
	}
	st, d = TagCheck(m, Tags{"brand": "Agip Eni", "fuel:diesel": "yes"})
	if st != "missing" || d["ref:mise"][2] != "missing" || d["fuel:octane_95"][2] != "missing" {
		t.Error("missing", st, d)
	}
	st, d = TagCheck(m, Tags{"brand": "Q8", "fuel:diesel": "no"})
	if st != "conflict" || d["brand"][2] != "conflict" || d["fuel:diesel"][2] != "conflict" {
		t.Error("conflict", st, d)
	}
	if CompareValue("ref:mise", "1234", "1234;5678") != "equiv" || CompareValue("ref:mise", "1234", "999") != "conflict" {
		t.Error("ref")
	}
}

func TestClassify(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	if Classify(Cand{Dist: 900, Ref: true}, 75) != "ref" {
		t.Error("ref at any distance")
	}
	if Classify(Cand{Dist: 30}, 75) != "near" || Classify(Cand{Dist: 30, Brand: f(0)}, 75) != "near" {
		t.Error("near")
	}
	if Classify(Cand{Dist: 60, Brand: f(0)}, 75) != "" {
		t.Error("another brand across the road")
	}
	if Classify(Cand{Dist: 150, Brand: f(1)}, 75) != "probable" || Classify(Cand{Dist: 150}, 75) != "" {
		t.Error("probable")
	}
}
