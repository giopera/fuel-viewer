-- FSCS schema. Idempotent: safe to run at every start. With the OSM updater's
-- database the tables go to the schema named like the login role (`fscs`).

-- Small key/value store for pipeline checkpoints. Updated in the same
-- transaction as the data it describes, so a crash never desynchronises them.
CREATE TABLE IF NOT EXISTS kv_state (
    key        text PRIMARY KEY,
    value      jsonb NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- One row per active MIMIT fuel station (anagrafica_impianti_attivi.csv),
-- ref = idImpianto. Stations without valid coordinates are kept with
-- geom NULL: they have prices but cannot be compared with OSM.
CREATE TABLE IF NOT EXISTS mimit_station (
    ref        text PRIMARY KEY,
    geom       geometry(Point, 4326),
    tags       jsonb NOT NULL,
    extraction text NOT NULL,
    first_seen timestamptz NOT NULL DEFAULT now(),
    last_seen  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS mimit_station_geom_idx ON mimit_station USING gist (geom);

-- Current prices (prezzo_alle_8.csv): one row per station, product and
-- service mode. fuel is the MIMIT product name (descCarburante); category
-- groups the products (benzina, gasolio, gpl, metano, gnl, hvo) and premium
-- marks the special products of a category ("Blue Super", "Hi-Q Diesel").
CREATE TABLE IF NOT EXISTS price (
    ref         text NOT NULL,
    fuel        text NOT NULL,
    is_self     boolean NOT NULL,
    category    text NOT NULL,
    premium     boolean NOT NULL,
    price       numeric(6, 3) NOT NULL,
    reported_at timestamptz,
    PRIMARY KEY (ref, fuel, is_self)
);
CREATE INDEX IF NOT EXISTS price_category_idx ON price (category, is_self);

-- Every price ever reported (a row per change: same key and report time are
-- stored once), for the history chart of each station.
CREATE TABLE IF NOT EXISTS price_history (
    ref         text NOT NULL,
    fuel        text NOT NULL,
    is_self     boolean NOT NULL,
    reported_at timestamptz NOT NULL,
    price       numeric(6, 3) NOT NULL,
    PRIMARY KEY (ref, fuel, is_self, reported_at)
);

-- National daily statistics per category and service mode, one row per
-- extraction day (for the trend chart).
CREATE TABLE IF NOT EXISTS price_daily (
    day      date NOT NULL,
    category text NOT NULL,
    is_self  boolean NOT NULL,
    n        integer NOT NULL,
    avg      numeric(6, 3) NOT NULL,
    median   numeric(6, 3) NOT NULL,
    p10      numeric(6, 3) NOT NULL,
    p90      numeric(6, 3) NOT NULL,
    PRIMARY KEY (day, category, is_self)
);

-- OSM fuel stations: the view osm_station over the OSM updater's feed
-- (osm_feeds.<name>) is created by osmfeed.EnsureView once the feed exists.

-- Conflation output. Rebuilt atomically (DELETE + INSERT in one transaction),
-- so readers always see one complete generation.
CREATE TABLE IF NOT EXISTS result (
    id          text PRIMARY KEY,
    match_type  text NOT NULL,
    tag_status  text,
    ambiguous   boolean NOT NULL DEFAULT false,
    geom        geometry(Point, 4326) NOT NULL,
    mimit_ref   text,
    mimit_geom  geometry(Point, 4326),
    mimit_tags  jsonb,
    osm_type    char(1),
    osm_id      bigint,
    osm_version integer,
    osm_geom    geometry(Point, 4326),
    osm_tags    jsonb,
    distance_m  real,
    score       real,
    diff        jsonb,
    candidates  jsonb,
    generation  integer NOT NULL
);
-- position_doubt: the MIMIT position is well outside the town of the address
-- (town_distance_m from its border) and no OSM station confirms it.
ALTER TABLE result ADD COLUMN IF NOT EXISTS position_doubt boolean NOT NULL DEFAULT false;
ALTER TABLE result ADD COLUMN IF NOT EXISTS town_distance_m real;
CREATE INDEX IF NOT EXISTS result_geom_idx ON result USING gist (geom);
CREATE INDEX IF NOT EXISTS result_type_idx ON result (match_type);
CREATE INDEX IF NOT EXISTS result_tag_idx ON result (tag_status);
CREATE INDEX IF NOT EXISTS result_ref_idx ON result (mimit_ref);

-- Names of the OSM streets near each MIMIT station (from the OSM updater's
-- POST /v1/nearby), to complete street names that lack their DUG.
-- candidates: [{"name": "Via Roma", "d": 12.5}, ...], nearest first.
CREATE TABLE IF NOT EXISTS street_lookup (
    ref               text PRIMARY KEY,
    geom              geometry(Point, 4326) NOT NULL,
    candidates        jsonb NOT NULL,
    extract_timestamp timestamptz,
    checked_at        timestamptz NOT NULL DEFAULT now()
);

-- Distance of each MIMIT position from the border of the town in its address
-- (0 inside), written by package town. Rows for another position or town than
-- the station has now are ignored until the next check.
CREATE TABLE IF NOT EXISTS town_check (
    ref        text PRIMARY KEY,
    geom       geometry(Point, 4326) NOT NULL,
    city       text NOT NULL,
    distance_m real NOT NULL
);
