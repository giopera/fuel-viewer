package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/giopera/fuel-viewer/backend/internal/mimit"
	"github.com/giopera/fuel-viewer/backend/internal/pyval"
)

var categories = []string{"benzina", "gasolio", "gpl", "metano", "gnl", "hvo"}

// priceGeneration changes at every MIMIT import (an epoch timestamp).
func (s *Server) priceGeneration(ctx context.Context) (int64, error) {
	var g *string
	err := s.pool.QueryRow(ctx, "SELECT value::text FROM kv_state WHERE key = 'prices.generation'").Scan(&g)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && g == nil) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	f, _ := strconv.ParseFloat(*g, 64)
	return int64(f), nil
}

// num is a numeric(6,3) price read as text and written as a JSON number.
type num string

func (n num) MarshalJSON() ([]byte, error) { return []byte(n), nil }

type stationPrice struct {
	Fuel       string `json:"fuel"`
	Self       bool   `json:"self"`
	Category   string `json:"category"`
	Premium    bool   `json:"premium"`
	Price      num    `json:"price"`
	ReportedAt any    `json:"reported_at"`
}

// stationPrices gives the current prices of one station and their history
// over the last year: {"Benzina|1": [[iso time, price], ...], ...}.
func (s *Server) stationPrices(ctx context.Context, ref string) ([]stationPrice, map[string][][2]any, error) {
	rows, err := s.pool.Query(ctx, `SELECT fuel, is_self, category, premium, price::text, reported_at FROM price
		WHERE ref = $1 ORDER BY array_position($2::text[], category), premium, fuel, is_self DESC`, ref, categories)
	if err != nil {
		return nil, nil, err
	}
	prices := []stationPrice{}
	for rows.Next() {
		var p stationPrice
		var t *time.Time
		var price string
		if err := rows.Scan(&p.Fuel, &p.Self, &p.Category, &p.Premium, &price, &t); err != nil {
			rows.Close()
			return nil, nil, err
		}
		p.Price, p.ReportedAt = num(price), isoPtr(t)
		prices = append(prices, p)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = s.pool.Query(ctx, `SELECT fuel, is_self, reported_at, price::text FROM price_history
		WHERE ref = $1 AND reported_at > now() - interval '1 year' ORDER BY fuel, is_self, reported_at`, ref)
	if err != nil {
		return nil, nil, err
	}
	history := map[string][][2]any{}
	for rows.Next() {
		var fuel, price string
		var self bool
		var t time.Time
		if err := rows.Scan(&fuel, &self, &t, &price); err != nil {
			rows.Close()
			return nil, nil, err
		}
		k := fuel + "|0"
		if self {
			k = fuel + "|1"
		}
		history[k] = append(history[k], [2]any{pyval.Iso(t), num(price)})
	}
	return prices, history, rows.Err()
}

// prices serves one price per station for a category and service mode, for
// the whole of Italy in one compact response (about 20k rows): the plain
// product when the station sells it, otherwise its cheapest special one.
func (s *Server) prices(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cat := q.Get("fuel")
	if cat == "" {
		cat = "benzina"
	}
	if !contains(categories, cat) {
		detail(w, r, 422, "fuel must be one of benzina, gasolio, gpl, metano, gnl, hvo")
		return
	}
	service := q.Get("service")
	if service == "" {
		service = "self"
	}
	if service != "self" && service != "servito" {
		detail(w, r, 422, "service must be self or servito")
		return
	}
	ctx, cancel := ctxTimeout(r)
	defer cancel()
	pgen, err := s.priceGeneration(ctx)
	if err != nil {
		fail(w, r, err)
		return
	}
	gen, err := s.generation(ctx)
	if err != nil {
		fail(w, r, err)
		return
	}
	if cached(w, r, gen*1000003+int(pgen)) {
		return
	}
	// A station whose MIMIT position is doubtful is put where OSM has it (the
	// object with its id); without one it keeps the MIMIT position and the flag.
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (p.ref) p.ref, ST_X(COALESCE(r.osm_geom, m.geom)), ST_Y(COALESCE(r.osm_geom, m.geom)), p.price::text,
		       extract(epoch FROM p.reported_at)::bigint, p.premium, p.fuel, m.tags->>'brand',
		       r.id IS NOT NULL AND r.osm_geom IS NULL
		FROM price p JOIN mimit_station m ON m.ref = p.ref
		LEFT JOIN result r ON r.mimit_ref = m.ref AND r.position_doubt
		WHERE p.category = $1 AND p.is_self = $2 AND m.geom IS NOT NULL
		ORDER BY p.ref, p.premium, p.price`, cat, service == "self")
	if err != nil {
		fail(w, r, err)
		return
	}
	out := [][]any{}
	for rows.Next() {
		var ref, price, fuel string
		var lon, lat float64
		var t *int64
		var prem, doubt bool
		var brand *string
		if err := rows.Scan(&ref, &lon, &lat, &price, &t, &prem, &fuel, &brand, &doubt); err != nil {
			rows.Close()
			fail(w, r, err)
			return
		}
		var special any
		if prem {
			special = fuel
		}
		out = append(out, []any{ref, pyval.Round(lon, 5), pyval.Round(lat, 5), num(price), t, brand, special, doubt})
	}
	if err := rows.Err(); err != nil {
		fail(w, r, err)
		return
	}
	state := map[string]any{}
	var raw []byte
	if err := s.pool.QueryRow(ctx, "SELECT value FROM kv_state WHERE key = 'mimit'").Scan(&raw); err == nil {
		_ = pyval.Decode(raw, &state)
	}
	writeJSON(w, r, 200, map[string]any{
		"fuel": cat, "service": service, "extraction": state["prices_extraction"],
		"max_age_days": s.cfg.PriceMaxAgeDays,
		"fields":       []string{"ref", "lon", "lat", "price", "reported_at", "brand", "special", "position_doubt"},
		"rows":         out,
	})
}

// priceStats gives the national statistics of the latest day, their trend
// and the average price per province.
func (s *Server) priceStats(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := ctxTimeout(r)
	defer cancel()
	pgen, err := s.priceGeneration(ctx)
	if err != nil {
		fail(w, r, err)
		return
	}
	if cached(w, r, int(pgen)) {
		return
	}
	type row struct {
		Category string `json:"category"`
		Self     bool   `json:"self"`
		N        int    `json:"n"`
		Avg      num    `json:"avg"`
		Median   num    `json:"median"`
		P10      num    `json:"p10"`
		P90      num    `json:"p90"`
	}
	var day *time.Time
	if err := s.pool.QueryRow(ctx, "SELECT max(day) FROM price_daily").Scan(&day); err != nil {
		fail(w, r, err)
		return
	}
	national := []row{}
	trend := map[string][][3]any{}
	if day != nil {
		rows, err := s.pool.Query(ctx, `SELECT category, is_self, n, round(avg, 3)::text, round(median, 3)::text,
			round(p10, 3)::text, round(p90, 3)::text FROM price_daily WHERE day = $1
			ORDER BY array_position($2::text[], category), is_self DESC`, *day, categories)
		if err != nil {
			fail(w, r, err)
			return
		}
		for rows.Next() {
			var x row
			var a, m, p1, p9 string
			if err := rows.Scan(&x.Category, &x.Self, &x.N, &a, &m, &p1, &p9); err != nil {
				rows.Close()
				fail(w, r, err)
				return
			}
			x.Avg, x.Median, x.P10, x.P90 = num(a), num(m), num(p1), num(p9)
			national = append(national, x)
		}
		if err := rows.Err(); err != nil {
			fail(w, r, err)
			return
		}
		rows, err = s.pool.Query(ctx, `SELECT category, is_self, day, round(avg, 3)::text, round(median, 3)::text
			FROM price_daily WHERE day > $1::date - 400 ORDER BY day`, *day)
		if err != nil {
			fail(w, r, err)
			return
		}
		for rows.Next() {
			var c, a, m string
			var self bool
			var d time.Time
			if err := rows.Scan(&c, &self, &d, &a, &m); err != nil {
				rows.Close()
				fail(w, r, err)
				return
			}
			k := c + "|0"
			if self {
				k = c + "|1"
			}
			trend[k] = append(trend[k], [3]any{d.Format("2006-01-02"), num(a), num(m)})
		}
		if err := rows.Err(); err != nil {
			fail(w, r, err)
			return
		}
	}
	// Average per province (plain products, recent plausible prices).
	rows, err := s.pool.Query(ctx, `
		SELECT m.tags->>'addr:province', p.category, p.is_self, count(*), round(avg(p.price), 3)::text
		FROM price p JOIN mimit_station m ON m.ref = p.ref
		WHERE NOT p.premium AND p.price BETWEEN $1 AND $2
		  AND p.reported_at >= now() - make_interval(days => $3) AND m.tags ? 'addr:province'
		GROUP BY 1, 2, 3 ORDER BY 1`, mimit.MinPlausible, mimit.MaxPlausible, s.cfg.PriceMaxAgeDays)
	if err != nil {
		fail(w, r, err)
		return
	}
	provinces := map[string]map[string][2]any{}
	for rows.Next() {
		var prov, cat, avg string
		var self bool
		var n int
		if err := rows.Scan(&prov, &cat, &self, &n, &avg); err != nil {
			rows.Close()
			fail(w, r, err)
			return
		}
		k := cat + "|0"
		if self {
			k = cat + "|1"
		}
		if provinces[k] == nil {
			provinces[k] = map[string][2]any{}
		}
		provinces[k][prov] = [2]any{num(avg), n}
	}
	if err := rows.Err(); err != nil {
		fail(w, r, err)
		return
	}
	var dayS any
	if day != nil {
		dayS = day.Format("2006-01-02")
	}
	writeJSON(w, r, 200, map[string]any{"day": dayS, "max_age_days": s.cfg.PriceMaxAgeDays,
		"national": national, "trend": trend, "provinces": provinces})
}
