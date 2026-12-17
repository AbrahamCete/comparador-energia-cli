package cnmc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidatePostalCode(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "valid Madrid", input: "28001", want: "28001"},
		{name: "valid lower bound Alava", input: "01001", want: "01001"},
		{name: "valid upper bound Melilla", input: "52999", want: "52999"},
		{name: "trimmed whitespace", input: " 08001 ", want: "08001"},
		{name: "province sentinel 01000 rejected", input: "01000", wantErr: true},
		{name: "province 00 rejected", input: "00001", wantErr: true},
		{name: "province 53 rejected", input: "53001", wantErr: true},
		{name: "too short", input: "2801", wantErr: true},
		{name: "non-digit", input: "2800A", wantErr: true},
		{name: "control char", input: "28001\n", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidatePostalCode(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ValidatePostalCode(%q) expected error, got %q", tt.input, got)
				}
				var valErr *ValidationError
				if !errors.As(err, &valErr) {
					t.Fatalf("expected *ValidationError, got %T", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidatePostalCode(%q) unexpected error: %v", tt.input, err)
			}
			if got != tt.want {
				t.Fatalf("ValidatePostalCode(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestNormalizeDate(t *testing.T) {
	fixedNow := time.Date(2026, 12, 17, 23, 30, 0, 0, time.UTC) // 2026-12-18 00:30 in Europe/Madrid!
	tests := []struct {
		name     string
		input    string
		wantISO  string
		wantCNMC string
		wantErr  bool
	}{
		{name: "empty uses Europe/Madrid today", input: "", wantISO: "2026-12-18", wantCNMC: "18/12/2026"},
		{name: "ISO date", input: "2026-12-17", wantISO: "2026-12-17", wantCNMC: "17/12/2026"},
		{name: "Spanish dd/MM/yyyy", input: "17/12/2026", wantISO: "2026-12-17", wantCNMC: "17/12/2026"},
		{name: "invalid calendar Feb 30", input: "2026-02-30", wantErr: true},
		{name: "invalid Spanish April 31", input: "31/04/2026", wantErr: true},
		{name: "year out of range", input: "1999-12-31", wantErr: true},
		{name: "bad format", input: "2026/12/17", wantErr: true},
		{name: "control char", input: "2026-12-17\x00", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			iso, cnmcStr, err := NormalizeDate(tt.input, fixedNow)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("NormalizeDate(%q) expected error, got (%q, %q)", tt.input, iso, cnmcStr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeDate(%q) unexpected error: %v", tt.input, err)
			}
			if iso != tt.wantISO || cnmcStr != tt.wantCNMC {
				t.Fatalf("NormalizeDate(%q) = (%q, %q), want (%q, %q)", tt.input, iso, cnmcStr, tt.wantISO, tt.wantCNMC)
			}
		})
	}
}

func TestParseSpanishFloat(t *testing.T) {
	tests := []struct {
		name   string
		raw    string
		wantOK bool
		want   float64
	}{
		{name: "comma decimal with trailing space", raw: "41,156426 ", wantOK: true, want: 41.156426},
		{name: "thousands dot and comma decimal", raw: "1.234,56", wantOK: true, want: 1234.56},
		{name: "negative comma decimal", raw: "-0,5", wantOK: true, want: -0.5},
		{name: "explicit zero", raw: "0", wantOK: true, want: 0},
		{name: "dot decimal", raw: "0.119911", wantOK: true, want: 0.119911},
		{name: "text value must not fabricate zero", raw: "Comercializadora COR", wantOK: false},
		{name: "empty must not fabricate zero", raw: "   ", wantOK: false},
		{name: "flag char S must not fabricate zero", raw: "S", wantOK: false},
		{name: "malformed multiple commas", raw: "1,2,3", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, ok := ParseSpanishFloat(tt.raw)
			if ok != tt.wantOK {
				t.Fatalf("ParseSpanishFloat(%q) ok=%v, want %v (v=%v)", tt.raw, ok, tt.wantOK, v)
			}
			if !ok {
				if v != nil {
					t.Fatalf("expected nil pointer when !ok")
				}
				return
			}
			if v == nil || *v != tt.want {
				t.Fatalf("ParseSpanishFloat(%q) = %v, want %v", tt.raw, v, tt.want)
			}
		})
	}
}

func TestResolveElectricityAndGasOptions(t *testing.T) {
	p1, p2, p3 := 700, 800, 1100
	echo, err := ResolveElectricityOptions(ElectricityOptions{
		PostalCode:       "28001",
		ConsumptionP1KWh: &p1,
		ConsumptionP2KWh: &p2,
		ConsumptionP3KWh: &p3,
		Home:             true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if echo.ConsumptionAnnualKWh != 2600 || echo.ConsumptionSplitMode != elecSplitModeExplicit {
		t.Fatalf("unexpected echo: %+v", echo)
	}

	// Default split sums exactly to annual consumption.
	echoDef, err := ResolveElectricityOptions(ElectricityOptions{
		PostalCode:     "28001",
		ConsumptionKWh: 2600,
		ConsumptionSet: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if echoDef.ConsumptionP1KWh+echoDef.ConsumptionP2KWh+echoDef.ConsumptionP3KWh != 2600 {
		t.Fatalf("default split did not sum to 2600: %+v", echoDef)
	}
	if echoDef.ConsumptionSplitMode != elecSplitModeEstimated {
		t.Fatalf("expected estimated split mode, got %q", echoDef.ConsumptionSplitMode)
	}

	// Explicit power=0 must fail closed instead of defaulting to 3.5.
	if _, err := ResolveElectricityOptions(ElectricityOptions{PostalCode: "28001", PowerKW: 0, PowerSet: true}); err == nil {
		t.Fatal("expected ValidationError for explicit power=0")
	}
	// Partial split must fail.
	if _, err := ResolveElectricityOptions(ElectricityOptions{PostalCode: "28001", ConsumptionP1KWh: &p1}); err == nil {
		t.Fatal("expected ValidationError for partial consumption split")
	}
	// Mismatched total vs split must fail.
	if _, err := ResolveElectricityOptions(ElectricityOptions{
		PostalCode:       "28001",
		ConsumptionKWh:   3000,
		ConsumptionSet:   true,
		ConsumptionP1KWh: &p1,
		ConsumptionP2KWh: &p2,
		ConsumptionP3KWh: &p3,
	}); err == nil {
		t.Fatal("expected ValidationError for mismatched annual vs p1+p2+p3")
	}

	// Gas auto tariff selection.
	for _, tc := range []struct {
		cons int
		want string
		code int
	}{
		{3000, "RL.1", 1},
		{5000, "RL.1", 1},
		{6000, "RL.2", 2},
		{15000, "RL.2", 2},
		{20000, "RL.3", 3},
	} {
		g, err := ResolveGasOptions(GasOptions{PostalCode: "28001", ConsumptionKWh: tc.cons})
		if err != nil {
			t.Fatalf("ResolveGasOptions(%d) error: %v", tc.cons, err)
		}
		if g.Tariff != tc.want || g.TariffCode != tc.code {
			t.Fatalf("ResolveGasOptions(%d) = (%s, %d), want (%s, %d)", tc.cons, g.Tariff, g.TariffCode, tc.want, tc.code)
		}
	}
}

func TestValidateLoopbackBaseURL(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "lowercase localhost", raw: "http://localhost:8080/api/", want: "http://localhost:8080/api"},
		{name: "mixed-case LOCALHOST canonicalized", raw: "HTTP://LOCALHOST:8080/api", want: "http://localhost:8080/api"},
		{name: "IPv4 loopback", raw: "http://127.0.0.1:9000", want: "http://127.0.0.1:9000"},
		{name: "IPv6 loopback", raw: "http://[::1]:9000", want: "http://[::1]:9000"},
		{name: "empty fails closed", raw: "", wantErr: true},
		{name: "whitespace fails closed", raw: "   ", wantErr: true},
		{name: "remote host blocked", raw: "https://example.com/api", wantErr: true},
		{name: "userinfo blocked", raw: "http://user:pass@127.0.0.1:8080", wantErr: true},
		{name: "query blocked", raw: "http://127.0.0.1:8080?x=1", wantErr: true},
		{name: "fragment blocked", raw: "http://127.0.0.1:8080#frag", wantErr: true},
		{name: "empty port blocked", raw: "http://127.0.0.1:", wantErr: true},
		{name: "non-http scheme blocked", raw: "file:///etc/passwd", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateLoopbackBaseURL(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ValidateLoopbackBaseURL(%q) expected error, got %q", tt.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateLoopbackBaseURL(%q) unexpected error: %v", tt.raw, err)
			}
			if got != tt.want {
				t.Fatalf("ValidateLoopbackBaseURL(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestLoopbackBypassesProxyEvenMixedCase(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxySrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "comparador-energia-cli/") {
			t.Errorf("unexpected User-Agent: %q", r.Header.Get("User-Agent"))
		}
		_, _ = w.Write([]byte("2026-12-17"))
	}))
	defer apiSrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("NO_PROXY", "")

	mixedURL := strings.Replace(apiSrv.URL, "127.0.0.1", "LOCALHOST", 1)
	validURL, err := ValidateLoopbackBaseURL(mixedURL)
	if err != nil {
		t.Fatalf("ValidateLoopbackBaseURL(%q): %v", mixedURL, err)
	}
	client := NewClient(WithBaseURL(validURL), WithRetryDelay(0))
	res, err := client.LatestPVPCDate(context.Background())
	if err != nil {
		t.Fatalf("LatestPVPCDate error: %v", err)
	}
	if res.LatestDate != "2026-12-17" {
		t.Fatalf("LatestDate = %q, want 2026-12-17", res.LatestDate)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("expected 0 proxy hits for loopback override, got %d", proxyHits.Load())
	}
}

func TestClientEndpointsAndHonestNormalization(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pathCompareElec:
			if r.URL.Query().Get("codigoPostal") != "28001" || r.URL.Query().Get("tarifa") != "4" {
				t.Errorf("unexpected electricity query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{
				"avisos": ["Perfil estándar aplicado"],
				"resultadoComparador": [
					{"id": 200, "comercializadora": "Verde SA", "oferta": "Plan Verde", "tipoElectricidad": "TE", "importePrimerAnio": 610.5, "importeSegundoAnio": 620.0, "verde": true, "penalizacion": false, "serviciosAdicionales": false, "tarifa": 4},
					{"id": 180, "comercializadora": "Comercializadora de referencia", "oferta": "PVPC Histórico", "tipoElectricidad": "PVPC", "importePrimerAnio": 578.96, "importeSegundoAnio": 0.0, "verde": false, "penalizacion": false, "serviciosAdicionales": false, "tarifa": 4}
				]
			}`))
		case pathCompareGas:
			if r.URL.Query().Get("tarifa") != "2" || r.URL.Query().Get("consumoAnualG") != "6000" {
				t.Errorf("unexpected gas query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{
				"avisos": null,
				"resultadoComparador": [
					{"id": 181, "comercializadora": "CUR", "oferta": "TUR de gas", "tipoGas": "CTUR", "importePrimerAnio": 501.73, "importeSegundoAnio": 501.73, "penalizacion": false}
				]
			}`))
		case pathPublicOffers:
			if r.URL.Query().Get("fecha") != "17/12/2026" {
				t.Errorf("unexpected fecha: %q", r.URL.Query().Get("fecha"))
			}
			_, _ = w.Write([]byte(`[
				{"nombreEmpresa": null, "nombreMarca": null, "nombreOferta": "Plan Luz", "tipoOferta": "Electricidad", "estado": "Activa", "territorio": "28999", "limitada": "Válida para cualquier consumidor", "serviciosObligatorios": false, "electricidad": {"potenciaContratadaMinima": 0, "potenciaContratadaMaxima": 15, "energiaVerde": true, "permanenciaElec": false}},
				{"nombreEmpresa": null, "nombreMarca": "MarcaGas", "nombreOferta": "Plan Gas", "tipoOferta": "Gas", "estado": "Activa", "limitada": "Oferta válida solo para nuevos clientes", "gas": {"consumoGasMinimo": 0, "consumoGasMaximo": 5000, "permanenciaGas": true}}
			]`))
		case pathPublicParams:
			_, _ = w.Write([]byte(`[
				{"grupo": "ELECTRICIDAD", "nombre": "COMERCIALIZACOR", "valor": "Comercializadora COR", "fechaInicio": "2018-12-02T23:00:00.000+00:00", "fechaFin": null},
				{"grupo": "Electricidad", "nombre": "PRECIO_POTENCIA_PVPC", "valor": "41,156426 ", "fechaInicio": "2019-01-30T23:00:00.000+00:00", "fechaFin": null}
			]`))
		case pathPVPCLatestDate:
			_, _ = w.Write([]byte(`"2026-12-17"`))
		case pathProvinces:
			_, _ = w.Write([]byte(`[{"cp": "01000", "provincia": "Álava"}, {"cp": "28000", "provincia": "Madrid"}]`))
		case pathProfiles:
			_, _ = w.Write([]byte(`[{"id": 13, "nombrePerfil": "Estandar", "descripcion": "Perfil 2.0TD", "consumoAnual": 1.0}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	ctx := context.Background()

	// Electricity separates historical PVPC from forward ranked offers, attaches PVPC note.
	elec, err := client.CompareElectricity(ctx, ElectricityOptions{PostalCode: "28001", Home: true, Limit: 10})
	if err != nil {
		t.Fatalf("CompareElectricity: %v", err)
	}
	if elec.Count != 1 || elec.Offers[0].OfferName != "Plan Verde" {
		t.Fatalf("unexpected electricity forward ordering: %+v", elec.Offers)
	}
	if len(elec.HistoricalReferences) != 1 || elec.HistoricalReferences[0].OfferName != "PVPC Histórico" {
		t.Fatalf("unexpected historical references: %+v", elec.HistoricalReferences)
	}
	if elec.Source.License != SourceLicensePublicWeb || elec.Source.EndpointType != EndpointTypePublicWeb {
		t.Fatalf("unexpected source attribution: %+v", elec.Source)
	}

	// Electricity green-only filter.
	elecGreen, err := client.CompareElectricity(ctx, ElectricityOptions{PostalCode: "28001", Home: true, GreenOnly: true, Limit: 10})
	if err != nil || elecGreen.Count != 1 || elecGreen.Offers[0].OfferName != "Plan Verde" {
		t.Fatalf("unexpected green-only result: res=%+v err=%v", elecGreen, err)
	}

	// Gas comparison.
	gas, err := client.CompareGas(ctx, GasOptions{PostalCode: "28001", ConsumptionKWh: 6000, Home: true, Limit: 10})
	if err != nil || gas.Count != 1 || gas.Query.Tariff != "RL.2" {
		t.Fatalf("unexpected gas result: res=%+v err=%v", gas, err)
	}

	// Offers: verify null nombreEmpresa is OMITTED in JSON (never fabricated!).
	offers, err := client.ListOffers(ctx, OffersOptions{Date: "2026-12-17", Limit: 10})
	if err != nil || offers.Count != 2 {
		t.Fatalf("ListOffers: res=%+v err=%v", offers, err)
	}
	rawJSON, _ := json.Marshal(offers.Offers[0])
	if strings.Contains(string(rawJSON), `"company"`) || strings.Contains(string(rawJSON), `"brand"`) {
		t.Fatalf("null company/brand must be omitted from JSON, got %s", rawJSON)
	}
	if len(offers.Notes) == 0 {
		t.Fatalf("expected note documenting upstream null nombreEmpresa")
	}

	// Params: verify text value omits value_numeric while comma decimal parses accurately.
	params, err := client.ListParams(ctx, ParamsOptions{Date: "17/12/2026", Limit: 10})
	if err != nil || params.Count != 2 {
		t.Fatalf("ListParams: res=%+v err=%v", params, err)
	}
	if params.Params[0].ValueNumeric != nil {
		t.Fatalf("text param must have nil ValueNumeric, got %v", *params.Params[0].ValueNumeric)
	}
	if params.Params[1].ValueNumeric == nil || *params.Params[1].ValueNumeric != 41.156426 {
		t.Fatalf("comma decimal param parsed incorrectly: %+v", params.Params[1])
	}

	// PVPC quoted JSON date.
	pvpc, err := client.LatestPVPCDate(ctx)
	if err != nil || pvpc.LatestDate != "2026-12-17" {
		t.Fatalf("LatestPVPCDate: res=%+v err=%v", pvpc, err)
	}

	// Provinces accent-insensitive filter.
	provs, err := client.ListProvinces(ctx, "alava")
	if err != nil || provs.Count != 1 || provs.Provinces[0].Name != "Álava" {
		t.Fatalf("ListProvinces: res=%+v err=%v", provs, err)
	}

	// Profiles.
	profs, err := client.ListProfiles(ctx)
	if err != nil || profs.Count != 1 || profs.Profiles[0].Name != "Estandar" {
		t.Fatalf("ListProfiles: res=%+v err=%v", profs, err)
	}
}

func TestClientRetryAndSecurityGuards(t *testing.T) {
	t.Run("403 and 429 fail immediately with zero retries", func(t *testing.T) {
		for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(status)
			}))
			client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			_, err := client.LatestPVPCDate(context.Background())
			srv.Close()
			if hits.Load() != 1 {
				t.Fatalf("status %d expected 1 attempt, got %d", status, hits.Load())
			}
			var upErr *UpstreamError
			if !errors.As(err, &upErr) || !upErr.Blocked || upErr.StatusCode != status {
				t.Fatalf("status %d unexpected error: %v", status, err)
			}
		}
	})

	t.Run("503 retries once when Retry-After <= 5s", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte("2026-12-17"))
		}))
		defer srv.Close()
		client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := client.LatestPVPCDate(context.Background())
		if err != nil || res.LatestDate != "2026-12-17" || hits.Load() != 2 {
			t.Fatalf("expected single retry success, hits=%d res=%+v err=%v", hits.Load(), res, err)
		}
	})

	t.Run("503 with Retry-After > 5s does not retry", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := client.LatestPVPCDate(context.Background())
		if err == nil || hits.Load() != 1 {
			t.Fatalf("expected no retry when Retry-After=60, hits=%d err=%v", hits.Load(), err)
		}
	})

	t.Run("cross-origin redirect blocked without leaking raw URL", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://evil.example.invalid/secret?token=abc", http.StatusFound)
		}))
		defer srv.Close()
		client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := client.LatestPVPCDate(context.Background())
		if err == nil {
			t.Fatal("expected redirect error")
		}
		if strings.Contains(err.Error(), "evil.example.invalid") || strings.Contains(err.Error(), "secret") {
			t.Fatalf("error leaked raw redirect URL: %v", err)
		}
	})

	t.Run("duplicate JSON keys rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`[{"cp":"28000","provincia":"Madrid","provincia":"Duplicate"}]`))
		}))
		defer srv.Close()
		client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		if _, err := client.ListProvinces(context.Background(), ""); err == nil {
			t.Fatal("expected UpstreamError for duplicate JSON keys")
		}
	})

	t.Run("all-unusable rows fail with UpstreamError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"avisos":null,"resultadoComparador":[{"id":1,"oferta":""}]}`))
		}))
		defer srv.Close()
		client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		if _, err := client.CompareGas(context.Background(), GasOptions{PostalCode: "28001", ConsumptionKWh: 6000}); err == nil {
			t.Fatal("expected UpstreamError when all upstream rows are unusable")
		}
	})

	t.Run("invalid PVPC calendar date rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("2026-02-30"))
		}))
		defer srv.Close()
		client := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		if _, err := client.LatestPVPCDate(context.Background()); err == nil {
			t.Fatal("expected UpstreamError for invalid PVPC date 2026-02-30")
		}
	})
}

