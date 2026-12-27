# FSCS · Fuel Stations Completeness Status

Sister project of [CSCS](https://github.com/giopera/pun-viewer) (charging stations), for fuel.
It matches the fuel stations of the Ministero delle Imprese e del Made in Italy (MIMIT)
open data with **OpenStreetMap** (`amenity=fuel`), like CSCS does for charging
stations, and also shows the **prices** each station reports.

- **Web panel:** `web/` (static, GitHub Pages; at <https://fuel.giope.re>)
- **API:** `backend/` (Go, Docker Compose; at <https://api-fuel.giope.re>)

```
 ┌─ osm-updater stack (github.com/giopera/osm-updater) ───────────────────┐
 │ OSM Italy extract + minutely diffs ──► updater ──► PostGIS             │
 │                                    control API ◄── "track amenity=fuel"│
 └────────────────────────────────────────────┬───────────────────────────┘
                         view osm_feeds.fscs_fuel │ (schema `fscs`: FSCS tables)
 ┌─ FSCS stack (this repository) ─────────────▼───────────────────────────┐
 │ MIMIT CSV daily ──► stations + prices ─► comparison ─► API ─► web      │
 │                     price history                 └─► .osm.pbf dumps   │
 └────────────────────────────────────────────────────────────────────────┘
```

## Data source

[Carburanti – Prezzi praticati e anagrafica degli impianti](https://www.mimit.gov.it/it/open-data/elenco-dataset/carburanti-prezzi-praticati-e-anagrafica-degli-impianti)
(MIMIT, [IODL 2.0](https://www.dati.gov.it/iodl/2.0/)), published every morning:

| File | Content |
| --- | --- |
| `anagrafica_impianti_attivi.csv` | The active stations (about 24k): `idImpianto`, manager (Gestore), brand (Bandiera), road or motorway, name, address with postcode, municipality, province, coordinates (entered by the operators, not verified). |
| `prezzo_alle_8.csv` | The prices in force at 8 a.m. (about 93k rows): station, product (`descCarburante`), price, self or served, when the operator reported it. |

Both start with `Estrazione del YYYY-MM-DD` and a header. The separator is `|` since
10 February 2026 (`;` before; both are read). A few station names contain `|`; those
rows are repaired. The worker checks the files every hour (`MIMIT_CHECK_INTERVAL`)
and imports a new extraction in one transaction. A station list smaller than 80 % of
the previous one is refused (`MIMIT_MIN_RATIO`), and `/v1/status` shows a warning.

**Products.** MIMIT lists about 60 product names. Each is put in a category:
`benzina`, `gasolio`, `gpl`, `metano`, `gnl` (LNG) and `hvo`, and the products other
than the plain one ("Blue Super", "Hi-Q Diesel", "HVOlution"...) are marked *special*.
The map shows, for each station, the plain product of the chosen category, or its
cheapest special product when it sells only those.

**History.** Every reported price is kept in `price_history` (one row per change), so
each station has a price chart. `price_daily` keeps the national average, median and
10th/90th percentiles per day, category and service mode (plain products, prices
reported in the last `PRICE_MAX_AGE_DAYS` = 30 days, between 0.30 and 5 €).

## OSM tags from MIMIT

| Tag | From |
| --- | --- |
| `ref:mise` | `idImpianto`. Already on about 20k OSM fuel stations in Italy (the ministry used to be called MISE). |
| `brand`, `brand:wikidata` | The Bandiera, looked up in the [Name Suggestion Index](https://nsi.guide/) brands for Italy (`backend/internal/conflate/nsi_fuel_it.json`, refreshed with `python3 tools/nsi_brands.py`). "Agip Eni" gives Eni, as NSI does for Italy; "Pompe Bianche" (independent stations) gives no brand. |
| `fuel:octane_95`, `fuel:diesel`, `fuel:lpg`, `fuel:cng`, `fuel:lng` | `yes` for every category the station has a price for. |
| `self_service` | `yes` with any self-service price, `no` with served prices only. |
| `addr:street`, `addr:housenumber`, `addr:postcode`, `addr:city`, `addr:province` | The address, split as in CSCS: the street name gets its DUG and its OSM spelling from the streets nearby (osm-updater `POST /v1/nearby`). |
| `name`, `operator` | The MIMIT station name and its manager (often a person): shown, never compared or proposed. The "add to OSM" buttons use `name` = brand, as NSI does. |

## Comparison with OSM

**`match_type`**

| Type | Meaning |
| --- | --- |
| `ref` | The OSM object carries the station's `ref:mise`, at any distance (the MIMIT coordinates can be far off). |
| `near` | An OSM object within 75 m (`NEAR_RADIUS_M`), unless it is another brand's station more than half that distance away. |
| `probable` | 75 to 250 m (`MATCH_RADIUS_M`), accepted only with the same brand. |
| `mimit_only` | Nothing suitable on OSM: **missing from OSM**. The nearest OSM objects are listed as hints. |
| `osm_only` | On OSM, with no active MIMIT station assigned: closed, private, or not reporting prices. |

Matching is one-to-one, best score first (distance and brand; a `ref:mise` match
always wins). Brands are compared through NSI and their companies: Agip, Eni and
Enilive are the same; so are api, TotalErg and IP, and Q8 and Q8 Easy.

**`tag_status`** (matched stations): `ok`, `missing` (OSM lacks some tags above, with no
conflicts) or `conflict` (a different brand, a `fuel:*=no` where MIMIT has prices, or a
different `ref:mise`: usually an old id, since MIMIT gives a new id when a station is
registered again). The `diff` field gives `[mimit, osm, state]` per differing key.
`ambiguous` flags another OSM object that was almost as good a candidate.

**`position_doubt`**: some operators enter coordinates in another city. The worker
follows the municipal borders on OSM (feed `fscs_towns`, `boundary` relations with
`admin_level=8` and their areas) and measures how far each station is from the town of
its address (`town_distance_m`, 0 inside). More than 1 km (`TOWN_MARGIN_M`) is doubtful,
unless an OSM station confirms the position: the same `ref:mise` within 250 m, the same
brand within 75 m, or any station at the same place. A doubtful station is matched only
by `ref:mise` or by a station that confirms it. The check runs after each import and
once a day; towns that OSM does not know under that name are not checked. On
26 December 2026 it flagged 229 of 24,031 stations.

## API

All endpoints are read-only and return JSON with ETag caching and gzip. `GET /docs` has the OpenAPI page.

| Endpoint | Description |
| --- | --- |
| `GET /v1/prices?fuel=benzina&service=self` | One price per station for all of Italy (about 20k rows, ~350 kB gzipped): `[ref, lon, lat, price, reported_at, brand, special, position_doubt]`. A station with a doubtful position is given where OSM has it, when OSM has its id. `fuel`: benzina, gasolio, gpl, metano, gnl, hvo; `service`: self, servito. |
| `GET /v1/prices/stats` | National statistics of the latest day, the daily trend and the average per province. |
| `GET /v1/stations?bbox=minLon,minLat,maxLon,maxLat` | Comparison results as GeoJSON (grid clusters when more than `limit`). Filters: `types`, `tags`, `ambiguous`, `brand`. |
| `GET /v1/stations/{id}` | Full record (`mimit:<idImpianto>` or `osm:n123`): MIMIT and OSM tags, current prices and one year of history, differences, candidates. |
| `GET /v1/stats?by=match_type\|region\|brand` | Counts per match type, per province or per brand. |
| `GET /v1/status` | MIMIT extraction, OSM feed state, last rebuild, errors and warnings. |
| `GET /v1/dumps/latest.osm.pbf` | The latest comparison as an OSM PBF (`mimit:*`, `osm:*`, `match:*` tags). |

## Running the API (Docker)

Requirements: Docker with the Compose plugin and a running
[osm-updater](https://github.com/giopera/osm-updater) stack on the same host
(it owns PostGIS and the Docker network `osm`). It runs next to CSCS: its own
schema (`fscs`), feeds (`fscs_fuel`, `fscs_towns`) and port (8081).

```sh
# 1. In the osm-updater directory: a database login for FSCS
docker compose exec updater osm-updater add-client fscs
#    prints postgresql://fscs:<password>@postgis:5432/geo

# 2. Here
git clone https://github.com/giopera/fuel-viewer.git && cd fuel-viewer
cp .env.example .env        # set FSCS_DATABASE_URL (step 1) and UPDATER_TOKEN (the updater's CONTROL_TOKEN)
docker compose up -d        # pulls ghcr.io/giopera/fuel-viewer (or: docker compose up -d --build)
docker compose logs -f worker
```

The first start downloads the MIMIT files (a few seconds) and registers the
`amenity=fuel` feed; the updater imports it and the first comparison follows.
Prices are served as soon as they are imported, before the comparison is ready.
Point the reverse proxy at `127.0.0.1:8081`:

```caddy
api-fuel.giope.re {
    reverse_proxy 127.0.0.1:8081
}
```

To update: `git pull && docker compose pull && docker compose up -d`.

Useful commands:

```sh
docker compose exec worker fscs worker mimit      # download and import the MIMIT files now
docker compose exec worker fscs worker conflate   # rebuild the comparison now
docker compose exec worker fscs worker export     # write a new PBF snapshot now
docker compose exec worker fscs worker osm-feed   # register the OSM feed again and show its state
docker compose exec worker fscs worker streets    # look up street names now
docker compose exec worker fscs worker towns      # check the positions against the municipal borders now
curl -s localhost:8081/v1/status | jq
```

The worker keeps no schedule in memory: every job's last run is in the database,
each import or rebuild commits its data and checkpoint in one transaction, and the
API keeps serving the last complete result meanwhile (same design as CSCS).

## Web panel

`web/` is a static page in Italian (MapLibre GL, no build step) with two views:

- **Confronto OSM** (default): the CSCS comparison map, with the same features
  (match type, tag ring, ambiguity halo, arrows MIMIT → OSM, pie-chart clusters,
  legend filters with totals, tag table with OSM wiki previews, iD/JOSM buttons to
  add the missing tags or the whole station). The top of the legend shows how many
  MIMIT stations are on OSM. A white sign tells the match types apart without colours
  ("+" for the stations missing from OSM), and the ring is whole, open or dashed for the
  tag status. The arrow of a match more than 250 m apart appears only while that station
  is open. A station with a doubtful position is paler, has no "+", and its details offer
  only to copy the tags, with a warning.
- **Prezzi**: every station coloured from the cheapest (green) to the most expensive
  (red) for the chosen fuel and self/served, on quantiles of the recent prices; prices
  older than 30 days are grey (and can be hidden). From zoom 13 each station shows its
  price; where labels would overlap only the cheapest stays, with "+1" for the one it
  replaces. The legend lists the five cheapest in view. Stations with a doubtful position
  are empty circles, without a label and out of that list. The status card has the
  national averages and their trend.

The "Elenco" tab lists the stations in view, for the keyboard and screen readers. The data
is requested at once, without waiting for the base map; if the API does not answer, a notice
on the map offers to try again.

Clicking a station shows the comparison with OSM and, folded below it, the station's
prices and the price history of the chosen fuel (the other way round in the price view).

Set the API URL and the optional MapTiler key in `web/config.js` (without a key the
official OSM vector tiles are used). Test locally with
`python -m http.server -d web 5173` and `http://localhost:5173/?api=http://localhost:8081`.
`?vista=prezzi` opens the price view, and `?r=mimit:<idImpianto>` (or `?r=osm:n123`) opens one
station: the address of an open station can be shared.

`web/ui.css` and `web/ui.js` (header, site menu, place search, status, details panel, tag tables, editor
links) are the same files in all the map sites of giope.re. The
`data-site` attribute of `<body>` selects the site. After a change, copy both files to the other
repositories. MapLibre GL 4.7.1 is in `web/vendor/`, and `web/og.jpg` is the preview image for shared links.

## Development

```sh
cd backend
go vet ./...
DATABASE_URL=postgresql://fscs:fscs@localhost:5432/fscs go test ./...   # without DATABASE_URL only the unit tests run
go build -o fscs ./cmd/fscs
./fscs import anagrafica_impianti_attivi.csv prezzo_alle_8.csv           # load local copies of the MIMIT files
DATA_DIR=./data ./fscs serve                                             # API on :8000
```

## Licences and attribution

- Code: MIT (see `LICENSE`).
- Fuel data: MIMIT, [IODL 2.0](https://www.dati.gov.it/iodl/2.0/) (attribution required).
- OpenStreetMap data © OpenStreetMap contributors, [ODbL](https://www.openstreetmap.org/copyright).
  The comparison output and PBF snapshots contain OSM data, so they are ODbL too.
- Brands: [Name Suggestion Index](https://github.com/osmlab/name-suggestion-index) (BSD-3-Clause).
- Basemap: as in CSCS (MapTiler with a key, otherwise the OSM vector tiles and the CC0 "colorful" style in `web/basemap/`).
