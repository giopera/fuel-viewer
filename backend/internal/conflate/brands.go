package conflate

import (
	_ "embed"
	"encoding/json"
	"strings"
)

// The amenity=fuel brands of the Name Suggestion Index that apply to Italy
// (written by tools/nsi_brands.py). The MIMIT "Bandiera" mostly uses the same
// names ("Agip Eni", "Api-Ip", "Q8", "Pompe Bianche"...).
//
//go:embed nsi_fuel_it.json
var nsiJSON []byte

// Brand is one NSI brand.
type Brand struct {
	ID       string   `json:"id"`
	Brand    string   `json:"brand"`
	Wikidata string   `json:"wikidata"`
	Name     string   `json:"name"`
	Match    []string `json:"match"`
	Local    bool     `json:"local"`
}

// Brands sharing a company, renamed or rebranded over time: equivalent when
// comparing OSM with MIMIT (Agip Eni stations became Enilive in 2024, TotalErg
// and api became IP).
var brandGroups = map[string]string{
	"Q377915": "eni", "Q565594": "eni", "Q125246327": "eni",
	"Q4119207": "q8", "Q1806948": "q8",
	"Q110716465": "shell", "Q2289188": "shell",
	"Q867662": "esso", "Q2350336": "esso",
	"Q646807": "ip", "Q3788748": "ip", // IP, and the older item of Italiana Petroli
	"Q1634762": "q8", // Kuwait Petroleum Italia
}

// Former names still found on OSM, by normalized name -> wikidata of the
// brand that replaced them in Italy.
var formerNames = map[string]string{
	"agip": "Q565594", "agip eni": "Q565594", "eni agip": "Q565594",
	"total erg": "Q646807", "totalerg": "Q646807", "erg": "Q646807", "api": "Q646807", "api ip": "Q646807",
	"kuwait": "Q4119207", "kuwait petroleum": "Q4119207",
}

var (
	brands     []Brand
	byName     = map[string]*Brand{}
	byWikidata = map[string]*Brand{}
)

// Not brands: "pompe bianche" (white pumps) are the independent stations.
var unbranded = map[string]bool{"pompe bianche": true, "pompa bianca": true, "no logo": true, "nessuna": true, "": true}

func init() {
	if err := json.Unmarshal(nsiJSON, &brands); err != nil {
		panic(err)
	}
	// Italian entries first, so they win a shared match name.
	for _, local := range []bool{true, false} {
		for i := range brands {
			b := &brands[i]
			if b.Local != local {
				continue
			}
			for _, n := range append([]string{b.Brand, b.Name, b.ID[:strings.LastIndex(b.ID, "-")]}, b.Match...) {
				if k := NormName(n); k != "" {
					if _, ok := byName[k]; !ok {
						byName[k] = b
					}
				}
			}
			if b.Wikidata != "" {
				byWikidata[b.Wikidata] = b
			}
		}
	}
}

// IsUnbranded reports a MIMIT Bandiera that means "no brand".
func IsUnbranded(bandiera string) bool { return unbranded[NormName(bandiera)] }

// LookupBrand finds the NSI brand for a name (MIMIT Bandiera or an OSM brand).
func LookupBrand(name string) *Brand {
	k := NormName(name)
	if unbranded[k] {
		return nil
	}
	if b, ok := byName[k]; ok {
		return b
	}
	if wd, ok := formerNames[k]; ok {
		return byWikidata[wd]
	}
	// "Agip Eni" written "AGIP ENI SPA" or "Eni Station": try without the last word.
	if f := strings.Fields(k); len(f) > 1 {
		if b, ok := byName[strings.Join(f[:len(f)-1], " ")]; ok && len(f[0]) > 2 {
			return b
		}
	}
	return nil
}

// BrandGroup gives a key that is equal for the same (or equivalent) brand:
// the brand's group, its wikidata id, or its normalized name. "" when there
// is no brand.
func BrandGroup(name, wikidata string) string {
	if wikidata != "" {
		if g, ok := brandGroups[wikidata]; ok {
			return g
		}
		if _, ok := byWikidata[wikidata]; ok {
			return wikidata
		}
	}
	if name == "" {
		if wikidata != "" {
			return wikidata
		}
		return ""
	}
	if b := LookupBrand(name); b != nil {
		if b.Wikidata != "" {
			return BrandGroup("", b.Wikidata)
		}
		return "nsi:" + b.ID
	}
	return NormName(name)
}
