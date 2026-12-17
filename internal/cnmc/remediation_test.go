package cnmc

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func timeNowFixed() time.Time {
	return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
}

func TestH01ElectricityPowerMaxWireQuery(t *testing.T) {
	tests := []struct {
		name         string
		p1           float64
		p2           float64
		wantPotencia string
		wantP1       string
		wantP2       string
	}{
		{name: "valley larger than peak (3.5 vs 12)", p1: 3.5, p2: 12.0, wantPotencia: "12", wantP1: "3.5", wantP2: "12"},
		{name: "peak larger than valley (12 vs 3.5)", p1: 12.0, p2: 3.5, wantPotencia: "12", wantP1: "12", wantP2: "3.5"},
		{name: "equal powers (3.5 vs 3.5)", p1: 3.5, p2: 3.5, wantPotencia: "3.5", wantP1: "3.5", wantP2: "3.5"},
		{name: "10 kW PVPC upper boundary", p1: 10.0, p2: 10.0, wantPotencia: "10", wantP1: "10", wantP2: "10"},
		{name: "above 10 kW in valley only (3.5 vs 10.1)", p1: 3.5, p2: 10.1, wantPotencia: "10.1", wantP1: "3.5", wantP2: "10.1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPotencia, gotP1, gotP2 string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				gotPotencia = q.Get("potencia")
				gotP1 = q.Get("potenciaPrimeraFranja")
				gotP2 = q.Get("potenciaSegundaFranja")
				if gotPotencia == "12" || gotPotencia == "10.1" {
					// Simulate CNMC excluding PVPC when potencia > 10 kW.
					_, _ = w.Write([]byte(`{"avisos":null,"resultadoComparador":[{"id":500,"comercializadora":"MarketCo","oferta":"Tarifa Mercado","tipoElectricidad":"TE","importePrimerAnio":898.64,"importeSegundoAnio":898.64}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"avisos":null,"resultadoComparador":[
					{"id":180,"comercializadora":"Comercializadora de referencia","oferta":"PVPC Histórico 16/12/2025 - 16/12/2026","tipoElectricidad":"PVPC","importePrimerAnio":708.30,"importeSegundoAnio":0.0},
					{"id":100,"comercializadora":"Comercializadora de referencia","oferta":"PVPC 16/12/2026 - 16/12/2027","tipoElectricidad":"COR","importePrimerAnio":880.59,"importeSegundoAnio":869.00},
					{"id":500,"comercializadora":"MarketCo","oferta":"Tarifa Mercado","tipoElectricidad":"TE","importePrimerAnio":898.64,"importeSegundoAnio":898.64}
				]}`))
			}))
			defer srv.Close()

			p1, p2 := tt.p1, tt.p2
			client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			res, err := client.CompareElectricity(context.Background(), ElectricityOptions{
				PostalCode:     "28001",
				PowerP1KW:      &p1,
				PowerP2KW:      &p2,
				ConsumptionKWh: 2600,
				ConsumptionSet: true,
				Home:           true,
			})
			if err != nil {
				t.Fatalf("CompareElectricity: %v", err)
			}
			if gotPotencia != tt.wantPotencia || gotP1 != tt.wantP1 || gotP2 != tt.wantP2 {
				t.Fatalf("wire query potencia=%q P1=%q P2=%q, want %q/%q/%q", gotPotencia, gotP1, gotP2, tt.wantPotencia, tt.wantP1, tt.wantP2)
			}
			if res.Query.PowerMaxKW != math.Max(tt.p1, tt.p2) {
				t.Fatalf("Query.PowerMaxKW = %v, want %v", res.Query.PowerMaxKW, math.Max(tt.p1, tt.p2))
			}
			if tt.wantPotencia == "12" && len(res.HistoricalReferences) != 0 {
				t.Fatalf("expected no PVPC rows when potencia=12, got %+v", res.HistoricalReferences)
			}
			if tt.wantPotencia == "3.5" {
				// Must include eligibility caveat whenever regulated rows are returned.
				foundCaveat := false
				for _, n := range res.Notes {
					if strings.Contains(strings.ToLower(n), "eligibility") {
						foundCaveat = true
						break
					}
				}
				if !foundCaveat {
					t.Fatalf("expected PVPC eligibility caveat note, got notes=%v", res.Notes)
				}
			}
		})
	}
}

