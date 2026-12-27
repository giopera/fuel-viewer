// Package town checks each MIMIT position against the town in the station's
// address.
//
// The operators enter the coordinates by hand, and some put the station in
// another city: a station in Brescia on Piazza del Duomo in Milan. The OSM
// updater keeps the municipal borders (feed OSM_TOWN_FEED_NAME, with areas),
// so a position well outside the border of its own town can be told apart.
//
// The result is a distance per station in town_check: 0 inside the border,
// metres to the border outside it. A town that OSM does not know under that
// name (merged municipalities still used by MIMIT) is not checked.
package town

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/unicode/norm"

	"github.com/giopera/fuel-viewer/backend/internal/config"
	"github.com/giopera/fuel-viewer/backend/internal/db"
	"github.com/giopera/fuel-viewer/backend/internal/pyval"
)

// Norm reduces a town name to its letters and digits, without accents:
// "Reggio nell'Emilia" and "REGGIO NELL EMILIA" are the same.
func Norm(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(norm.NFKD.String(name)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// nameKeys are the OSM tags that can hold the name MIMIT uses.
var nameKeys = []string{"name", "name:it", "name:de", "name:fr", "name:sl", "alt_name", "old_name", "official_name", "short_name"}

// Names gives the normalised names of a municipality: every name tag, and the
// parts of a double one ("Bolzano - Bozen", "Corigliano-Rossano").
func Names(tags pyval.Tags) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if n := Norm(s); n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, k := range nameKeys {
		v, _ := tags[k].(string)
		for _, s := range strings.Split(v, ";") {
			s = strings.TrimPrefix(strings.TrimSpace(s), "Comune di ")
			add(s)
			for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '-' || r == '–' }) {
				add(part)
			}
		}
	}
	return out
}

// Run measures every station and stores the distances. The comparison is
// marked for a rebuild when one of them changed. It returns the number of
// stations checked.
func Run(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool) (int, error) {
	t0 := time.Now()
	feed := pgx.Identifier{"osm_feeds", cfg.OSMTownFeedName}.Sanitize()
	byName := map[string][]int64{}
	var id int64
	var raw []byte
	rows, err := pool.Query(ctx, "SELECT osm_id, tags FROM "+feed+" WHERE osm_type = 'r' AND area IS NOT NULL")
	if err != nil {
		return 0, err
	}
	if _, err := pgx.ForEachRow(rows, []any{&id, &raw}, func() error {
		tags, err := pyval.DecodeTags(raw)
		if err != nil {
			return err
		}
		for _, n := range Names(tags) {
			byName[n] = append(byName[n], id)
		}
		return nil
	}); err != nil {
		return 0, err
	}

	// One pair per station and municipality with that name: a few names exist
	// twice, and the nearest one counts.
	var pairs [][]any
	stations := 0
	var ref, city string
	rows, err = pool.Query(ctx, "SELECT ref, tags->>'addr:city' FROM mimit_station WHERE geom IS NOT NULL AND tags ? 'addr:city'")
	if err != nil {
		return 0, err
	}
	if _, err := pgx.ForEachRow(rows, []any{&ref, &city}, func() error {
		ids := byName[Norm(city)]
		if len(ids) > 0 {
			stations++
		}
		for _, id := range ids {
			pairs = append(pairs, []any{ref, id})
		}
		return nil
	}); err != nil {
		return 0, err
	}

	var changed int64
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "CREATE TEMP TABLE town_in (ref text, osm_id bigint) ON COMMIT DROP"); err != nil {
			return err
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"town_in"}, []string{"ref", "osm_id"}, pgx.CopyFromRows(pairs)); err != nil {
			return err
		}
		// Copies of the borders, so that each is read once. The distance on the
		// spheroid is slow: only for the few stations outside.
		for _, q := range []string{
			`CREATE TEMP TABLE town_area ON COMMIT DROP AS
				SELECT osm_id, CASE WHEN ST_IsValid(area) THEN area ELSE ST_MakeValid(area) END AS area
				FROM ` + feed + ` WHERE osm_type = 'r' AND osm_id IN (SELECT osm_id FROM town_in)`,
			"CREATE INDEX ON town_area (osm_id)",
			"ANALYZE town_in", "ANALYZE town_area",
			`CREATE TEMP TABLE town_out ON COMMIT DROP AS
				SELECT i.ref, m.geom, m.tags->>'addr:city' AS city, i.osm_id, ST_Covers(a.area, m.geom) AS inside
				FROM town_in i JOIN mimit_station m ON m.ref = i.ref JOIN town_area a ON a.osm_id = i.osm_id
				WHERE m.geom IS NOT NULL`,
			`CREATE TEMP TABLE town_new ON COMMIT DROP AS
				SELECT o.ref, o.geom, o.city,
				       min(CASE WHEN o.inside THEN 0 ELSE ST_Distance(o.geom::geography, a.area::geography) END)::real AS distance_m
				FROM town_out o JOIN town_area a ON a.osm_id = o.osm_id GROUP BY 1, 2, 3`,
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, "DELETE FROM town_check c WHERE NOT EXISTS (SELECT 1 FROM town_new n WHERE n.ref = c.ref)")
		if err != nil {
			return err
		}
		changed = tag.RowsAffected()
		tag, err = tx.Exec(ctx, `INSERT INTO town_check AS c (ref, geom, city, distance_m)
			SELECT ref, geom, city, distance_m FROM town_new
			ON CONFLICT (ref) DO UPDATE SET geom = EXCLUDED.geom, city = EXCLUDED.city, distance_m = EXCLUDED.distance_m
			WHERE NOT (c.geom ~= EXCLUDED.geom) OR c.city <> EXCLUDED.city OR abs(c.distance_m - EXCLUDED.distance_m) > 1`)
		if err != nil {
			return err
		}
		changed += tag.RowsAffected()
		if err := db.SetState(ctx, tx, "towns", map[string]any{"stations": stations, "changed": changed, "at": pyval.IsoNow()}); err != nil {
			return err
		}
		if changed > 0 {
			return db.MarkDirty(ctx, tx, "towns")
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	slog.Info("positions checked against the towns", "stations", stations, "changed", changed, "took", time.Since(t0).Round(time.Millisecond))
	return stations, nil
}
