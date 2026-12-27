// Package conflate matches the MIMIT fuel stations to OSM amenity=fuel.
//
// Every result has two independent classifications plus a flag.
//
// Match type (how the MIMIT station was found on OSM):
//
//	ref         the OSM object carries the MIMIT station id (ref:mise), at any distance.
//	near        an OSM object within NEAR_RADIUS_M (75 m).
//	probable    between NEAR_RADIUS_M and MATCH_RADIUS_M, and the brand agrees.
//	mimit_only  no suitable OSM object: missing from OSM (or too far from the
//	            MIMIT position, which the operators enter by hand).
//	osm_only    OSM object with no MIMIT station assigned.
//
// Tag status (matched stations only):
//
//	ok         every MIMIT tag is on OSM with the same (or an equivalent) value.
//	missing    no conflicts, but some MIMIT tags are absent on OSM.
//	conflict   at least one tag is present on both sides with different values.
//
// ambiguous is a flag: another OSM object is an almost equally good candidate.
//
// position doubt is another: the MIMIT position is well outside the town of the
// station's address (package town) and no OSM station confirms it. Such a
// position must not be used to add the station to OSM.
package conflate

import (
	"math"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/giopera/fuel-viewer/backend/internal/pyval"
)

// Tags is a tag dictionary (values are usually strings).
type Tags = pyval.Tags

// RefKey holds the MIMIT (formerly MISE) station id on OSM.
const RefKey = "ref:mise"

// ModelVersion: bump when the meaning of the result table changes; the worker
// then rebuilds the comparison on start-up instead of waiting for new data.
const ModelVersion = 2

// RefIDs splits a ref:mise value ("1234" or "1234;5678") into ids without
// leading zeros.
func RefIDs(v any) map[string]bool {
	out := map[string]bool{}
	if !pyval.Truthy(v) {
		return out
	}
	for _, p := range strings.Split(pyval.Str(v), ";") {
		p = strings.TrimLeft(strings.TrimSpace(p), "0")
		if p != "" {
			out[p] = true
		}
	}
	return out
}

func intersects(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

var (
	nonAlnum = regexp.MustCompile(`[^a-z0-9 ]`)
	spaces   = regexp.MustCompile(`\s+`)
	legal    = regexp.MustCompile(`\b(s\.?\s?p\.?\s?a|s\.?\s?r\.?\s?l\.?\s?s?|s\.?\s?a\.?\s?s|s\.?\s?n\.?\s?c|spa|srl|srls|sas|snc|societa|unipersonale|a socio unico|italia|italiana|group|gruppo)\b`)
)

// NormName lower-cases a name and strips accents, punctuation and legal
// forms. "" means nothing left.
func NormName(value string) string {
	if value == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range norm.NFKD.String(value) {
		if r < 128 {
			b.WriteRune(r)
		}
	}
	s := strings.ToLower(b.String())
	s = strings.NewReplacer("&", " ", ".", " ", "-", " ", "_", " ", "/", " ", "'", " ").Replace(s)
	s = legal.ReplaceAllString(s, " ")
	s = nonAlnum.ReplaceAllString(s, " ")
	return strings.TrimSpace(spaces.ReplaceAllString(s, " "))
}

func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter, union := 0, len(a)
	for w := range b {
		if a[w] {
			inter++
		} else {
			union++
		}
	}
	return float64(inter) / float64(union)
}

// osmBrandNames are the OSM values that can name the brand of a station.
func osmBrandNames(osm Tags) (wikidata string, names []string) {
	if v := osm["brand:wikidata"]; pyval.Truthy(v) {
		wikidata = strings.TrimSpace(strings.Split(pyval.Str(v), ";")[0])
	}
	for _, k := range []string{"brand", "name", "operator"} {
		if v := osm[k]; pyval.Truthy(v) {
			names = append(names, strings.Split(pyval.Str(v), ";")...)
		}
	}
	return
}

// BrandSimilarity is 1.0 for the same brand, 0.0 for clearly different ones
// and nil when there is nothing to compare (no MIMIT brand: "Pompe Bianche").
func BrandSimilarity(mimit, osm Tags) *float64 {
	pb, _ := mimit["brand"].(string)
	if pb == "" {
		return nil
	}
	pg := BrandGroup(pb, pyval.Str(mimit["brand:wikidata"]))
	wd, names := osmBrandNames(osm)
	if wd == "" && len(names) == 0 {
		return nil
	}
	one, zero := 1.0, 0.0
	if wd != "" {
		if g := BrandGroup("", wd); g != "" {
			if g == pg {
				return &one
			}
			return &zero
		}
	}
	best := 0.0
	pw := words(NormName(pb))
	for _, n := range names {
		if g := BrandGroup(n, ""); g != "" && g == pg {
			return &one
		}
		best = math.Max(best, jaccard(pw, words(NormName(n))))
	}
	return &best
}

// Fuel categories of the MIMIT products, with the OSM tag each one implies.
var FuelTag = map[string]string{
	"benzina": "fuel:octane_95",
	"gasolio": "fuel:diesel",
	"gpl":     "fuel:lpg",
	"metano":  "fuel:cng",
	"gnl":     "fuel:lng",
	"hvo":     "", // no established OSM key yet
}

