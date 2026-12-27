package conflate

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/giopera/fuel-viewer/backend/internal/config"
	"github.com/giopera/fuel-viewer/backend/internal/db"
	"github.com/giopera/fuel-viewer/backend/internal/pyval"
)

type mimitRow struct {
	lon, lat float64
	tags     Tags
	townDist *float64 // metres outside the town of the address (0 inside), nil if not known
}

type osmRow struct {
	version  *int32
	lon, lat float64
	tags     Tags
}

// haversine gives the distance in metres between two points.
func haversine(lon1, lat1, lon2, lat2 float64) float64 {
	const r = 6371008.8
	p1, p2 := lat1*math.Pi/180, lat2*math.Pi/180
	dp, dl := p2-p1, (lon2-lon1)*math.Pi/180
	a := math.Sin(dp/2)*math.Sin(dp/2) + math.Cos(p1)*math.Cos(p2)*math.Sin(dl/2)*math.Sin(dl/2)
	return 2 * r * math.Asin(math.Sqrt(a))
}

// pyFloat is written like Python's json.dumps writes a float (29.0, not 29),
// so the stored JSON stays identical to what the Python version wrote.
type pyFloat float64

func (f pyFloat) MarshalJSON() ([]byte, error) { return []byte(pyval.FormatFloat(float64(f))), nil }

// candJSON is one alternative OSM object, as stored in result.candidates.
type candJSON struct {
	OSMType   string  `json:"osm_type"`
	OSMID     int64   `json:"osm_id"`
	Lon       pyFloat `json:"lon"`
	Lat       pyFloat `json:"lat"`
	Brand     any     `json:"brand"`
	DistanceM pyFloat `json:"distance_m"`
	Score     pyFloat `json:"score"`
	Taken     *bool   `json:"taken,omitempty"`
}

type outRow struct {
	id, mtype   string
	tagStatus   *string
	ambiguous   bool
	lon, lat    float64
	mimitRef    *string
	plon, plat  *float64
	ptags       Tags
	okey        *OSMKey
	version     *int32
	olon, olat  *float64
	otags       Tags
	dist, score *float64
	diff        Diff
	cands       []candJSON
	doubt       bool
	townDist    *float64
}

// Stats is the summary stored in kv_state["conflation"].
type Stats map[string]any

