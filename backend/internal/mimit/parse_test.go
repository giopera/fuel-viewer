package mimit

import (
	"strings"
	"testing"
)

const stationsPipe = "Estrazione del 2026-12-20\n" +
	"idImpianto|Gestore|Bandiera|Tipo Impianto|Nome Impianto|Indirizzo|Comune|Provincia|Latitudine|Longitudine\n" +
	"3464|ROSSI MARIO|Agip Eni|Stradale|ENI 3464|VIA GIUSEPPE GARIBALDI 12 20121|MILANO|MI|45.4700|9.1800\n" +
	"3465|BIANCHI SRL|Pompe Bianche|Autostradale|PB|STRADA STATALE 1 KM 5 00100|SAN GIOVANNI IN PERSICETO|BO|11.2|44.6\n" +
	"3466|X|Q8|Stradale|Q8|VIA ROMA|ROMA|RM||\n"

const pricesSemicolon = "Estrazione del 2025-01-11\r\n" +
	"idImpianto;descCarburante;prezzo;isSelf;dtComu\r\n" +
	"3464;Benzina;1.799;1;20/12/2026 07:58:31\r\n" +
	"3464;Gasolio;1.699;0;19/12/2026 18:00:00\r\n" +
	"3464;Blue Super;1.899;1;20/12/2026 07:58:31\r\n" +
	"3465;GPL;0.699;1;01/02/2025 10:00:00\r\n"

func TestParseStations(t *testing.T) {
	ext, st, err := ParseStations(strings.NewReader(stationsPipe))
	if err != nil || ext != "2026-12-20" || len(st) != 3 {
		t.Fatal(ext, len(st), err)
	}
	a := st[0]
	if !a.HasGeom || a.Lat != 45.47 || a.Tags["brand"] != "Eni" || a.Tags["brand:wikidata"] != "Q565594" ||
		a.Tags["ref:mise"] != "3464" || a.Tags["addr:postcode"] != "20121" || a.Tags["addr:street_address"] != "VIA GIUSEPPE GARIBALDI 12" ||
		a.Tags["addr:city"] != "Milano" || a.Tags["addr:province"] != "MI" {
		t.Error(a)
	}
	b := st[1]
	if !b.HasGeom || b.Lat != 44.6 || b.Lon != 11.2 || b.Tags["brand"] != nil || b.Tags["addr:city"] != "San Giovanni in Persiceto" {
		t.Error("swapped coordinates, no brand", b)
	}
	if st[2].HasGeom {
		t.Error("no coordinates")
	}
}

func TestParsePrices(t *testing.T) {
	ext, pr, err := ParsePrices(strings.NewReader(pricesSemicolon))
	if err != nil || ext != "2025-01-11" || len(pr) != 4 {
		t.Fatal(ext, len(pr), err)
	}
	if p := pr[0]; p.Price != 1.799 || !p.Self || p.Category != "benzina" || p.Premium || p.ReportedAt == nil ||
		p.ReportedAt.UTC().Format("15:04") != "06:58" {
		t.Error(p)
	}
	if p := pr[2]; p.Category != "benzina" || !p.Premium {
		t.Error(p)
	}
	tags := map[string]any{}
	FuelTags(tags, pr[:3])
	if tags["fuel:octane_95"] != "yes" || tags["fuel:diesel"] != "yes" || tags["self_service"] != "yes" {
		t.Error(tags)
	}
	tags = map[string]any{}
	FuelTags(tags, []Price{{Category: "gpl"}})
	if tags["self_service"] != "no" || tags["fuel:lpg"] != "yes" {
		t.Error(tags)
	}
}

func TestTitleCase(t *testing.T) {
	for in, want := range map[string]string{
		"REGGIO NELL'EMILIA": "Reggio nell'Emilia", "SAN DONA' DI PIAVE": "San Dona' di Piave",
		"Trezzo sull'Adda": "Trezzo sull'Adda", "L'AQUILA": "L'Aquila", "CASSANO D'ADDA": "Cassano d'Adda",
	} {
		if got := TitleCase(in); got != want {
			t.Errorf("TitleCase(%q) = %q, want %q", in, got, want)
		}
	}
}
