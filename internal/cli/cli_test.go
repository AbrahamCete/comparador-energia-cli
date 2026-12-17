package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/AbrahamCete/comparador-energia-cli/internal/cnmc"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("broken pipe")
}

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/publico/ofertas/electricidad":
			_, _ = w.Write([]byte(`{"avisos":null,"resultadoComparador":[{"id":1,"comercializadora":"Clean\u001b[31m\u009bEnergy","oferta":"Plan \u061c\u202e\u2066Seguro","tipoElectricidad":"TE","importePrimerAnio":550.25,"importeSegundoAnio":560.0,"verde":true,"penalizacion":false}]}`))
		case "/publico/ofertas/gas":
			_, _ = w.Write([]byte(`{"avisos":null,"resultadoComparador":[{"id":2,"comercializadora":"CUR","oferta":"TUR de gas","tipoGas":"CTUR","importePrimerAnio":501.73,"importeSegundoAnio":501.73,"penalizacion":false}]}`))
		case "/APIPublica/ofertas":
			_, _ = w.Write([]byte(`[{"nombreEmpresa":null,"nombreMarca":null,"nombreOferta":"Plan Estándar","tipoOferta":"Electricidad","estado":"Activa"}]`))
		case "/APIPublica/parametros":
			_, _ = w.Write([]byte(`[{"grupo":"Electricidad","nombre":"PRECIO_POTENCIA_PVPC","valor":"41,156426 "}]`))
		case "/publico/preciosPVPC/ultimaFecha":
			_, _ = w.Write([]byte("2026-12-17"))
		case "/publico/provincias":
			_, _ = w.Write([]byte(`[{"cp":"28000","provincia":"Madrid"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestCLICommandsAndExitCodes(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))

	tests := []struct {
		name          string
		args          []string
		wantExit      int
		wantStdoutSub string
		wantStderrSub string
		expectJSONOut bool
		forbidStdout  []string
	}{
		{name: "no args shows usage", args: nil, wantExit: ExitOK, wantStdoutSub: "comparador-energia"},
		{name: "help electricity", args: []string{"help", "electricity"}, wantExit: ExitOK, wantStdoutSub: "--postal-code"},
		{name: "help unknown fails 2", args: []string{"help", "bogus"}, wantExit: ExitUsage, wantStderrSub: "unknown help topic"},
		{name: "version json", args: []string{"version"}, wantExit: ExitOK, wantStdoutSub: "1.2.3", expectJSONOut: true},
		{name: "version human", args: []string{"version", "--human"}, wantExit: ExitOK, wantStdoutSub: "comparador-energia-cli 1.2.3"},
		{name: "electricity json", args: []string{"electricity", "--postal-code", "28001"}, wantExit: ExitOK, wantStdoutSub: `"first_year_eur": 550.25`, expectJSONOut: true},
		{name: "electricity human sanitizes ANSI C1 and BiDi", args: []string{"electricity", "--postal-code", "28001", "--human"}, wantExit: ExitOK, wantStdoutSub: "CleanEnergy", forbidStdout: []string{"\x1b[", "\u009b", "\u061c", "\u202e", "\u2066"}},
		{name: "electricity missing postal code exit 2", args: []string{"electricity"}, wantExit: ExitUsage, wantStderrSub: "--postal-code is required"},
		{name: "electricity invalid postal code exit 2", args: []string{"electricity", "--postal-code", "99999"}, wantExit: ExitUsage, wantStderrSub: "invalid postal code"},
		{name: "electricity leading zero limit rejected", args: []string{"electricity", "--postal-code", "28001", "--limit", "010"}, wantExit: ExitUsage, wantStderrSub: "leading zeros"},
		{name: "gas json", args: []string{"gas", "--postal-code", "28001", "--consumption", "6000"}, wantExit: ExitOK, wantStdoutSub: `"tariff": "RL.2"`, expectJSONOut: true},
		{name: "gas human", args: []string{"gas", "--postal-code", "28001", "--human"}, wantExit: ExitOK, wantStdoutSub: "TUR de gas"},
		{name: "offers json", args: []string{"offers", "--date", "2026-12-17"}, wantExit: ExitOK, wantStdoutSub: "Plan Estándar", expectJSONOut: true},
		{name: "offers human", args: []string{"offers", "--date", "2026-12-17", "--human"}, wantExit: ExitOK, wantStdoutSub: "CNMC Active Offers Catalog"},
		{name: "offers invalid date exit 2", args: []string{"offers", "--date", "2026-02-30"}, wantExit: ExitUsage, wantStderrSub: "invalid date"},
		{name: "params json", args: []string{"params", "--date", "17/12/2026"}, wantExit: ExitOK, wantStdoutSub: "41.156426", expectJSONOut: true},
		{name: "params human", args: []string{"params", "--human"}, wantExit: ExitOK, wantStdoutSub: "PRECIO_POTENCIA_PVPC"},
		{name: "pvpc-date json", args: []string{"pvpc-date"}, wantExit: ExitOK, wantStdoutSub: "2026-12-17", expectJSONOut: true},
		{name: "pvpc-date human", args: []string{"pvpc-date", "--human"}, wantExit: ExitOK, wantStdoutSub: "Latest CNMC PVPC Price Date: 2026-12-17"},
		{name: "provinces json", args: []string{"provinces", "--query", "Madrid"}, wantExit: ExitOK, wantStdoutSub: `"postal_code_prefix": "28"`, expectJSONOut: true},
		{name: "provinces human", args: []string{"provinces", "--human"}, wantExit: ExitOK, wantStdoutSub: "Madrid"},
		{name: "unknown command exit 2", args: []string{"unknown"}, wantExit: ExitUsage, wantStderrSub: "unknown command"},
		{name: "empty value flag rejected", args: []string{"provinces", "--query="}, wantExit: ExitUsage, wantStderrSub: "must not be empty"},
		{name: "mcp extra args exit 2", args: []string{"mcp", "extra"}, wantExit: ExitUsage, wantStderrSub: "does not accept arguments"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			app := &App{
				Version: "1.2.3",
				Client:  client,
				Stdout:  &out,
				Stderr:  &errBuf,
			}
			code := app.Run(context.Background(), tt.args)
			if code != tt.wantExit {
				t.Fatalf("Run(%v) = %d, want %d (stdout=%q stderr=%q)", tt.args, code, tt.wantExit, out.String(), errBuf.String())
			}
			if tt.wantStdoutSub != "" && !strings.Contains(out.String(), tt.wantStdoutSub) {
				t.Fatalf("stdout %q does not contain %q", out.String(), tt.wantStdoutSub)
			}
			if tt.wantStderrSub != "" && !strings.Contains(errBuf.String(), tt.wantStderrSub) {
				t.Fatalf("stderr %q does not contain %q", errBuf.String(), tt.wantStderrSub)
			}
			for _, forbidden := range tt.forbidStdout {
				if strings.Contains(out.String(), forbidden) {
					t.Fatalf("stdout contained forbidden sequence %q: %q", forbidden, out.String())
				}
			}
			if tt.expectJSONOut && !json.Valid(out.Bytes()) {
				t.Fatalf("expected valid JSON stdout, got %q", out.String())
			}
		})
	}
}

func TestStdoutWriteErrorPropagatesExit1(t *testing.T) {
	var errBuf bytes.Buffer
	app := &App{
		Version: "1.0.0",
		Stdout:  failingWriter{},
		Stderr:  &errBuf,
	}
	if code := app.Run(context.Background(), []string{"version"}); code != ExitUpstream {
		t.Fatalf("expected ExitUpstream (1) on stdout write failure, got %d", code)
	}
	if errBuf.Len() == 0 {
		t.Fatal("expected stderr diagnostics on stdout write failure")
	}
}

func TestEffectiveHumanFlagRespectsDoubleDash(t *testing.T) {
	if !EffectiveHumanFlag([]string{"--human"}) {
		t.Fatal("expected true for --human")
	}
	if EffectiveHumanFlag([]string{"--human=false"}) {
		t.Fatal("expected false for --human=false")
	}
	if EffectiveHumanFlag([]string{"--", "--human"}) {
		t.Fatal("expected false when --human appears after --")
	}
}