func jsonOrNil(v any, isNil bool) any {
	if isNil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// Run rebuilds the result table in one transaction.
func Run(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool) (Stats, error) {
	t0 := time.Now()
	dirty, err := db.GetMap(ctx, pool, "conflation.dirty")
	if err != nil {
		return nil, err
	}
	osmState, err := db.GetMap(ctx, pool, "osm")
	if err != nil {
		return nil, err
	}
	osmTS := osmState["timestamp"] // OSM data this run reflects

	mimit := map[string]mimitRow{}
	rows, err := pool.Query(ctx, `SELECT m.ref, ST_X(m.geom), ST_Y(m.geom), m.tags, t.distance_m::float8
		FROM mimit_station m LEFT JOIN town_check t ON t.ref = m.ref AND t.geom ~= m.geom AND t.city = m.tags->>'addr:city'
		WHERE m.geom IS NOT NULL ORDER BY m.ref`)
	if err != nil {
		return nil, err
	}
	var mimitOrder []string
	for rows.Next() {
		var ref string
		var r mimitRow
		var raw []byte
		if err := rows.Scan(&ref, &r.lon, &r.lat, &raw, &r.townDist); err != nil {
			rows.Close()
			return nil, err
		}
		if r.tags, err = pyval.DecodeTags(raw); err != nil {
			rows.Close()
			return nil, err
		}
		if r.tags == nil {
			r.tags = Tags{}
		}
		mimit[ref] = r
		mimitOrder = append(mimitOrder, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	osm := map[OSMKey]osmRow{}
	var osmOrder []OSMKey
	byRefOSM := map[string][]OSMKey{} // ref:mise on OSM -> objects
	rows, err = pool.Query(ctx, "SELECT osm_type::text, osm_id, version, ST_X(geom), ST_Y(geom), tags FROM osm_station ORDER BY osm_type, osm_id")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k OSMKey
		var r osmRow
		var raw []byte
		if err := rows.Scan(&k.Type, &k.ID, &r.version, &r.lon, &r.lat, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		if r.tags, err = pyval.DecodeTags(raw); err != nil {
			rows.Close()
			return nil, err
		}
		if r.tags == nil {
			r.tags = Tags{}
		}
		osm[k] = r
		osmOrder = append(osmOrder, k)
		for id := range RefIDs(r.tags[RefKey]) {
			byRefOSM[id] = append(byRefOSM[id], k)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Candidates: every OSM object within MatchRadiusM, plus the objects
	// carrying the station's ref:mise at any distance (the MIMIT positions
	// are entered by the operators and can be far off).
	deg := cfg.MatchRadiusM / 111_320 * 1.6 // bbox prefilter, generous for longitude at 47°N
	rows, err = pool.Query(ctx, `
		SELECT p.ref, o.osm_type::text, o.osm_id, ST_Distance(p.geom::geography, o.geom::geography) AS d
		FROM mimit_station p JOIN osm_station o ON o.geom && ST_Expand(p.geom, $1::float8)
		WHERE p.geom IS NOT NULL AND ST_DWithin(p.geom::geography, o.geom::geography, $2::float8)
		ORDER BY p.ref, o.osm_type, o.osm_id`, deg, cfg.MatchRadiusM) // ties are broken the same way every run
	if err != nil {
		return nil, err
	}
	byMIMIT := map[string][]*Cand{}
	have := map[string]map[OSMKey]bool{}
	addCand := func(ref string, k OSMKey, d float64) {
		m, o := mimit[ref], osm[k]
		isRef := RefIDs(o.tags[RefKey])[ref]
		br := BrandSimilarity(m.tags, o.tags)
		c := &Cand{MIMIT: ref, OSM: k, Dist: d, Brand: br, Ref: isRef, Score: ScorePair(d, br, isRef, cfg.MatchRadiusM)}
		byMIMIT[ref] = append(byMIMIT[ref], c)
		if have[ref] == nil {
			have[ref] = map[OSMKey]bool{}
		}
		have[ref][k] = true
	}
	for rows.Next() {
		var ref string
		var k OSMKey
		var d float64
		if err := rows.Scan(&ref, &k.Type, &k.ID, &d); err != nil {
			rows.Close()
			return nil, err
		}
		addCand(ref, k, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, ref := range mimitOrder {
		for _, k := range byRefOSM[ref] {
			if !have[ref][k] {
				m, o := mimit[ref], osm[k]
				addCand(ref, k, haversine(m.lon, m.lat, o.lon, o.lat))
			}
		}
	}
	var all []*Cand
	for _, ref := range mimitOrder {
		all = append(all, byMIMIT[ref]...)
	}

	outside := func(ref string) bool {
		d := mimit[ref].townDist
		return cfg.TownMarginM > 0 && d != nil && *d > cfg.TownMarginM
	}

	// Greedy one-to-one assignment, best score first.
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Score != all[j].Score {
			return all[i].Score > all[j].Score
		}
		return all[i].Dist < all[j].Dist
	})
	usedMIMIT := map[string]bool{}
	usedOSM := map[OSMKey]bool{}
	type matched struct {
		mtype  string
		c      *Cand
		others []*Cand
	}
	var matches []matched
	for _, c := range all {
		if usedMIMIT[c.MIMIT] || usedOSM[c.OSM] {
			continue
		}
		mtype := Classify(*c, cfg.NearRadiusM)
		if mtype == "" {
			continue
		}
		if !c.Ref && outside(c.MIMIT) && !Confirms(*c, cfg.NearRadiusM, cfg.MatchRadiusM) {
			continue // the station is probably elsewhere: this is somebody else's
		}
		var close []*Cand
		if !c.Ref {
			for _, o := range byMIMIT[c.MIMIT] {
				if o != c && !usedOSM[o.OSM] && math.Abs(o.Score-c.Score) < 0.02 && o.Dist <= math.Max(cfg.NearRadiusM, c.Dist) {
					close = append(close, o)
				}
			}
		}
		usedMIMIT[c.MIMIT] = true
		usedOSM[c.OSM] = true
		matches = append(matches, matched{mtype, c, close})
	}

	cstate, err := db.GetMap(ctx, pool, "conflation")
	if err != nil {
		return nil, err
	}
	prevGen, _ := pyval.Float(cstate["generation"])
	gen := int(prevGen) + 1

	counts := map[string]int{}
	tagCounts := map[string]int{}
	nAmbiguous, nDoubt := 0, 0
	var out []outRow

	candOf := func(o *Cand, taken *bool) candJSON {
		r := osm[o.OSM]
		var br any
		if v, ok := r.tags["brand"]; ok {
			br = v
		} else if v, ok := r.tags["name"]; ok {
			br = v
		}
		return candJSON{OSMType: o.OSM.Type, OSMID: o.OSM.ID, Lon: pyFloat(r.lon), Lat: pyFloat(r.lat),
			Brand: br, DistanceM: pyFloat(pyval.Round(o.Dist, 1)), Score: pyFloat(o.Score), Taken: taken}
	}
	add := func(r outRow) {
		if r.mimitRef != nil {
			p := mimit[*r.mimitRef]
			r.plon, r.plat, r.townDist = &p.lon, &p.lat, p.townDist
		}
		if r.okey != nil {
			o := osm[*r.okey]
			r.version, r.olon, r.olat, r.otags = o.version, &o.lon, &o.lat, o.tags
			if r.ptags != nil {
				st, diff := TagCheck(r.ptags, o.tags)
				r.tagStatus, r.diff = &st, diff
				tagCounts[st]++
			}
		}
		counts[r.mtype]++
		if r.ambiguous {
			nAmbiguous++
		}
		if r.doubt {
			nDoubt++
		}
		out = append(out, r)
	}
	ptr := func(f float64) *float64 { return &f }

	for _, m := range matches {
		c := m.c
		p := mimit[c.MIMIT]
		others := append([]*Cand(nil), m.others...)
		sort.SliceStable(others, func(i, j int) bool { return others[i].Score > others[j].Score })
		if len(others) > 5 {
			others = others[:5]
		}
		var cands []candJSON
		for _, o := range others {
			cands = append(cands, candOf(o, nil))
		}
		ref, key := c.MIMIT, c.OSM
		add(outRow{id: "mimit:" + ref, mtype: m.mtype, lon: p.lon, lat: p.lat, mimitRef: &ref, ptags: p.tags, okey: &key,
			dist: ptr(pyval.Round(c.Dist, 1)), score: ptr(c.Score), cands: cands, ambiguous: len(m.others) > 0,
			doubt: outside(ref) && !Confirms(*c, cfg.NearRadiusM, cfg.MatchRadiusM)})
	}
	for _, ref := range mimitOrder {
		if usedMIMIT[ref] {
			continue
		}
		p := mimit[ref]
		// Nearest (unassigned or not) OSM objects as a hint for mappers.
		near := append([]*Cand(nil), byMIMIT[ref]...)
		sort.SliceStable(near, func(i, j int) bool { return near[i].Dist < near[j].Dist })
		if len(near) > 3 {
			near = near[:3]
		}
		var cands []candJSON
		for _, o := range near {
			taken := usedOSM[o.OSM]
			cands = append(cands, candOf(o, &taken))
		}
		ref := ref
		add(outRow{id: "mimit:" + ref, mtype: "mimit_only", lon: p.lon, lat: p.lat, mimitRef: &ref, ptags: p.tags, cands: cands, doubt: outside(ref)})
	}
	for _, k := range osmOrder {
		if usedOSM[k] {
			continue
		}
		o := osm[k]
		k := k
		add(outRow{id: fmt.Sprintf("osm:%s%d", k.Type, k.ID), mtype: "osm_only", lon: o.lon, lat: o.lat, okey: &k})
	}

	stats := Stats{
		"generation": gen, "model": ModelVersion, "osm_timestamp": osmTS, "built_at": pyval.IsoNow(),
		"counts": counts, "tag_counts": tagCounts, "ambiguous": nAmbiguous, "position_doubt": nDoubt,
		"mimit_total": len(mimit), "osm_total": len(osm),
	}
	dirtyAt, _ := pyval.Float(dirty["at"])

	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `CREATE TEMP TABLE result_in (
			id text, match_type text, tag_status text, ambiguous boolean, lon float8, lat float8,
			mimit_ref text, plon float8, plat float8, mimit_tags jsonb, osm_type text, osm_id bigint, osm_version integer,
			olon float8, olat float8, osm_tags jsonb, distance_m real, score real, diff jsonb, candidates jsonb,
			position_doubt boolean, town_distance_m real
		) ON COMMIT DROP`); err != nil {
			return err
		}
		src := make([][]any, len(out))
		for i, r := range out {
			var ot *string
			var oid *int64
			if r.okey != nil {
				ot, oid = &r.okey.Type, &r.okey.ID
			}
			var dist, score *float32
			if r.dist != nil {
				d, s := float32(*r.dist), float32(*r.score)
				dist, score = &d, &s
			}
			var townDist *float32
			if r.townDist != nil {
				d := float32(*r.townDist)
				townDist = &d
			}
			src[i] = []any{r.id, r.mtype, r.tagStatus, r.ambiguous, r.lon, r.lat, r.mimitRef, r.plon, r.plat,
				jsonOrNil(r.ptags, r.ptags == nil), ot, oid, r.version, r.olon, r.olat,
				jsonOrNil(r.otags, r.otags == nil), dist, score,
				jsonOrNil(r.diff, r.diff == nil), jsonOrNil(r.cands, r.cands == nil),
				r.doubt, townDist}
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"result_in"}, []string{"id", "match_type", "tag_status", "ambiguous",
			"lon", "lat", "mimit_ref", "plon", "plat", "mimit_tags", "osm_type", "osm_id", "osm_version", "olon", "olat",
			"osm_tags", "distance_m", "score", "diff", "candidates",
			"position_doubt", "town_distance_m"}, pgx.CopyFromRows(src)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM result"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO result (id, match_type, tag_status, ambiguous, geom, mimit_ref, mimit_geom,
				mimit_tags, osm_type, osm_id, osm_version, osm_geom, osm_tags, distance_m, score, diff, candidates,
				position_doubt, town_distance_m, generation)
			SELECT id, match_type, tag_status, ambiguous, ST_SetSRID(ST_MakePoint(lon, lat), 4326), mimit_ref,
				CASE WHEN plon IS NOT NULL THEN ST_SetSRID(ST_MakePoint(plon, plat), 4326) END, mimit_tags,
				osm_type, osm_id, osm_version,
				CASE WHEN olon IS NOT NULL THEN ST_SetSRID(ST_MakePoint(olon, olat), 4326) END, osm_tags,
				distance_m, score, diff, candidates, position_doubt, town_distance_m, $1
			FROM result_in`, gen); err != nil {
			return err
		}
		stats["duration_s"] = pyval.Round(time.Since(t0).Seconds(), 1)
		if err := db.SetState(ctx, tx, "conflation", stats); err != nil {
			return err
		}
		// Only clear the flag if nothing changed since we read the inputs.
		_, err := tx.Exec(ctx, "DELETE FROM kv_state WHERE key = 'conflation.dirty' AND (value->>'at')::float8 <= $1", dirtyAt)
		return err
	})
	if err != nil {
		return nil, err
	}
	slog.Info("conflation done", "generation", gen, "counts", counts, "seconds", stats["duration_s"])
	return stats, nil
}