func TestH02GasBandBoundariesAndConflicts(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"avisos":null,"resultadoComparador":[]}`))
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))

	validCases := []struct {
		name     string
		cons     int
		tariff   string
		wantBand string
		wantCode int
	}{
		{name: "RL.1 upper boundary 5000 auto", cons: 5000, wantBand: "RL.1", wantCode: 1},
		{name: "RL.2 lower boundary 5001 auto", cons: 5001, wantBand: "RL.2", wantCode: 2},
		{name: "RL.2 upper boundary 15000 auto", cons: 15000, wantBand: "RL.2", wantCode: 2},
		{name: "RL.3 lower boundary 15001 auto", cons: 15001, wantBand: "RL.3", wantCode: 3},
		{name: "RL.3 upper boundary 50000 auto", cons: 50000, wantBand: "RL.3", wantCode: 3},
		{name: "explicit compatible RL.2 at 6000", cons: 6000, tariff: "RL.2", wantBand: "RL.2", wantCode: 2},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			echo, err := ResolveGasOptions(GasOptions{PostalCode: "28001", ConsumptionKWh: tc.cons, Tariff: tc.tariff})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if echo.Tariff != tc.wantBand || echo.TariffCode != tc.wantCode {
				t.Fatalf("got (%s, %d), want (%s, %d)", echo.Tariff, echo.TariffCode, tc.wantBand, tc.wantCode)
			}
		})
	}

	invalidCases := []struct {
		name   string
		cons   int
		tariff string
	}{
		{name: "50001 exceeds RL.3 ceiling", cons: 50001, tariff: ""},
		{name: "50001 with explicit RL.3", cons: 50001, tariff: "RL.3"},
		{name: "6000 conflicts with RL.1", cons: 6000, tariff: "RL.1"},
		{name: "5000 conflicts with RL.2", cons: 5000, tariff: "RL.2"},
		{name: "15000 conflicts with RL.3", cons: 15000, tariff: "RL.3"},
		{name: "15001 conflicts with RL.2", cons: 15001, tariff: "RL.2"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			_, err := client.CompareGas(context.Background(), GasOptions{
				PostalCode:     "28001",
				ConsumptionKWh: tc.cons,
				Tariff:         tc.tariff,
			})
			var valErr *ValidationError
			if !errors.As(err, &valErr) {
				t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
			}
			if hits.Load() != 0 {
				t.Fatalf("expected 0 upstream hits for invalid gas band/conflict, got %d", hits.Load())
			}
		})
	}
}

func TestH03HistoricalPVPCSeparatedFromForwardRanking(t *testing.T) {
	t.Run("two-row live distinction and pagination separation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"avisos":null,"resultadoComparador":[
				{"id":180,"comercializadora":"Comercializadora de referencia","oferta":"PVPC Histórico 16/12/2025 - 16/12/2026","tipoElectricidad":"PVPC","importePrimerAnio":702.26,"importeSegundoAnio":0.0,"validez":"Válida para consumidores con derecho a PVPC"},
				{"id":100,"comercializadora":"Comercializadora de referencia","oferta":"PVPC 16/12/2026 - 16/12/2027","tipoElectricidad":"COR","importePrimerAnio":875.93,"importeSegundoAnio":864.47,"validez":"Válida para consumidores con derecho a PVPC"},
				{"id":7212,"comercializadora":"Commercial A","oferta":"Plan Barato","tipoElectricidad":"TE","importePrimerAnio":674.93,"importeSegundoAnio":674.93},
				{"id":7213,"comercializadora":"Commercial B","oferta":"Plan Medio","tipoElectricidad":"TE","importePrimerAnio":750.00,"importeSegundoAnio":760.00}
			]}`))
		}))
		defer srv.Close()

		client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := client.CompareElectricity(context.Background(), ElectricityOptions{
			PostalCode: "28001",
			Home:       true,
			Limit:      2,
			Offset:     0,
		})
		if err != nil {
			t.Fatalf("CompareElectricity: %v", err)
		}
		if res.UpstreamTotal != 4 || res.DiscardedRows != 0 {
			t.Fatalf("expected upstream_total=4 discarded=0, got %d/%d", res.UpstreamTotal, res.DiscardedRows)
		}
		// Historical PVPC must NOT be inside ranked forward Offers!
		if res.TotalMatching != 3 || res.Count != 2 {
			t.Fatalf("expected 3 prospective offers (2 on page), got total_matching=%d count=%d", res.TotalMatching, res.Count)
		}
		if res.Offers[0].OfferName != "Plan Barato" || res.Offers[1].OfferName != "Plan Medio" {
			t.Fatalf("unexpected forward ranking: %+v", res.Offers)
		}
		if res.Offers[0].PriceBasis != PriceBasisProspectiveCommercial {
			t.Fatalf("expected prospective_commercial price basis, got %q", res.Offers[0].PriceBasis)
		}
		if len(res.HistoricalReferences) != 1 || *res.HistoricalReferences[0].ID != 180 {
			t.Fatalf("expected 1 historical reference (id 180), got %+v", res.HistoricalReferences)
		}
		if res.HistoricalReferences[0].PriceBasis != PriceBasisHistoricalTrailing12M {
			t.Fatalf("expected historical price basis, got %q", res.HistoricalReferences[0].PriceBasis)
		}
		if res.HistoricalReferences[0].SecondYearEUR == nil || *res.HistoricalReferences[0].SecondYearEUR != 0 {
			t.Fatalf("must preserve reported upstream 0.0 second_year_eur, got %v", res.HistoricalReferences[0].SecondYearEUR)
		}

		// Page 2 must show the forward COR row with prospective_regulated basis.
		resP2, err := client.CompareElectricity(context.Background(), ElectricityOptions{
			PostalCode: "28001",
			Home:       true,
			Limit:      2,
			Offset:     2,
		})
		if err != nil {
			t.Fatalf("CompareElectricity page 2: %v", err)
		}
		if resP2.Count != 1 || *resP2.Offers[0].ID != 100 || resP2.Offers[0].PriceBasis != PriceBasisProspectiveRegulated {
			t.Fatalf("expected prospective COR on page 2, got %+v", resP2.Offers)
		}
	})

	t.Run("PVPC zero second-year note only fires when row actually reports zero", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			secondYrJSON string
			wantZeroNote bool
		}{
			{name: "zero triggers note", secondYrJSON: `"importeSegundoAnio":0.0`, wantZeroNote: true},
			{name: "absent does not trigger zero note", secondYrJSON: `"importeSegundoAnio":null`, wantZeroNote: false},
			{name: "nonzero 720 does not trigger zero note", secondYrJSON: `"importeSegundoAnio":720.0`, wantZeroNote: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write([]byte(`{"avisos":null,"resultadoComparador":[{"id":180,"comercializadora":"Ref","oferta":"PVPC Histórico","tipoElectricidad":"PVPC","importePrimerAnio":700.0,` + tc.secondYrJSON + `}]}`))
				}))
				defer srv.Close()

				client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
				res, err := client.CompareElectricity(context.Background(), ElectricityOptions{PostalCode: "28001", Home: true})
				if err != nil {
					t.Fatalf("CompareElectricity: %v", err)
				}
				hasZeroNote := false
				for _, n := range res.Notes {
					if strings.Contains(n, "second_year_eur as 0") {
						hasZeroNote = true
					}
				}
				if hasZeroNote != tc.wantZeroNote {
					t.Fatalf("hasZeroNote=%v, want %v (notes=%v)", hasZeroNote, tc.wantZeroNote, res.Notes)
				}
			})
		}
	})
}

