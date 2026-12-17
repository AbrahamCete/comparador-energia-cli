package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/AbrahamCete/comparador-energia-cli/internal/cnmc"
)

func TestCLIRemediationValidationZeroHits(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"resultadoComparador":[]}`))
	}))
	defer srv.Close()
	client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))

	cases := []struct {
		name string
		args []string
	}{
		// H02: gas out of RL.3 range and conflicting tariff
		{name: "H02 gas 50001 rejected", args: []string{"gas", "--postal-code", "28001", "--consumption", "50001"}},
		{name: "H02 gas 6000 with RL.1 rejected", args: []string{"gas", "--postal-code", "28001", "--consumption", "6000", "--tariff", "RL.1"}},
		// M07: 64-bit period sum overflow
		{name: "M07 period sum overflow rejected", args: []string{"electricity", "--postal-code", "28001", "--consumption-p1", "9223372036854775807", "--consumption-p2", "9223372036854775807", "--consumption-p3", "2602"}},
		// M10: punctuation-only filters
		{name: "M10 params group dashes rejected", args: []string{"params", "--group=---"}},
		{name: "M10 provinces query dots rejected", args: []string{"provinces", "--query=..."}},
		// L01: exact out-of-range power rounding into range
		{name: "L01 power below 0.1 rejected", args: []string{"electricity", "--postal-code", "28001", "--power", "0.099999999999999999"}},
		{name: "L01 power above 15.0 rejected", args: []string{"electricity", "--postal-code", "28001", "--power", "15.00000000000000001"}},
		{name: "L01 power-p2 above 15.0 rejected", args: []string{"electricity", "--postal-code", "28001", "--power-p2", "15.00000000000000001"}},
		// L02: repeated flags hiding earlier invalid values
		{name: "L02 repeated date across -- and -", args: []string{"offers", "--date=notadate", "-date=2026-01-01"}},
		{name: "L02 repeated postal code", args: []string{"electricity", "--postal-code", "99999", "--postal-code", "28001"}},
		{name: "L02 repeated consumption", args: []string{"gas", "--postal-code", "28001", "--consumption=nan", "--consumption=1900"}},
		{name: "L02 repeated boolean human", args: []string{"version", "--human", "--human=false"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			var out, errBuf bytes.Buffer
			app := &App{Version: "1.0.0", Client: client, Stdout: &out, Stderr: &errBuf}
			code := app.Run(context.Background(), tc.args)
			if code != ExitUsage {
				t.Fatalf("Run(%v) = %d, want %d (stdout=%q stderr=%q)", tc.args, code, ExitUsage, out.String(), errBuf.String())
			}
			if hits.Load() != 0 {
				t.Fatalf("expected 0 upstream hits for %v, got %d", tc.args, hits.Load())
			}
		})
	}
}

func TestCLIHumanWarningsEligibilityHistoricalAndEmptyPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/publico/ofertas/electricidad":
			_, _ = w.Write([]byte(`{
				"avisos": ["Perfil estándar aplicado\u001b[31m\u009b\u061c\u202e\u2066"],
				"resultadoComparador": [
					{"id": 180, "comercializadora": "Ref", "oferta": "PVPC Histórico", "tipoElectricidad": "PVPC", "importePrimerAnio": 702.26, "importeSegundoAnio": 0.0, "validez": "Solo PVPC"},
					{"id": 7239, "comercializadora": "MarketCo", "oferta": "Plan Condicional", "tipoElectricidad": "TE", "importePrimerAnio": 661.75, "importeSegundoAnio": 661.75, "serviciosAdicionales": true, "penalizacion": true, "validez": "Solo nuevos clientes"},
					{"id": 999, "oferta": "", "importePrimerAnio": 100}
				]
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))

	t.Run("M03/H03/M02 human output renders warnings, services, validity, discarded count, and separated historical section", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		app := &App{Version: "1.0.0", Client: client, Stdout: &out, Stderr: &errBuf}
		code := app.Run(context.Background(), []string{"electricity", "--postal-code", "28001", "--human"})
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d (stderr=%q)", code, errBuf.String())
		}
		txt := out.String()
		for _, want := range []string{
			"Upstream warning: Perfil estándar aplicado",
			"Warning:",
			"discarded",
			"Solo nuevos clientes",
			"Historical Reference",
			"PVPC Histórico",
		} {
			if !strings.Contains(txt, want) {
				t.Fatalf("human output missing %q:\n%s", want, txt)
			}
		}
		for _, forbid := range []string{"\x1b[", "\u009b", "\u061c", "\u202e", "\u2066"} {
			if strings.Contains(txt, forbid) {
				t.Fatalf("human output contained unsanitized control/BiDi %q:\n%q", forbid, txt)
			}
		}
	})

	t.Run("L03 exhausted page is distinguished from empty matching set", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		app := &App{Version: "1.0.0", Client: client, Stdout: &out, Stderr: &errBuf}
		code := app.Run(context.Background(), []string{"electricity", "--postal-code", "28001", "--offset", "5", "--human"})
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d (stderr=%q)", code, errBuf.String())
		}
		txt := out.String()
		if strings.Contains(txt, "No electricity offers match the current filters.") {
			t.Fatalf("exhausted page must not claim zero matching offers:\n%s", txt)
		}
		if !strings.Contains(strings.ToLower(txt), "page") && !strings.Contains(strings.ToLower(txt), "offset") {
			t.Fatalf("expected exhausted-page explanation:\n%s", txt)
		}
	})
}

func TestCLIH04MalformedSuccessExits1AndM06NoCanaryLeak(t *testing.T) {
	canary := "https://canary.invalid/leak?token=XYZ987"
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "H04 empty object", body: `{}`},
		{name: "H04 errorGestor", body: `{"resultadoComparador":null,"errorGestor":"Domain error"}`},
		{name: "M06 canary duplicate key", body: `{"` + canary + `":1,"` + canary + `":2}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))
			for _, humanFlag := range [][]string{nil, {"--human"}} {
				var out, errBuf bytes.Buffer
				app := &App{Version: "1.0.0", Client: client, Stdout: &out, Stderr: &errBuf}
				args := append([]string{"electricity", "--postal-code", "28001"}, humanFlag...)
				code := app.Run(context.Background(), args)
				if code != ExitUpstream {
					t.Fatalf("expected exit 1, got %d (stderr=%q)", code, errBuf.String())
				}
				if strings.Contains(errBuf.String(), "canary.invalid") || strings.Contains(errBuf.String(), "XYZ987") {
					t.Fatalf("stderr leaked untrusted canary: %q", errBuf.String())
				}
			}
		})
	}
}
