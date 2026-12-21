// Package mimit reads the MIMIT open data on fuel prices: the active
// stations (anagrafica_impianti_attivi.csv) and the prices in force at 8 a.m.
// (prezzo_alle_8.csv), published every day by the Ministero delle Imprese e
// del Made in Italy under the IODL 2.0 licence.
//
// Both files start with a line "Estrazione del YYYY-MM-DD", then a header.
// Fields are separated by "|" since 10 February 2026 (";" before): the
// separator is read from the header, so older files work too.
package mimit

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Europe/Rome in the distroless image
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	"github.com/giopera/fuel-viewer/backend/internal/conflate"
)

// Station is one row of the station list, already turned into OSM tags.
type Station struct {
	Ref      string
	Lon, Lat float64
	HasGeom  bool
	Tags     map[string]any
}

// Price is one row of the price list.
type Price struct {
	Ref        string
	Fuel       string
	Self       bool
	Price      float64
	ReportedAt *time.Time
	Category   string
	Premium    bool
}

var extractionRe = regexp.MustCompile(`(\d{4}-\d{2}-\d{2})`)

// table splits a MIMIT CSV into its extraction date, header and rows.
func table(data []byte) (extraction string, header []string, rows [][]string, err error) {
	if !utf8.Valid(data) {
		if data, err = charmap.Windows1252.NewDecoder().Bytes(data); err != nil {
			return "", nil, nil, err
		}
	}
	data = bytes.TrimPrefix(data, []byte("\ufeff"))
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	sep := ""
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if header == nil {
			low := strings.ToLower(line)
			if !strings.Contains(low, "idimpianto") {
				if m := extractionRe.FindString(line); m != "" && extraction == "" {
					extraction = m
				}
				continue
			}
			sep = "|"
			if strings.Count(line, ";") > strings.Count(line, "|") {
				sep = ";"
			}
			for _, h := range strings.Split(line, sep) {
				header = append(header, strings.ToLower(unquote(h)))
			}
			continue
		}
		f := strings.Split(line, sep)
		for i := range f {
			f[i] = unquote(f[i])
		}
		rows = append(rows, f)
	}
	if err := sc.Err(); err != nil {
		return "", nil, nil, err
	}
	if header == nil {
		return "", nil, nil, fmt.Errorf("no header (idImpianto...) found")
	}
	return extraction, header, rows, nil
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return strings.TrimSpace(s)
}

func index(header []string, names ...string) int {
	for _, n := range names {
		for i, h := range header {
			if strings.ReplaceAll(h, " ", "") == n {
				return i
			}
		}
	}
	return -1
}

// Italy with a margin (Campione d'Italia, Lampedusa, Livigno).
func inItaly(lon, lat float64) bool { return lat > 35 && lat < 47.2 && lon > 6.5 && lon < 18.8 }

func parseCoord(s string) (float64, bool) {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", ".")
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil && f != 0
}

var capRe = regexp.MustCompile(`[\s,-]*\b(\d{5})\s*$`)

// splitAddress takes the postcode (CAP) off the end of a MIMIT address.
func splitAddress(raw string) (street, postcode string) {
	raw = strings.TrimRight(strings.TrimSpace(spaces.ReplaceAllString(raw, " ")), " ,-")
	if m := capRe.FindStringSubmatchIndex(raw); m != nil {
		return strings.TrimSpace(strings.TrimRight(raw[:m[0]], " ,-")), raw[m[2]:m[3]]
	}
	return raw, ""
}

var spaces = regexp.MustCompile(`\s+`)

// small words kept lower case inside a title-cased place name.
var smallWords = map[string]bool{"di": true, "del": true, "della": true, "dei": true, "delle": true, "degli": true,
	"d": true, "e": true, "in": true, "sul": true, "sulla": true, "al": true, "alla": true, "da": true, "de": true,
	"la": true, "lo": true, "le": true, "il": true, "sopra": true, "sotto": true}

// TitleCase writes an all-caps name the way OSM does: "SAN GIOVANNI IN
// PERSICETO" becomes "San Giovanni in Persiceto", "REGGIO NELL'EMILIA" becomes
// "Reggio nell'Emilia". Mixed-case text is kept.
func TitleCase(s string) string {
	s = strings.TrimSpace(spaces.ReplaceAllString(s, " "))
	if s != strings.ToUpper(s) {
		return s
	}
	var b strings.Builder
	start, wordIdx := true, 0
	word := ""
	flush := func() {
		if word == "" {
			return
		}
		lw := strings.ToLower(word)
		if wordIdx > 0 && (smallWords[lw] || strings.HasPrefix(lw, "nell") || strings.HasPrefix(lw, "dell") || strings.HasPrefix(lw, "sull")) && len(lw) <= 6 {
			b.WriteString(lw)
		} else {
			r := []rune(lw)
			r[0] = unicode.ToUpper(r[0])
			b.WriteString(string(r))
		}
		word = ""
		wordIdx++
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			word += string(r)
			start = false
			continue
		}
		flush()
		if r == '\'' || r == '’' {
			// "D'ADDA": the letter after an apostrophe starts a new word.
			b.WriteRune(r)
			wordIdx++
			continue
		}
		b.WriteRune(r)
		_ = start
	}
	flush()
	return b.String()
}