func TestH04MissingResultsErrorGestorAndEffectiveConsumption(t *testing.T) {
	errCases := []struct {
		name string
		body string
	}{
		{name: "empty object missing resultadoComparador", body: `{}`},
		{name: "null resultadoComparador with errorGestor", body: `{"resultadoComparador":null,"errorGestor":"Synthetic domain error"}`},
		{name: "null resultadoComparador without errorGestor", body: `{"resultadoComparador":null}`},
		{name: "valid rows with non-empty errorGestor", body: `{"errorGestor":"Calculation failed","resultadoComparador":[{"id":1,"oferta":"Plan A","importePrimerAnio":500}]}`},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			_, err := client.CompareElectricity(context.Background(), ElectricityOptions{PostalCode: "28001", Home: true})
			var upErr *UpstreamError
			if !errors.As(err, &upErr) {
				t.Fatalf("expected *UpstreamError, got %T (%v)", err, err)
			}
		})
	}

	t.Run("explicit empty array succeeds honestly", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"avisos":null,"errorGestor":null,"resultadoComparador":[]}`))
		}))
		defer srv.Close()
		client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := client.CompareElectricity(context.Background(), ElectricityOptions{PostalCode: "28001", Home: true})
		if err != nil {
			t.Fatalf("explicit [] must succeed, got %v", err)
		}
		if res.UpstreamTotal != 0 || res.Count != 0 {
			t.Fatalf("unexpected counts: %+v", res)
		}
	})

	t.Run("returned consumption discrepancy surfaces effective consumption and warning", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"avisos":null,"errorGestor":null,"consumo1":1000.0,"consumo2":1000.0,"consumo3":600.0,"resultadoComparador":[{"id":1,"oferta":"Plan A","importePrimerAnio":500}]}`))
		}))
		defer srv.Close()
		client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := client.CompareElectricity(context.Background(), ElectricityOptions{PostalCode: "28001", ConsumptionKWh: 2600, ConsumptionSet: true, Home: true})
		if err != nil {
			t.Fatalf("CompareElectricity: %v", err)
		}
		if res.EffectiveConsumption == nil {
			t.Fatalf("expected EffectiveConsumption to be populated")
		}
		if res.EffectiveConsumption.P1KWh == nil || *res.EffectiveConsumption.P1KWh != 1000 ||
			res.EffectiveConsumption.P2KWh == nil || *res.EffectiveConsumption.P2KWh != 1000 ||
			res.EffectiveConsumption.P3KWh == nil || *res.EffectiveConsumption.P3KWh != 600 {
			t.Fatalf("unexpected EffectiveConsumption: %+v", res.EffectiveConsumption)
		}
		foundWarn := false
		for _, w := range res.Warnings {
			if strings.Contains(strings.ToLower(w), "effective consumption") {
				foundWarn = true
			}
		}
		if !foundWarn {
			t.Fatalf("expected consumption discrepancy warning, got %v", res.Warnings)
		}
	})
}

