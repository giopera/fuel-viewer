#!/usr/bin/env python3
"""Writes backend/internal/conflate/nsi_fuel_it.json: the amenity=fuel brands of
the Name Suggestion Index (github.com/osmlab/name-suggestion-index) that apply
to Italy, with their names and match names. FSCS uses them to turn the MIMIT
"Bandiera" into brand / brand:wikidata / name and to compare brands with OSM.

Run again to pick up new NSI brands:  python3 tools/nsi_brands.py
"""
import json
import os
import sys
import urllib.request

URL = "https://raw.githubusercontent.com/osmlab/name-suggestion-index/main/data/brands/amenity/fuel.json"
OUT = os.path.join(os.path.dirname(__file__), "..", "backend", "internal", "conflate", "nsi_fuel_it.json")
ITALY = {"it", "001", "150", "eu"}


def main():
    src = sys.argv[1] if len(sys.argv) > 1 else URL
    if src.startswith("http"):
        with urllib.request.urlopen(src) as r:
            data = json.load(r)
    else:
        with open(src, encoding="utf-8") as f:
            data = json.load(f)
    out = []
    for it in data["items"]:
        loc = it.get("locationSet", {})
        if not ITALY & set(loc.get("include", [])) or "it" in loc.get("exclude", []):
            continue
        tags = it["tags"]
        if not tags.get("brand"):
            continue
        out.append({k: v for k, v in {
            "id": it["id"],
            "brand": tags["brand"],
            "wikidata": tags.get("brand:wikidata"),
            "name": tags.get("name"),
            "match": sorted(set(it.get("matchNames", []))),
            "local": "it" in loc.get("include", []),
        }.items() if v not in (None, [])})
    out.sort(key=lambda x: x["id"])
    with open(OUT, "w", encoding="utf-8") as f:
        json.dump(out, f, ensure_ascii=False, indent=0)
        f.write("\n")
    print(f"{len(out)} brands -> {os.path.normpath(OUT)}")


if __name__ == "__main__":
    main()