// ParseStations reads anagrafica_impianti_attivi.csv.
func ParseStations(r io.Reader) (extraction string, out []Station, err error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return "", nil, err
	}
	extraction, header, rows, err := table(data)
	if err != nil {
		return "", nil, err
	}
	iID := index(header, "idimpianto")
	iGest := index(header, "gestore")
	iBand := index(header, "bandiera")
	iTipo := index(header, "tipoimpianto")
	iNome := index(header, "nomeimpianto")
	iInd := index(header, "indirizzo")
	iCom := index(header, "comune")
	iProv := index(header, "provincia")
	iLat := index(header, "latitudine")
	iLon := index(header, "longitudine")
	if iID < 0 || iLat < 0 || iLon < 0 || iBand < 0 {
		return "", nil, fmt.Errorf("unexpected station header %v", header)
	}
	n := len(header)
	for _, f := range rows {
		if len(f) > n && iNome == 4 && n == 10 {
			// A separator inside the station name (only possible with ";"):
			// the first four and the last five fields are fixed.
			f = append(append(append([]string{}, f[:4]...), strings.Join(f[4:len(f)-5], "|")), f[len(f)-5:]...)
		}
		if len(f) < n {
			continue
		}
		ref := strings.TrimLeft(f[iID], "0")
		if ref == "" {
			continue
		}
		s := Station{Ref: ref, Tags: map[string]any{"amenity": "fuel", conflate.RefKey: ref}}
		lat, ok1 := parseCoord(f[iLat])
		lon, ok2 := parseCoord(f[iLon])
		if ok1 && ok2 {
			if !inItaly(lon, lat) && inItaly(lat, lon) {
				lat, lon = lon, lat // swapped by the operator
			}
			if inItaly(lon, lat) {
				s.Lon, s.Lat, s.HasGeom = lon, lat, true
			}
		}
		get := func(i int) string {
			if i < 0 || i >= len(f) {
				return ""
			}
			return strings.TrimSpace(spaces.ReplaceAllString(f[i], " "))
		}
		band := get(iBand)
		s.Tags["@bandiera"] = band
		if b := conflate.LookupBrand(band); b != nil {
			s.Tags["brand"] = b.Brand
			if b.Wikidata != "" {
				s.Tags["brand:wikidata"] = b.Wikidata
			}
		} else if !conflate.IsUnbranded(band) && band != "" {
			s.Tags["brand"] = TitleCase(band)
		}
		if v := get(iGest); v != "" {
			s.Tags["operator"] = v
		}
		if v := get(iNome); v != "" {
			s.Tags["name"] = v
		}
		if v := get(iTipo); v != "" {
			s.Tags["@tipo"] = v
		}
		street, cap := splitAddress(get(iInd))
		if street != "" {
			s.Tags["addr:street_address"] = street
		}
		if cap != "" {
			s.Tags["addr:postcode"] = cap
		}
		if v := get(iCom); v != "" {
			s.Tags["addr:city"] = TitleCase(v)
		}
		if v := get(iProv); v != "" {
			s.Tags["addr:province"] = strings.ToUpper(v)
		}
		out = append(out, s)
	}
	return extraction, out, nil
}

var rome *time.Location

func init() {
	var err error
	if rome, err = time.LoadLocation("Europe/Rome"); err != nil {
		rome = time.FixedZone("CET", 3600)
	}
}

// ParsePrices reads prezzo_alle_8.csv.
func ParsePrices(r io.Reader) (extraction string, out []Price, err error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return "", nil, err
	}
	extraction, header, rows, err := table(data)
	if err != nil {
		return "", nil, err
	}
	iID := index(header, "idimpianto")
	iFuel := index(header, "desccarburante")
	iPrice := index(header, "prezzo")
	iSelf := index(header, "isself")
	iDate := index(header, "dtcomu")
	if iID < 0 || iFuel < 0 || iPrice < 0 || iSelf < 0 {
		return "", nil, fmt.Errorf("unexpected price header %v", header)
	}
	for _, f := range rows {
		if len(f) < len(header) {
			continue
		}
		ref := strings.TrimLeft(f[iID], "0")
		fuel := strings.TrimSpace(spaces.ReplaceAllString(f[iFuel], " "))
		p, err := strconv.ParseFloat(strings.ReplaceAll(f[iPrice], ",", "."), 64)
		if ref == "" || fuel == "" || err != nil || p <= 0 || p >= 1000 {
			continue
		}
		cat, prem := conflate.Category(fuel)
		pr := Price{Ref: ref, Fuel: fuel, Self: strings.TrimSpace(f[iSelf]) == "1", Price: p, Category: cat, Premium: prem}
		if iDate >= 0 {
			for _, layout := range []string{"02/01/2006 15:04:05", "2006-01-02 15:04:05", "02/01/2006 15:04"} {
				if t, err := time.ParseInLocation(layout, strings.TrimSpace(f[iDate]), rome); err == nil {
					pr.ReportedAt = &t
					break
				}
			}
		}
		out = append(out, pr)
	}
	return extraction, out, nil
}

// FuelTags adds the OSM fuel tags implied by the prices of one station:
// fuel:diesel=yes and so on, and self_service=yes (or no when every
// price is for the served mode).
func FuelTags(tags map[string]any, prices []Price) {
	self, served := false, false
	for _, p := range prices {
		if k := conflate.FuelTag[p.Category]; k != "" {
			tags[k] = "yes"
		}
		if p.Self {
			self = true
		} else {
			served = true
		}
	}
	switch {
	case self:
		tags["self_service"] = "yes"
	case served:
		tags["self_service"] = "no"
	}
}