func TestH05StreamingRowAndElementCapsBeforeAllocation(t *testing.T) {
	t.Run("300k empty catalog objects rejected during streaming", func(t *testing.T) {
		body := "[" + strings.Repeat("{},", 299999) + "{}]"
		_, _, _, _, _, err := decodePublicOffers(context.Background(), []byte(body))
		var upErr *UpstreamError
		if !errors.As(err, &upErr) {
			t.Fatalf("expected *UpstreamError, got %v", err)
		}
	})

	t.Run("300k empty comparator objects rejected during streaming", func(t *testing.T) {
		body := `{"resultadoComparador":[` + strings.Repeat("{},", 299999) + `{}]}`
		_, err := decodeComparatorEnvelope(context.Background(), []byte(body), "electricity")
		var upErr *UpstreamError
		if !errors.As(err, &upErr) {
			t.Fatalf("expected *UpstreamError, got %v", err)
		}
	})

	t.Run("300k nested periodos rejected", func(t *testing.T) {
		body := `[{"nombreOferta":"Big","tipoOferta":"Electricidad","periodos":[` + strings.Repeat("{},", 299999) + `{}]}]`
		_, _, _, _, _, err := decodePublicOffers(context.Background(), []byte(body))
		var upErr *UpstreamError
		if !errors.As(err, &upErr) {
			t.Fatalf("expected *UpstreamError for 300k nested periodos, got %v", err)
		}
	})

	t.Run("exact cap and cap+1 for comparator rows", func(t *testing.T) {
		makeRow := func(n int) []byte {
			var b strings.Builder
			b.WriteString(`{"resultadoComparador":[`)
			for i := 0; i < n; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`{"oferta":"O"}`)
			}
			b.WriteString(`]}`)
			return []byte(b.String())
		}
		if _, err := decodeComparatorEnvelope(context.Background(), makeRow(maxComparatorRows), "electricity"); err != nil {
			t.Fatalf("expected exact cap (%d) to succeed, got %v", maxComparatorRows, err)
		}
		if _, err := decodeComparatorEnvelope(context.Background(), makeRow(maxComparatorRows+1), "electricity"); err == nil {
			t.Fatalf("expected cap+1 (%d) to fail", maxComparatorRows+1)
		}
	})

	t.Run("cap+1 rejected for provinces and profiles", func(t *testing.T) {
		var pb strings.Builder
		pb.WriteByte('[')
		for i := 0; i < maxProvinceRows+1; i++ {
			if i > 0 {
				pb.WriteByte(',')
			}
			pb.WriteString(`{"cp":"28000","provincia":"Madrid"}`)
		}
		pb.WriteByte(']')
		if _, err := decodeProvinces(context.Background(), []byte(pb.String())); err == nil {
			t.Fatalf("expected provinces cap+1 (%d) to fail", maxProvinceRows+1)
		}

		var prb strings.Builder
		prb.WriteByte('[')
		for i := 0; i < maxProfileRows+1; i++ {
			if i > 0 {
				prb.WriteByte(',')
			}
			prb.WriteString(`{"id":1,"nombrePerfil":"P"}`)
		}
		prb.WriteByte(']')
		if _, err := decodeProfiles(context.Background(), []byte(prb.String())); err == nil {
			t.Fatalf("expected profiles cap+1 (%d) to fail", maxProfileRows+1)
		}
	})
}

func TestM01CNMC20TDEstimatedSplitIntegerArithmetic(t *testing.T) {
	tests := []struct {
		annual int
		p1     int
		p2     int
		p3     int
	}{
		{annual: 2600, p1: 745, p2: 639, p3: 1216},
		{annual: 50, p1: 15, p2: 12, p3: 23},
		{annual: 1, p1: 1, p2: 0, p3: 0},
		{annual: 100000, p1: 28600, p2: 24600, p3: 46800},
	}
	for _, tc := range tests {
		echo, err := ResolveElectricityOptions(ElectricityOptions{
			PostalCode:     "28001",
			ConsumptionKWh: tc.annual,
			ConsumptionSet: true,
		})
		if err != nil {
			t.Fatalf("annual=%d error: %v", tc.annual, err)
		}
		if echo.ConsumptionP1KWh != tc.p1 || echo.ConsumptionP2KWh != tc.p2 || echo.ConsumptionP3KWh != tc.p3 {
			t.Fatalf("annual=%d got P1=%d P2=%d P3=%d, want %d/%d/%d",
				tc.annual, echo.ConsumptionP1KWh, echo.ConsumptionP2KWh, echo.ConsumptionP3KWh, tc.p1, tc.p2, tc.p3)
		}
		if echo.ConsumptionP1KWh+echo.ConsumptionP2KWh+echo.ConsumptionP3KWh != tc.annual {
			t.Fatalf("split does not sum to %d", tc.annual)
		}
	}
}