func TestHasUnpairedSurrogateEscape(t *testing.T) {
	tests := []struct {
		json string
		want bool
	}{
		{`"plain"`, false},
		{`"\uD83D\uDE00"`, false},
		{`"\\uD800"`, false},
		{`"\uD800"`, true},
		{`"\uDC00"`, true},
		{`"\uD800abc"`, true},
	}
	for _, tt := range tests {
		if got := HasUnpairedSurrogateEscape([]byte(tt.json)); got != tt.want {
			t.Fatalf("HasUnpairedSurrogateEscape(%s) = %v, want %v", tt.json, got, tt.want)
		}
	}
}

func TestLiveCNMCEndpoints(t *testing.T) {
	if os.Getenv("COMPARADOR_ENERGIA_LIVE") != "1" {
		t.Skip("set COMPARADOR_ENERGIA_LIVE=1 to run live CNMC integration tests")
	}

	client := NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	t.Run("pvpc-date", func(t *testing.T) {
		res, err := client.LatestPVPCDate(ctx)
		if err != nil {
			t.Fatalf("LatestPVPCDate: %v", err)
		}
		t.Logf("latest PVPC date: %s", res.LatestDate)
	})

	t.Run("provinces", func(t *testing.T) {
		res, err := client.ListProvinces(ctx, "Madrid")
		if err != nil {
			t.Fatalf("ListProvinces: %v", err)
		}
		if res.Total < 50 || res.Count != 1 {
			t.Fatalf("unexpected provinces result: total=%d count=%d", res.Total, res.Count)
		}
	})

	t.Run("profiles", func(t *testing.T) {
		res, err := client.ListProfiles(ctx)
		if err != nil {
			t.Fatalf("ListProfiles: %v", err)
		}
		if res.Count < 1 {
			t.Fatalf("expected >= 1 profile, got %d", res.Count)
		}
	})

	t.Run("params", func(t *testing.T) {
		res, err := client.ListParams(ctx, ParamsOptions{Limit: 10})
		if err != nil {
			t.Fatalf("ListParams: %v", err)
		}
		if res.UpstreamTotal < 50 || res.Count == 0 {
			t.Fatalf("unexpected params result: upstream=%d count=%d", res.UpstreamTotal, res.Count)
		}
	})

	t.Run("offers", func(t *testing.T) {
		res, err := client.ListOffers(ctx, OffersOptions{Type: "electricity", Limit: 5})
		if err != nil {
			t.Fatalf("ListOffers: %v", err)
		}
		if res.UpstreamTotal < 50 || res.Count == 0 {
			t.Fatalf("unexpected offers result: upstream=%d count=%d", res.UpstreamTotal, res.Count)
		}
	})

	t.Run("electricity", func(t *testing.T) {
		res, err := client.CompareElectricity(ctx, ElectricityOptions{
			PostalCode:     "28001",
			PowerKW:        3.5,
			PowerSet:       true,
			ConsumptionKWh: 2600,
			ConsumptionSet: true,
			Home:           true,
			Limit:          5,
		})
		if err != nil {
			t.Fatalf("CompareElectricity: %v", err)
		}
		if res.UpstreamTotal < 10 || res.Count == 0 {
			t.Fatalf("unexpected electricity result: upstream=%d count=%d", res.UpstreamTotal, res.Count)
		}
		if res.Offers[0].FirstYearEUR == nil {
			t.Fatalf("expected non-nil first_year_eur on cheapest electricity offer: %+v", res.Offers[0])
		}
		t.Logf("cheapest electricity offer: %s (%s) = %.2f EUR", res.Offers[0].OfferName, res.Offers[0].Supplier, *res.Offers[0].FirstYearEUR)
	})

	t.Run("gas", func(t *testing.T) {
		res, err := client.CompareGas(ctx, GasOptions{
			PostalCode:     "28001",
			ConsumptionKWh: 6000,
			Home:           true,
			Limit:          5,
		})
		if err != nil {
			t.Fatalf("CompareGas: %v", err)
		}
		if res.UpstreamTotal < 5 || res.Count == 0 {
			t.Fatalf("unexpected gas result: upstream=%d count=%d", res.UpstreamTotal, res.Count)
		}
		if res.Offers[0].FirstYearEUR == nil {
			t.Fatalf("expected non-nil first_year_eur on cheapest gas offer: %+v", res.Offers[0])
		}
		t.Logf("cheapest gas offer: %s (%s) = %.2f EUR", res.Offers[0].OfferName, res.Offers[0].Supplier, *res.Offers[0].FirstYearEUR)
	})
}
