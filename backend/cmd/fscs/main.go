// Command fscs runs the FSCS backend (Fuel Stations Completeness Status):
// the HTTP API and the worker.
//
//	fscs serve                          HTTP API on LISTEN_ADDR (default :8000)
//	fscs worker [--once]                job loop: MIMIT import, comparison, export
//	fscs worker mimit                   download and import the MIMIT files now
//	fscs worker osm-feed                register the OSM feed again and show its state
//	fscs worker streets                 look up the street names now
//	fscs worker towns                   check the MIMIT positions against the municipal borders now
//	fscs worker conflate|export         rebuild the comparison / write a PBF snapshot now
//	fscs import STATIONS.csv PRICES.csv import local copies of the MIMIT files
//	fscs healthcheck                    exit 0 if the local API answers /healthz
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/giopera/fuel-viewer/backend/internal/api"
	"github.com/giopera/fuel-viewer/backend/internal/config"
	"github.com/giopera/fuel-viewer/backend/internal/conflate"
	"github.com/giopera/fuel-viewer/backend/internal/db"
	"github.com/giopera/fuel-viewer/backend/internal/export"
	"github.com/giopera/fuel-viewer/backend/internal/mimit"
	"github.com/giopera/fuel-viewer/backend/internal/osmfeed"
	"github.com/giopera/fuel-viewer/backend/internal/street"
	"github.com/giopera/fuel-viewer/backend/internal/town"
	"github.com/giopera/fuel-viewer/backend/internal/worker"
)

const usage = `usage: fscs serve | fscs worker [--once] [loop|mimit|osm-feed|streets|towns|conflate|export] | fscs import STATIONS.csv PRICES.csv | fscs healthcheck`

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
	args := os.Args[1:]
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	var err error
	switch args[0] {
	case "serve", "api":
		err = serve(ctx)
	case "worker":
		err = runWorker(ctx, args[1:])
	case "import":
		err = importFiles(ctx, args[1:])
	case "healthcheck":
		err = healthcheck()
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func serve(ctx context.Context) error {
	cfg := config.Load()
	// Create/upgrade the schema before serving (waits for the database).
	pool, err := db.Connect(ctx, poolURL(cfg.DatabaseURL), 10, 0)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           api.New(cfg, pool),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	slog.Info("API listening", "addr", cfg.ListenAddr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// poolURL adds a short connect timeout for the API (a down database answers 503 quickly).
func poolURL(u string) string {
	if strings.Contains(u, "connect_timeout") {
		return u
	}
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	if strings.HasPrefix(u, "postgres://") || strings.HasPrefix(u, "postgresql://") {
		return u + sep + "connect_timeout=5"
	}
	return u + " connect_timeout=5"
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func runWorker(ctx context.Context, args []string) error {
	once := false
	cmd := "loop"
	for _, a := range args {
		switch a {
		case "--once":
			once = true
		case "loop", "mimit", "osm-feed", "streets", "towns", "conflate", "export":
			cmd = a
		default:
			return fmt.Errorf("unknown worker argument %q\n%s", a, usage)
		}
	}
	cfg := config.Load()
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return err
	}
	pool, err := db.Connect(ctx, cfg.DatabaseURL, 4, 0)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}
	switch cmd {
	case "mimit":
		_, err = mimit.Run(ctx, cfg, pool, true)
		return err
	case "streets":
		n, err := street.Run(ctx, cfg, pool)
		fmt.Println(n, "stations looked up")
		return err
	case "towns":
		if _, err := osmfeed.RegisterTowns(ctx, cfg); err != nil {
			return err
		}
		ready, err := osmfeed.TownsReady(ctx, cfg, pool)
		if err != nil || !ready {
			fmt.Println("municipal borders ready:", ready)
			return err
		}
		n, err := town.Run(ctx, cfg, pool)
		fmt.Println(n, "stations checked")
		return err
	case "osm-feed":
		sub, err := osmfeed.Register(ctx, cfg)
		if err != nil {
			return err
		}
		printJSON(sub)
		if _, err := osmfeed.EnsureView(ctx, cfg, pool); err != nil {
			return err
		}
		st, err := osmfeed.Sync(ctx, cfg, pool)
		fmt.Println(st)
		return err
	case "conflate":
		stats, err := conflate.Run(ctx, cfg, pool)
		if err == nil {
			printJSON(stats)
		}
		return err
	case "export":
		path, err := export.Run(ctx, cfg, pool)
		if err == nil {
			fmt.Println(path)
		}
		return err
	}
	worker.New(cfg, pool).Loop(ctx, once)
	return nil
}

func healthcheck() error {
	addr := config.Load().ListenAddr
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get("http://" + addr + "/healthz")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("healthz: HTTP %d", resp.StatusCode)
	}
	return nil
}

// importFiles imports local copies of the two MIMIT files (for tests, or to
// load an archived day).
func importFiles(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("%s", usage)
	}
	cfg := config.Load()
	pool, err := db.Connect(ctx, cfg.DatabaseURL, 4, 0)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}
	sf, err := os.Open(args[0])
	if err != nil {
		return err
	}
	defer sf.Close()
	pf, err := os.Open(args[1])
	if err != nil {
		return err
	}
	defer pf.Close()
	sExt, stations, err := mimit.ParseStations(sf)
	if err != nil {
		return err
	}
	pExt, prices, err := mimit.ParsePrices(pf)
	if err != nil {
		return err
	}
	_, err = mimit.Store(ctx, cfg, pool, sExt, stations, pExt, prices, true)
	return err
}