func TestM02UpstreamTotalVsDiscardedCounts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pathCompareElec:
			// 3 received rows: 1 green without name (discarded), 1 green=false, 1 green=null.
			_, _ = w.Write([]byte(`{"resultadoComparador":[
				{"id":1,"oferta":"","verde":true,"importePrimerAnio":100},
				{"id":2,"oferta":"Plan False","verde":false,"importePrimerAnio":200},
				{"id":3,"oferta":"Plan Unknown","verde":null,"importePrimerAnio":300}
			]}`))
		case pathPublicOffers:
			_, _ = w.Write([]byte(`[
				{"nombreOferta":"","tipoOferta":"Electricidad"},
				{"nombreOferta":"Plan OK","tipoOferta":"Electricidad"}
			]`))
		case pathPublicParams:
			_, _ = w.Write([]byte(`[
				{"grupo":"G","nombre":"","valor":"1"},
				{"grupo":"G","nombre":"P_OK","valor":"2"}
			]`))
		}
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	ctx := context.Background()

	elec, err := client.CompareElectricity(ctx, ElectricityOptions{PostalCode: "28001", GreenOnly: true})
	if err != nil {
		t.Fatalf("CompareElectricity: %v", err)
	}
	if elec.UpstreamTotal != 3 || elec.DiscardedRows != 1 || elec.TotalMatching != 0 || elec.Count != 0 {
		t.Fatalf("electricity counts mismatch: upstream=%d discarded=%d matching=%d count=%d",
			elec.UpstreamTotal, elec.DiscardedRows, elec.TotalMatching, elec.Count)
	}

	offers, err := client.ListOffers(ctx, OffersOptions{Date: "2026-12-17"})
	if err != nil {
		t.Fatalf("ListOffers: %v", err)
	}
	if offers.UpstreamTotal != 2 || offers.DiscardedRows != 1 || offers.TotalMatching != 1 {
		t.Fatalf("offers counts mismatch: upstream=%d discarded=%d matching=%d",
			offers.UpstreamTotal, offers.DiscardedRows, offers.TotalMatching)
	}

	params, err := client.ListParams(ctx, ParamsOptions{Date: "2026-12-17"})
	if err != nil {
		t.Fatalf("ListParams: %v", err)
	}
	if params.UpstreamTotal != 2 || params.DiscardedRows != 1 || params.TotalMatching != 1 {
		t.Fatalf("params counts mismatch: upstream=%d discarded=%d matching=%d",
			params.UpstreamTotal, params.DiscardedRows, params.TotalMatching)
	}
}

func TestM03ContradictionWarningsForServicesAndPermanence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"resultadoComparador":[
			{"id":7239,"comercializadora":"Co","oferta":"Condicional","tipoElectricidad":"TE","importePrimerAnio":661.75,"importeSegundoAnio":661.75,"serviciosAdicionales":true,"penalizacion":true,"validez":"Solo nuevos clientes"}
		]}`))
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	res, err := client.CompareElectricity(context.Background(), ElectricityOptions{
		PostalCode:        "28001",
		Home:              true,
		IncludeServices:   false,
		IncludePermanence: false,
	})
	if err != nil {
		t.Fatalf("CompareElectricity: %v", err)
	}
	if res.Count != 1 {
		t.Fatalf("must not silently discard contradicting row, got count=%d", res.Count)
	}
	joined := strings.ToLower(strings.Join(res.Warnings, " | "))
	if !strings.Contains(joined, "additional services") || !strings.Contains(joined, "permanence") {
		t.Fatalf("expected contradiction warnings for services and permanence, got %v", res.Warnings)
	}
}

func TestM04UnderflowNumbersNeverRankAsZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"resultadoComparador":[
			{"id":1,"oferta":"Underflow Pos","importePrimerAnio":1e-400,"importeSegundoAnio":1.0},
			{"id":2,"oferta":"Underflow Neg","importePrimerAnio":-1e-999,"importeSegundoAnio":1.0},
			{"id":3,"oferta":"Real Price","importePrimerAnio":1.23,"importeSegundoAnio":2.34},
			{"id":4,"oferta":"Honest Zero","importePrimerAnio":0.0,"importeSegundoAnio":null}
		]}`))
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	res, err := client.CompareElectricity(context.Background(), ElectricityOptions{PostalCode: "28001"})
	if err != nil {
		t.Fatalf("CompareElectricity: %v", err)
	}
	if res.UpstreamTotal != 4 || res.DiscardedRows != 2 || res.Count != 2 {
		t.Fatalf("expected 2 underflow rows discarded and 2 surviving, got upstream=%d discarded=%d count=%d",
			res.UpstreamTotal, res.DiscardedRows, res.Count)
	}
	if res.Offers[0].OfferName != "Honest Zero" || res.Offers[1].OfferName != "Real Price" {
		t.Fatalf("unexpected surviving offers: %+v", res.Offers)
	}
}