// Category puts a MIMIT product (descCarburante) in a category and says
// whether it is a special product ("Blue Super", "Hi-Q Diesel") rather than
// the plain one ("Benzina", "Gasolio", "GPL", "Metano").
func Category(desc string) (category string, premium bool) {
	d := " " + NormName(desc) + " "
	has := func(s ...string) bool {
		for _, x := range s {
			if strings.Contains(d, " "+x+" ") || strings.Contains(d, x) && len(x) > 4 {
				return true
			}
		}
		return false
	}
	switch {
	case has("gnl", "lng") || has("gas naturale liquefatto"):
		category = "gnl"
	case has("metano", "gnc", "cng", "biometano", "l gnc"):
		category = "metano"
	case has("gpl", "lpg", "autogas"):
		category = "gpl"
	case strings.Contains(d, "hvo"):
		category = "hvo"
	case has("gasolio", "diesel", "dieselmax", "gasoil", "blue diesel", "hiq diesel"):
		category = "gasolio"
	default:
		category = "benzina" // Benzina, Blue Super, V-Power, Super, R100...
	}
	base := map[string]bool{"benzina": true, "gasolio": true, "gpl": true, "metano": true, "gnl": true,
		"benzina self": true, "gasolio self": true, "hvo": true, "hvo diesel": true}
	return category, !base[strings.TrimSpace(d)]
}

func normHours(v string) string {
	s := strings.ToLower(spaces.ReplaceAllString(strings.TrimSpace(v), " "))
	switch s {
	case "24/7", "mo-su 00:00-24:00", "mo-su 00:00-23:59", "00:00-24:00":
		return "24/7"
	}
	return s
}

// CompareValue returns "same", "equiv" (same meaning, written differently)
// or "conflict".
func CompareValue(key, mv, ov string) string {
	if strings.TrimSpace(mv) == strings.TrimSpace(ov) {
		return "same"
	}
	switch {
	case key == "brand":
		if g := BrandGroup(mv, ""); g != "" && g == BrandGroup(ov, "") {
			return "equiv"
		}
	case key == "brand:wikidata":
		if g := BrandGroup("", mv); g != "" && g == BrandGroup("", strings.Split(ov, ";")[0]) {
			return "equiv"
		}
	case key == RefKey:
		a, b := RefIDs(mv), RefIDs(ov)
		if len(a) > 0 && intersects(a, b) {
			return "equiv" // one of the ids OSM lists
		}
	case key == "opening_hours":
		if normHours(mv) == normHours(ov) {
			return "equiv"
		}
	case strings.HasPrefix(key, "fuel:") || key == "self_service":
		// "yes" against a more detailed positive value is fine.
		if mv == "yes" && ov != "no" && ov != "" {
			return "equiv"
		}
	}
	if strings.EqualFold(strings.TrimSpace(mv), strings.TrimSpace(ov)) {
		return "equiv"
	}
	return "conflict"
}

// Diff maps each key that is not identical to [mimit_value, osm_value, state].
type Diff map[string][3]any

// Keys shown but not compared: the MIMIT station name and its manager
// (gestore, often a person) are not what OSM's name and operator hold.
var notCompared = map[string]bool{"amenity": true, "name": true, "operator": true}

// TagCheck compares the MIMIT tags with the OSM tags and returns the status
// ("ok", "missing" or "conflict") and the differences.
func TagCheck(mimit, osm Tags) (string, Diff) {
	diff := Diff{}
	keys := make([]string, 0, len(mimit))
	for k := range mimit {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		mv := mimit[k]
		if notCompared[k] || strings.HasPrefix(k, "addr:") || strings.HasPrefix(k, "@") || pyval.Empty(mv) {
			continue
		}
		ov, ok := osm[k]
		if !ok || ov == nil {
			diff[k] = [3]any{mv, nil, "missing"}
			continue
		}
		if st := CompareValue(k, pyval.Str(mv), pyval.Str(ov)); st != "same" {
			diff[k] = [3]any{mv, ov, st}
		}
	}
	status := "ok"
	for _, d := range diff {
		if d[2] == "conflict" {
			return "conflict", diff
		}
		if d[2] == "missing" {
			status = "missing"
		}
	}
	return status, diff
}

// Cand is one possible MIMIT–OSM pair.
type Cand struct {
	MIMIT string
	OSM   OSMKey
	Dist  float64
	Brand *float64
	Ref   bool
	Score float64
}

type OSMKey struct {
	Type string
	ID   int64
}

// ScorePair combines distance, brand and reference into one score.
func ScorePair(dist float64, brand *float64, ref bool, radius float64) float64 {
	if ref {
		return 2.0
	}
	s := 0.7 * math.Max(0, 1-dist/radius)
	if brand == nil {
		s += 0.3 * 0.5
	} else {
		s += 0.3 * *brand
	}
	return pyval.Round(s, 4)
}

// SamePlaceM: an OSM station this close is the one at the MIMIT position,
// whatever its brand.
const SamePlaceM = 25

// Confirms reports whether the OSM object of a pair shows that the MIMIT
// position is right: it carries the station's id there, it has the same brand
// within the near radius, or it is at the very same place.
func Confirms(c Cand, near, match float64) bool {
	switch {
	case c.Ref:
		return c.Dist <= match
	case c.Brand != nil && *c.Brand >= 0.5:
		return c.Dist <= near
	case c.Brand != nil && *c.Brand == 0:
		return c.Dist <= SamePlaceM/2
	}
	return c.Dist <= SamePlaceM
}

// Classify returns the match type, or "" if the candidate is not a match.
func Classify(c Cand, near float64) string {
	if c.Ref {
		return "ref"
	}
	if c.Dist <= near {
		if c.Brand != nil && *c.Brand == 0 && c.Dist > near/2 {
			return "" // another brand's station across the road
		}
		return "near"
	}
	if c.Brand != nil && *c.Brand >= 0.5 {
		return "probable"
	}
	return ""
}
