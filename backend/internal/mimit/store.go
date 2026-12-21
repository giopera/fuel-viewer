package mimit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/giopera/fuel-viewer/backend/internal/config"
	"github.com/giopera/fuel-viewer/backend/internal/db"
	"github.com/giopera/fuel-viewer/backend/internal/netx"
	"github.com/giopera/fuel-viewer/backend/internal/pyval"
	"github.com/giopera/fuel-viewer/backend/internal/street"
)

// Prices outside this range (euro per litre or kg) are typing errors: they
// are stored but left out of the statistics.
const (
	MinPlausible = 0.3
	MaxPlausible = 5.0
)

func fetch(ctx context.Context, cfg *config.Config, url string) ([]byte, error) {
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * 10 * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			return nil, err
		}
		resp, err := netx.Client(cfg.UserAgent, 5*time.Minute).Do(req)
		if err != nil {
			last = err
			continue
		}
		if err := netx.Check(resp); err != nil {
			last = err
			continue
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			last = err
			continue
		}
		return b, nil
	}
	return nil, fmt.Errorf("%s: %w", url, last)
}

// Run downloads both files and imports them when the extraction is new (or
// force). It returns true when something was imported.
func Run(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, force bool) (bool, error) {
	state, err := db.GetMap(ctx, pool, "mimit")
	if err != nil {
		return false, err
	}
	sdata, err := fetch(ctx, cfg, cfg.MIMITStationsURL)
	if err != nil {
		return false, err
	}
	pdata, err := fetch(ctx, cfg, cfg.MIMITPricesURL)
	if err != nil {
		return false, err
	}
	sExt, stations, err := ParseStations(bytes.NewReader(sdata))
	if err != nil {
		return false, fmt.Errorf("stations: %w", err)
	}
	pExt, prices, err := ParsePrices(bytes.NewReader(pdata))
	if err != nil {
		return false, fmt.Errorf("prices: %w", err)
	}
	if !force && state["stations_extraction"] == sExt && state["prices_extraction"] == pExt && sExt != "" {
		return false, nil // nothing new
	}
	return Store(ctx, cfg, pool, sExt, stations, pExt, prices, force)
}