func TestM05CaseAliasFieldsRejectedWhileExtensionsAllowed(t *testing.T) {
	t.Run("comparator case aliases rejected", func(t *testing.T) {
		for _, body := range []string{
			`{"resultadoComparador":[{"id":1,"oferta":"A","importePrimerAnio":52.43,"IMPORTEPRIMERANIO":0}]}`,
			`{"resultadoComparador":[{"id":1,"oferta":"A","penalizacion":true,"PENALIZACION":false}]}`,
			`{"resultadoComparador":[{"id":1,"oferta":"A"}],"RESULTADOCOMPARADOR":[]}`,
		} {
			if _, err := decodeComparatorEnvelope(context.Background(), []byte(body), "electricity"); err == nil {
				t.Fatalf("expected case-alias rejection for %s", body)
			}
		}
	})

	t.Run("catalog case alias rejected", func(t *testing.T) {
		body := `[{"nombreEmpresa":null,"NOMBREEMPRESA":"Spoofed","nombreOferta":"Plan","tipoOferta":"Electricidad"}]`
		if _, _, _, _, _, err := decodePublicOffers(context.Background(), []byte(body)); err == nil {
			t.Fatalf("expected case-alias rejection for catalog nombreEmpresa alias")
		}
	})

	t.Run("unrelated extension fields remain compatible", func(t *testing.T) {
		body := `{"resultadoComparador":[{"id":1,"oferta":"Plan A","importePrimerAnio":100,"unknownFutureExtension":{"nested":true}}],"extraMeta":"ok"}`
		env, err := decodeComparatorEnvelope(context.Background(), []byte(body), "electricity")
		if err != nil || len(env.Offers) != 1 {
			t.Fatalf("unrelated extension field should be compatible, got env=%+v err=%v", env, err)
		}
	})
}

func TestM06DecoderErrorsDoNotLeakUntrustedURLsOrHugeKeys(t *testing.T) {
	canary := "https://canary.invalid/secret?token=TOPSECRET999"
	hugeKey := strings.Repeat("k", 300000)

	cases := []struct {
		name string
		body string
	}{
		{name: "canary URL duplicate key", body: `{"` + canary + `":1,"` + canary + `":2}`},
		{name: "canary URL invalid quoted price", body: `{"resultadoComparador":[{"oferta":"A","importePrimerAnio":"` + canary + `"}]}`},
		{name: "300KB duplicate key", body: `{"` + hugeKey + `":1,"` + hugeKey + `":2}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeComparatorEnvelope(context.Background(), []byte(tc.body), "electricity")
			if err == nil {
				t.Fatalf("expected error")
			}
			msg := err.Error()
			if len(msg) > 512 {
				t.Fatalf("error message too large (%d bytes)", len(msg))
			}
			if strings.Contains(msg, "canary.invalid") || strings.Contains(msg, "TOPSECRET999") {
				t.Fatalf("error message leaked untrusted canary: %q", msg)
			}
		})
	}
}

func TestM07ConsumptionPeriodSumOverflowRejected(t *testing.T) {
	p1 := math.MaxInt
	p2 := math.MaxInt
	p3 := 2602
	_, err := ResolveElectricityOptions(ElectricityOptions{
		PostalCode:       "28001",
		ConsumptionP1KWh: &p1,
		ConsumptionP2KWh: &p2,
		ConsumptionP3KWh: &p3,
	})
	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *ValidationError for overflow period sum, got %T (%v)", err, err)
	}
}

func TestM08NoPermanenceStrictByOfferType(t *testing.T) {
	bTrue, bFalse := true, false
	tests := []struct {
		name  string
		offer PublicOffer
		want  bool
	}{
		{name: "electricity explicit false", offer: PublicOffer{OfferType: "electricity", ElectricityDetails: &PublicOfferElectricity{Permanence: &bFalse}}, want: true},
		{name: "electricity null with gas false rejected", offer: PublicOffer{OfferType: "electricity", ElectricityDetails: &PublicOfferElectricity{Permanence: nil}, GasDetails: &PublicOfferGas{Permanence: &bFalse}}, want: false},
		{name: "gas explicit false", offer: PublicOffer{OfferType: "gas", GasDetails: &PublicOfferGas{Permanence: &bFalse}}, want: true},
		{name: "gas null with elec false rejected", offer: PublicOffer{OfferType: "gas", ElectricityDetails: &PublicOfferElectricity{Permanence: &bFalse}, GasDetails: &PublicOfferGas{Permanence: nil}}, want: false},
		{name: "combined both explicit false", offer: PublicOffer{OfferType: "combined", ElectricityDetails: &PublicOfferElectricity{Permanence: &bFalse}, GasDetails: &PublicOfferGas{Permanence: &bFalse}}, want: true},
		{name: "combined elec false gas null rejected", offer: PublicOffer{OfferType: "combined", ElectricityDetails: &PublicOfferElectricity{Permanence: &bFalse}, GasDetails: &PublicOfferGas{Permanence: nil}}, want: false},
		{name: "combined elec null gas false rejected", offer: PublicOffer{OfferType: "combined", ElectricityDetails: &PublicOfferElectricity{Permanence: nil}, GasDetails: &PublicOfferGas{Permanence: &bFalse}}, want: false},
		{name: "combined elec false gas true rejected", offer: PublicOffer{OfferType: "combined", ElectricityDetails: &PublicOfferElectricity{Permanence: &bFalse}, GasDetails: &PublicOfferGas{Permanence: &bTrue}}, want: false},
		{name: "unknown type rejected conservatively", offer: PublicOffer{OfferType: "other", ElectricityDetails: &PublicOfferElectricity{Permanence: &bFalse}, GasDetails: &PublicOfferGas{Permanence: &bFalse}}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasExplicitNoPermanence(tt.offer); got != tt.want {
				t.Fatalf("hasExplicitNoPermanence() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestM09ProvincesPrefixAndValidation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[
			{"cp":"01000","provincia":"Álava"},
			{"cp":"10000","provincia":"Cáceres"},
			{"cp":"11000","provincia":"Cádiz"},
			{"cp":"21000","provincia":"Huelva"},
			{"cp":"28000","provincia":"Madrid"}
		]`))
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	ctx := context.Background()

	res10, err := client.ListProvinces(ctx, "10")
	if err != nil {
		t.Fatalf("ListProvinces(10): %v", err)
	}
	if res10.Count != 1 || res10.Provinces[0].PostalCodePrefix != "10" {
		t.Fatalf("query '10' must match only prefix 10, got %+v", res10.Provinces)
	}

	res00, err := client.ListProvinces(ctx, "00")
	if err != nil {
		t.Fatalf("ListProvinces(00): %v", err)
	}
	if res00.Count != 0 {
		t.Fatalf("query '00' must match 0 provinces (not padding), got %+v", res00.Provinces)
	}

	resName, err := client.ListProvinces(ctx, "caceres")
	if err != nil || resName.Count != 1 || resName.Provinces[0].Name != "Cáceres" {
		t.Fatalf("accent-insensitive name match failed: res=%+v err=%v", resName, err)
	}

	// Malformed multibyte / non-ASCII province code must be rejected.
	if _, err := decodeProvinces(context.Background(), []byte(`[{"cp":"€1000","provincia":"Bad"}]`)); err == nil {
		t.Fatalf("expected error for non-ASCII province code")
	}
	if _, err := decodeProvinces(context.Background(), []byte(`[{"cp":"99000","provincia":"OutOfRange"}]`)); err == nil {
		t.Fatalf("expected error for out-of-range province code 99000")
	}
}

