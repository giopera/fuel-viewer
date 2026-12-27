// Package config reads the runtime configuration from environment variables.
package config

import (
	"os"
	"strconv"
	"strings"
)

type Config struct {
	DatabaseURL string
	DataDir     string

	// MIMIT open data (carburanti: prezzi praticati e anagrafica degli impianti)
	MIMITStationsURL   string
	MIMITPricesURL     string
	MIMITCheckInterval int
	// Refuse a new station list smaller than this share of the previous one.
	MIMITMinRatio float64
	// Prices reported longer ago than this are left out of the statistics
	// and shown as stale on the map.
	PriceMaxAgeDays int

	// OpenStreetMap data comes from the OSM updater (github.com/giopera/osm-updater).
	UpdaterURL           string
	UpdaterToken         string
	OSMFeedName          string
	OSMTownFeedName      string // municipal borders, to check the MIMIT positions
	FeedRegisterInterval int
	// Street names: DUG completed from the OSM streets near each station
	// (the updater's POST /v1/nearby). StreetLookup=false turns it off.
	StreetLookup        bool
	StreetRadiusM       float64
	StreetRefreshDays   int
	StreetCheckInterval int

	// Conflation
	MatchRadiusM float64
	NearRadiusM  float64
	// A MIMIT position farther than this from the border of the town in its
	// address is doubtful (0 turns the check off).
	TownMarginM         float64
	TownCheckInterval   int
	ConflateMinInterval int
	ExportsKeep         int

	// API
	CORSOrigins    string
	APIMaxFeatures int
	ListenAddr     string

	UserAgent string
}

func env(name, def string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return def
}

func envInt(name string, def int) int {
	if v, ok := os.LookupEnv(name); ok {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			panic("invalid " + name + ": " + v)
		}
		return n
	}
	return def
}

func envFloat(name string, def float64) float64 {
	if v, ok := os.LookupEnv(name); ok {
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			panic("invalid " + name + ": " + v)
		}
		return f
	}
	return def
}

func Load() *Config {
	return &Config{
		DatabaseURL: env("DATABASE_URL", "postgresql://fscs:fscs@localhost:5432/fscs"),
		DataDir:     env("DATA_DIR", "/data"),

		MIMITStationsURL:   env("MIMIT_STATIONS_URL", "https://www.mimit.gov.it/images/exportCSV/anagrafica_impianti_attivi.csv"),
		MIMITPricesURL:     env("MIMIT_PRICES_URL", "https://www.mimit.gov.it/images/exportCSV/prezzo_alle_8.csv"),
		MIMITCheckInterval: envInt("MIMIT_CHECK_INTERVAL", 3600),
		MIMITMinRatio:      envFloat("MIMIT_MIN_RATIO", 0.8),
		PriceMaxAgeDays:    envInt("PRICE_MAX_AGE_DAYS", 30),

		UpdaterURL:           env("UPDATER_URL", "http://osm-updater:8000"),
		UpdaterToken:         env("UPDATER_TOKEN", ""),
		OSMFeedName:          env("OSM_FEED_NAME", "fscs_fuel"),
		OSMTownFeedName:      env("OSM_TOWN_FEED_NAME", "fscs_towns"),
		FeedRegisterInterval: envInt("FEED_REGISTER_INTERVAL", 3600),
		StreetLookup:         env("STREET_LOOKUP", "true") == "true",
		StreetRadiusM:        envFloat("STREET_RADIUS_M", 150),
		StreetRefreshDays:    envInt("STREET_REFRESH_DAYS", 30),
		StreetCheckInterval:  envInt("STREET_CHECK_INTERVAL", 3600),

		MatchRadiusM:        envFloat("MATCH_RADIUS_M", 250),
		NearRadiusM:         envFloat("NEAR_RADIUS_M", 75),
		TownMarginM:         envFloat("TOWN_MARGIN_M", 1000),
		TownCheckInterval:   envInt("TOWN_CHECK_INTERVAL", 86400),
		ConflateMinInterval: envInt("CONFLATE_MIN_INTERVAL", 180),
		ExportsKeep:         envInt("EXPORTS_KEEP", 14),

		CORSOrigins:    env("CORS_ORIGINS", "https://fuel.giope.re,https://giopera.github.io,http://localhost:5173,http://localhost:8000"),
		APIMaxFeatures: envInt("API_MAX_FEATURES", 4000),
		ListenAddr:     env("LISTEN_ADDR", ":8000"),

		UserAgent: env("USER_AGENT", "fuel-viewer/0.1 (+https://github.com/giopera/fuel-viewer)"),
	}
}