// Store replaces the station list and the current prices, and adds the new
// prices to the history. A station list much smaller than the previous one is
// treated as a broken extraction and kept out (unless force).
func Store(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, sExt string, stations []Station,
	pExt string, prices []Price, force bool) (bool, error) {
	state, err := db.GetMap(ctx, pool, "mimit")
	if err != nil {
		return false, err
	}
	prev, _ := pyval.Float(state["stations"])
	if len(stations) == 0 || len(prices) == 0 {
		return false, fmt.Errorf("MIMIT extraction %s/%s is empty (%d stations, %d prices)", sExt, pExt, len(stations), len(prices))
	}
	if prev > 0 && float64(len(stations)) < prev*cfg.MIMITMinRatio && !force {
		slog.Warn("MIMIT station list looks incomplete; keeping old data", "extraction", sExt, "count", len(stations), "previous", prev)
		err := db.SetState(ctx, pool, "mimit.warning", map[string]any{
			"extraction": sExt, "count": len(stations), "previous": int(prev),
			"message": "new MIMIT station list looks incomplete, previous one kept", "at": pyval.IsoNow(),
		})
		return false, err
	}

	byRef := map[string][]Price{}
	for _, p := range prices {
		byRef[p.Ref] = append(byRef[p.Ref], p)
	}
	near, err := street.Cached(ctx, pool)
	if err != nil {
		return false, err
	}
	seen := map[string]bool{}
	ssrc := make([][]any, 0, len(stations))
	noGeom := 0
	for _, s := range stations {
		if seen[s.Ref] {
			continue
		}
		seen[s.Ref] = true
		FuelTags(s.Tags, byRef[s.Ref])
		street.Apply(s.Tags, near[s.Ref])
		b, err := json.Marshal(s.Tags)
		if err != nil {
			return false, err
		}
		var lon, lat *float64
		if s.HasGeom {
			lon, lat = &s.Lon, &s.Lat
		} else {
			noGeom++
		}
		ssrc = append(ssrc, []any{s.Ref, lon, lat, string(b)})
	}
	pseen := map[[3]any]bool{}
	psrc := make([][]any, 0, len(prices))
	for _, p := range prices {
		k := [3]any{p.Ref, p.Fuel, p.Self}
		if pseen[k] {
			continue
		}
		pseen[k] = true
		psrc = append(psrc, []any{p.Ref, p.Fuel, p.Self, p.Category, p.Premium, p.Price, p.ReportedAt})
	}

	day := pExt
	if day == "" {
		day = time.Now().In(rome).Format("2006-01-02")
	}
	var removed, added int64
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `CREATE TEMP TABLE station_in (ref text PRIMARY KEY, lon float8, lat float8, tags jsonb)
			ON COMMIT DROP`); err != nil {
			return err
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"station_in"}, []string{"ref", "lon", "lat", "tags"}, pgx.CopyFromRows(ssrc)); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "DELETE FROM mimit_station p WHERE NOT EXISTS (SELECT 1 FROM station_in i WHERE i.ref = p.ref)")
		if err != nil {
			return err
		}
		removed = tag.RowsAffected()
		if _, err := tx.Exec(ctx, `
			INSERT INTO mimit_station (ref, geom, tags, extraction, first_seen, last_seen)
			SELECT ref, CASE WHEN lon IS NOT NULL THEN ST_SetSRID(ST_MakePoint(lon, lat), 4326) END, tags, $1, now(), now()
			FROM station_in
			ON CONFLICT (ref) DO UPDATE SET geom = EXCLUDED.geom, tags = EXCLUDED.tags,
				extraction = EXCLUDED.extraction, last_seen = now()`, sExt); err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, "DELETE FROM price"); err != nil {
			return err
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"price"},
			[]string{"ref", "fuel", "is_self", "category", "premium", "price", "reported_at"}, pgx.CopyFromRows(psrc)); err != nil {
			return err
		}
		tag, err = tx.Exec(ctx, `INSERT INTO price_history (ref, fuel, is_self, reported_at, price)
			SELECT ref, fuel, is_self, reported_at, price FROM price WHERE reported_at IS NOT NULL
			ON CONFLICT DO NOTHING`)
		if err != nil {
			return err
		}
		added = tag.RowsAffected()
		// National statistics of the plain products, recent prices only.
		if _, err := tx.Exec(ctx, `
			INSERT INTO price_daily (day, category, is_self, n, avg, median, p10, p90)
			SELECT $1::date, category, is_self, count(*), avg(price),
			       percentile_cont(0.5) WITHIN GROUP (ORDER BY price),
			       percentile_cont(0.1) WITHIN GROUP (ORDER BY price),
			       percentile_cont(0.9) WITHIN GROUP (ORDER BY price)
			FROM price
			WHERE NOT premium AND price BETWEEN $2 AND $3
			  AND reported_at >= $1::date - make_interval(days => $4)
			GROUP BY category, is_self
			ON CONFLICT (day, category, is_self) DO UPDATE SET n = EXCLUDED.n, avg = EXCLUDED.avg,
				median = EXCLUDED.median, p10 = EXCLUDED.p10, p90 = EXCLUDED.p90`,
			day, MinPlausible, MaxPlausible, cfg.PriceMaxAgeDays); err != nil {
			return err
		}
		st := map[string]any{}
		for k, v := range state {
			st[k] = v
		}
		st["stations_extraction"], st["prices_extraction"] = sExt, pExt
		st["stations"], st["prices"], st["removed"], st["no_position"] = len(seen), len(psrc), removed, noGeom
		st["history_added"], st["imported_at"] = added, pyval.IsoNow()
		if err := db.SetState(ctx, tx, "mimit", st); err != nil {
			return err
		}
		if err := db.DeleteState(ctx, tx, "mimit.warning"); err != nil {
			return err
		}
		if err := db.SetState(ctx, tx, "prices.generation", pyval.Epoch()); err != nil {
			return err
		}
		return db.MarkDirty(ctx, tx, "mimit")
	})
	if err != nil {
		return false, err
	}
	slog.Info("imported MIMIT data", "stations_extraction", sExt, "prices_extraction", pExt,
		"stations", len(seen), "without_position", noGeom, "prices", len(psrc), "new_history", added, "removed", removed)
	return true, nil
}