func TestM10NonblankPunctuationFilterRejectedAndSignedParamQuery(t *testing.T) {
	for _, bad := range []string{"---", "...", "!!!", " - . - "} {
		if err := ValidateProvincesQuery(bad); err == nil {
			t.Fatalf("expected punctuation-only query %q to be rejected", bad)
		}
		if _, _, err := ValidateParamsOptions(ParamsOptions{Group: bad}, timeNowFixed()); err == nil {
			t.Fatalf("expected punctuation-only group %q to be rejected", bad)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[
			{"grupo":"G","nombre":"NEG","valor":"-0,5"},
			{"grupo":"G","nombre":"POS","valor":"+0,5"},
			{"grupo":"G","nombre":"UNSIGNED","valor":"0,5"}
		]`))
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	res, err := client.ListParams(context.Background(), ParamsOptions{Date: "2026-12-17", Query: "-0,5"})
	if err != nil {
		t.Fatalf("ListParams: %v", err)
	}
	if res.Count != 1 || res.Params[0].Name != "NEG" {
		t.Fatalf("query '-0,5' must match only NEG, got %+v", res.Params)
	}
}

func TestM13ContextCancelDuringDecode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := decodeComparatorEnvelope(ctx, []byte(`{"resultadoComparador":[{"oferta":"A"}]}`), "electricity")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestM14ParamValueRawPreservesExactUpstreamString(t *testing.T) {
	body := `[
		{"grupo":"G","nombre":"P1","valor":"41,156426 "},
		{"grupo":"G","nombre":"P2","valor":"HCA    "},
		{"grupo":"G","nombre":"P3","valor":""},
		{"grupo":"G","nombre":"P4","valor":null}
	]`
	params, rawTotal, discarded, _, err := decodeRegulatoryParams(context.Background(), []byte(body))
	if err != nil {
		t.Fatalf("decodeRegulatoryParams: %v", err)
	}
	if rawTotal != 4 || discarded != 0 || len(params) != 4 {
		t.Fatalf("unexpected counts: raw=%d discarded=%d len=%d", rawTotal, discarded, len(params))
	}
	if params[0].ValueRaw == nil || *params[0].ValueRaw != "41,156426 " {
		t.Fatalf("P1 value_raw lost trailing space: %v", params[0].ValueRaw)
	}
	if params[0].ValueNumeric == nil || *params[0].ValueNumeric != 41.156426 {
		t.Fatalf("P1 value_numeric incorrect: %v", params[0].ValueNumeric)
	}
	if params[1].ValueRaw == nil || *params[1].ValueRaw != "HCA    " {
		t.Fatalf("P2 value_raw lost trailing spaces: %v", params[1].ValueRaw)
	}
	if params[2].ValueRaw == nil || *params[2].ValueRaw != "" {
		t.Fatalf("P3 empty string must be preserved as non-nil empty pointer, got %v", params[2].ValueRaw)
	}
	bEmpty, _ := json.Marshal(params[2])
	if !strings.Contains(string(bEmpty), `"value_raw":""`) {
		t.Fatalf("P3 empty value_raw must serialize explicitly, got %s", bEmpty)
	}
	if params[3].ValueRaw != nil {
		t.Fatalf("P4 null must remain nil, got %q", *params[3].ValueRaw)
	}
	bNull, _ := json.Marshal(params[3])
	if strings.Contains(string(bNull), `"value_raw"`) {
		t.Fatalf("P4 null value_raw must be omitted, got %s", bNull)
	}
}

func TestM15LicenseScopeAndLoopbackTransportFlag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pathPublicParams:
			_, _ = w.Write([]byte(`[{"grupo":"G","nombre":"P","valor":"1"}]`))
		case pathPVPCLatestDate:
			_, _ = w.Write([]byte("2026-12-17"))
		}
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	params, err := client.ListParams(context.Background(), ParamsOptions{Date: "2026-12-17"})
	if err != nil {
		t.Fatalf("ListParams: %v", err)
	}
	if params.Source.License != SourceLicense {
		t.Fatalf("OpenAPI endpoint must report %q, got %q", SourceLicense, params.Source.License)
	}
	if params.Source.Transport != TransportLocalLoopbackOverride {
		t.Fatalf("loopback override must set source.transport=%q, got %q", TransportLocalLoopbackOverride, params.Source.Transport)
	}
	if strings.Contains(params.Source.URL, "127.0.0.1") || strings.Contains(params.Source.Attribution, "127.0.0.1") {
		t.Fatalf("must not expose loopback URL in source attribution: %+v", params.Source)
	}

	pvpc, err := client.LatestPVPCDate(context.Background())
	if err != nil {
		t.Fatalf("LatestPVPCDate: %v", err)
	}
	if pvpc.Source.License == SourceLicense {
		t.Fatalf("public_web endpoint must qualify license rather than asserting unqualified OpenAPI CC BY-SA 4.0: %q", pvpc.Source.License)
	}
}

func TestL01ExactRationalPowerBounds(t *testing.T) {
	for _, valid := range []string{"0.1", "3.5", "15", "15.0"} {
		if _, err := ParseStrictPowerKW(valid, "power"); err != nil {
			t.Fatalf("ParseStrictPowerKW(%q) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{"0.099999999999999999", "15.00000000000000001", "0", "-1"} {
		if v, err := ParseStrictPowerKW(invalid, "power"); err == nil {
			t.Fatalf("ParseStrictPowerKW(%q) expected error, got %v", invalid, v)
		}
	}
}

func TestL08BlankRetryAfterAndTLSNoRetry(t *testing.T) {
	t.Run("503 with blank Retry-After header does not retry", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Retry-After", "   ")
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		if _, err := client.LatestPVPCDate(context.Background()); err == nil {
			t.Fatal("expected error on 503 with blank Retry-After")
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 attempt (no retry on blank Retry-After), got %d", hits.Load())
		}
	})

	t.Run("untrusted TLS certificate does not retry handshake", func(t *testing.T) {
		var handshakes atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("2026-12-17"))
		}))
		srv.TLS = &tls.Config{
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				handshakes.Add(1)
				return nil, errors.New("not used")
			},
		}
		srv.StartTLS()
		// Wrap the generated cert's GetConfigForClient to count TLS handshakes accurately.
		origCerts := srv.TLS.Certificates
		srv.TLS.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			handshakes.Add(1)
			return &origCerts[0], nil
		}
		srv.TLS.Certificates = nil
		defer srv.Close()

		client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		if _, err := client.LatestPVPCDate(context.Background()); err == nil {
			t.Fatal("expected TLS verification error")
		}
		if handshakes.Load() != 1 {
			t.Fatalf("expected 1 TLS handshake attempt (no retry on cert failure), got %d", handshakes.Load())
		}
	})

	t.Run("500, 502, and 504 retry once as documented", func(t *testing.T) {
		for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout} {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) == 1 {
					w.WriteHeader(status)
					return
				}
				_, _ = w.Write([]byte("2026-12-17"))
			}))
			client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			res, err := client.LatestPVPCDate(context.Background())
			srv.Close()
			if err != nil || res.LatestDate != "2026-12-17" || hits.Load() != 2 {
				t.Fatalf("status %d expected single retry success, hits=%d res=%+v err=%v", status, hits.Load(), res, err)
			}
		}
	})
}

func TestL09PVPCDateSentinelYearRejected(t *testing.T) {
	for _, bad := range []string{"0000-01-01", `"0000-01-01"`, "1999-12-31", "2101-01-01"} {
		if _, err := decodePVPCDate([]byte(bad)); err == nil {
			t.Fatalf("expected error for sentinel/out-of-range PVPC date %s", bad)
		}
	}
	for _, good := range []string{"2026-12-17", `"2026-12-17"`} {
		got, err := decodePVPCDate([]byte(good))
		if err != nil || got != "2026-12-17" {
			t.Fatalf("decodePVPCDate(%s) = (%q, %v), want (2026-12-17, nil)", good, got, err)
		}
	}
}
