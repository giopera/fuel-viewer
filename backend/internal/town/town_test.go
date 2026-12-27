package town_test

import (
	"context"
	"net/url"
	"os"
	"slices"
	"testing"

	"github.com/giopera/fuel-viewer/backend/internal/config"
	"github.com/giopera/fuel-viewer/backend/internal/conflate"
	"github.com/giopera/fuel-viewer/backend/internal/db"
	"github.com/giopera/fuel-viewer/backend/internal/mimit"
	"github.com/giopera/fuel-viewer/backend/internal/pyval"
	"github.com/giopera/fuel-viewer/backend/internal/town"
)

func TestNames(t *testing.T) {
	if a, b := town.Norm("Reggio nell'Emilia"), town.Norm("REGGIO NELL EMILIA"); a != b || a != "reggionellemilia" {
		t.Fatal(a, b)
	}
	if n := town.Norm("Forlì"); n != "forli" {
		t.Fatal(n)
	}
	for _, c := range []struct {
		tags pyval.Tags
		want []string
	}{
		{pyval.Tags{"name": "Bolzano - Bozen", "name:de": "Bozen"}, []string{"bolzano", "bozen"}},
		{pyval.Tags{"name": "Corigliano-Rossano"}, []string{"rossano", "coriglianorossano"}},
		{pyval.Tags{"name": "Trieste", "official_name": "Comune di Trieste"}, []string{"trieste"}},
		{pyval.Tags{"name": "Città di Castello"}, []string{"cittadicastello"}},
	} {
		got := town.Names(c.tags)
		for _, w := range c.want {
			if !slices.Contains(got, w) {
				t.Errorf("%v: %v lacks %s", c.tags, got, w)
			}
		}
	}
}

// A made-up feed with two square towns 100 km apart, against a real PostGIS.
func TestRun(t *testing.T) {
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("needs DATABASE_URL")
	}
	ctx := context.Background()
	t.Setenv("OSM_TOWN_FEED_NAME", "town_test")
	cfg := config.Load()
	setup, err := db.Connect(ctx, cfg.DatabaseURL, 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	_, err = setup.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS postgis; DROP SCHEMA IF EXISTS town_test CASCADE; CREATE SCHEMA town_test;
		CREATE SCHEMA IF NOT EXISTS osm_feeds; DROP TABLE IF EXISTS osm_feeds.town_test;
		CREATE TABLE osm_feeds.town_test (osm_type text, osm_id bigint, tags jsonb, area geometry);
		INSERT INTO osm_feeds.town_test VALUES
			('r', 1, '{"name": "Milano"}', ST_MakeEnvelope(9.0, 45.4, 9.3, 45.6, 4326)),
			('r', 2, '{"name": "Brescia"}', ST_MakeEnvelope(10.1, 45.4, 10.3, 45.6, 4326)),
			('r', 3, '{"name": "Senza Area"}', NULL)`)
	if err != nil {
		t.Fatal(err)
	}
	defer setup.Close()
	defer setup.Exec(ctx, "DROP TABLE osm_feeds.town_test; DROP SCHEMA town_test CASCADE")
	u, err := url.Parse(cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", "town_test,public")
	u.RawQuery = q.Encode()
	pool, err := db.Connect(ctx, u.String(), 4, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := func(ref, city, brand string, lon, lat float64) mimit.Station {
		return mimit.Station{Ref: ref, Lon: lon, Lat: lat, HasGeom: true, Tags: map[string]any{"addr:city": city, "brand": brand, "ref:mise": ref}}
	}
	stations := []mimit.Station{
		st("1", "Milano", "Eni", 9.19, 45.464),
		st("2", "Brescia", "Eni", 9.20, 45.464),      // in Milan, nothing there
		st("3", "Brescia", "Q8", 9.21, 45.464),       // in Milan, but OSM has a Q8 there
		st("4", "Brescia", "Q8", 9.22, 45.464),       // in Milan, OSM has its id in Brescia
		st("5", "Brescia", "Esso", 9.23, 45.464),     // in Milan, another brand 30 m away
		st("6", "Brescia", "Esso", 10.305, 45.5),     // 400 m outside its town
		st("7", "Senza Area", "Esso", 9.24, 45.464),  // border not known
		st("8", "Mai Esistita", "Esso", 9.25, 45.46), // town not known
	}
	prices := []mimit.Price{{Ref: "1", Fuel: "Benzina", Self: true, Price: 1.8, Category: "benzina"}}
	if _, err := mimit.Store(ctx, cfg, pool, "2026-12-20", stations, "2026-12-20", prices, true); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE osm_station (osm_type char(1), osm_id bigint, version integer, geom geometry(Point, 4326), tags jsonb);
		INSERT INTO osm_station VALUES
			('n', 3, 1, ST_SetSRID(ST_MakePoint(9.2105, 45.464), 4326), '{"amenity": "fuel", "brand": "Q8"}'),
			('n', 4, 1, ST_SetSRID(ST_MakePoint(10.2, 45.5), 4326), '{"amenity": "fuel", "brand": "Q8", "ref:mise": "4"}'),
			('n', 5, 1, ST_SetSRID(ST_MakePoint(9.2304, 45.464), 4326), '{"amenity": "fuel", "brand": "Eni"}')`); err != nil {
		t.Fatal(err)
	}

	n, err := town.Run(ctx, cfg, pool)
	if err != nil || n != 6 {
		t.Fatal(n, err)
	}
	if dirty, _ := db.GetMap(ctx, pool, "conflation.dirty"); dirty["source"] != "towns" {
		t.Fatal(dirty)
	}
	check := func(want map[string]bool, types map[string]string) {
		t.Helper()
		if _, err := conflate.Run(ctx, cfg, pool); err != nil {
			t.Fatal(err)
		}
		for ref, w := range want {
			var doubt bool
			var mtype string
			var d *float32
			if err := pool.QueryRow(ctx, "SELECT position_doubt, match_type, town_distance_m FROM result WHERE mimit_ref = $1", ref).Scan(&doubt, &mtype, &d); err != nil {
				t.Fatal(ref, err)
			}
			if doubt != w {
				t.Errorf("station %s: doubt %v, want %v (%v m)", ref, doubt, w, d)
			}
			if types[ref] != "" && mtype != types[ref] {
				t.Errorf("station %s: %s, want %s", ref, mtype, types[ref])
			}
		}
	}
	check(map[string]bool{"1": false, "2": true, "3": false, "4": true, "5": true, "6": false, "7": false, "8": false},
		map[string]string{"2": "mimit_only", "3": "near", "4": "ref", "5": "mimit_only"})

	// Checking again changes nothing.
	if err := db.DeleteState(ctx, pool, "conflation.dirty"); err != nil {
		t.Fatal(err)
	}
	if _, err := town.Run(ctx, cfg, pool); err != nil {
		t.Fatal(err)
	}
	if dirty, _ := db.GetMap(ctx, pool, "conflation.dirty"); len(dirty) != 0 {
		t.Fatal(dirty)
	}
	// A corrected position is not judged by the old distance.
	stations[1].Lon = 10.2
	if _, err := mimit.Store(ctx, cfg, pool, "2026-12-21", stations, "2026-12-21", prices, true); err != nil {
		t.Fatal(err)
	}
	check(map[string]bool{"2": false, "5": true}, nil)
}
