package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AbrahamCete/comparador-energia-cli/internal/cnmc"
)

const initFrame = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test-client","version":"1.0"}}}`

func parseResponses(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid JSON response line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func TestMCPHandshakeToolsListAndAllSixTools(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/publico/ofertas/electricidad":
			_, _ = w.Write([]byte(`{"avisos":null,"resultadoComparador":[{"id":1,"comercializadora":"Ref","oferta":"PVPC","tipoElectricidad":"PVPC","importePrimerAnio":580.0,"importeSegundoAnio":0}]}`))
		case "/publico/ofertas/gas":
			_, _ = w.Write([]byte(`{"avisos":null,"resultadoComparador":[{"id":2,"comercializadora":"CUR","oferta":"TUR","tipoGas":"CTUR","importePrimerAnio":500.0,"importeSegundoAnio":500.0}]}`))
		case "/APIPublica/ofertas":
			_, _ = w.Write([]byte(`[{"nombreEmpresa":null,"nombreMarca":null,"nombreOferta":"Plan A","tipoOferta":"Electricidad","estado":"Activa"}]`))
		case "/APIPublica/parametros":
			_, _ = w.Write([]byte(`[{"grupo":"Electricidad","nombre":"P1","valor":"12,34"}]`))
		case "/publico/preciosPVPC/ultimaFecha":
			_, _ = w.Write([]byte("2026-12-17"))
		case "/publico/provincias":
			_, _ = w.Write([]byte(`[{"cp":"28000","provincia":"Madrid"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))

	frames := []string{
		initFrame,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"energia_compare_electricity","arguments":{"postal_code":"28001","power_kw":3.5,"consumption_kwh":2600}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"energia_compare_gas","arguments":{"postal_code":"28001","consumption_kwh":6000}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"energia_list_offers","arguments":{"date":"2026-12-17","type":"electricity"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"energia_list_params","arguments":{"date":"2026-12-17","group":"Electricidad"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"energia_pvpc_latest_date","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"energia_list_provinces","arguments":{"query":"Madrid"}}}`,
	}

	var stdout bytes.Buffer
	err := ServeStdio(context.Background(), client, "0.1.0", strings.NewReader(strings.Join(frames, "\n")+"\n"), &stdout)
	if err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}

	resps := parseResponses(t, stdout.String())
	if len(resps) != len(frames) {
		t.Fatalf("got %d responses, want %d\nraw:\n%s", len(resps), len(frames), stdout.String())
	}

	byID := map[float64]map[string]any{}
	for _, r := range resps {
		byID[r["id"].(float64)] = r
	}

	// Verify tools/list has all 6 read-only tools with hardened annotations.
	listRes := byID[3]["result"].(map[string]any)
	tools := listRes["tools"].([]any)
	if len(tools) != 6 {
		t.Fatalf("expected 6 tools, got %d", len(tools))
	}
	for _, rawTool := range tools {
		tool := rawTool.(map[string]any)
		ann := tool["annotations"].(map[string]any)
		if ann["readOnlyHint"] != true || ann["destructiveHint"] != false || ann["idempotentHint"] != true || ann["openWorldHint"] != true {
			t.Fatalf("tool %v has unexpected annotations: %+v", tool["name"], ann)
		}
	}

	// Verify all 6 tool calls succeeded without isError.
	for id := float64(4); id <= 9; id++ {
		r := byID[id]
		if r["error"] != nil {
			t.Fatalf("tool call id=%v returned RPC error: %+v", id, r["error"])
		}
		res := r["result"].(map[string]any)
		if res["isError"] == true {
			t.Fatalf("tool call id=%v returned isError=true: %+v", id, res)
		}
	}
	if hits.Load() != 6 {
		t.Fatalf("expected 6 upstream hits, got %d", hits.Load())
	}
}

func TestMCPHardeningGuards(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("2026-12-17"))
	}))
	defer srv.Close()
	client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))

	frames := []string{
		initFrame,
		// Duplicate top-level key.
		`{"jsonrpc":"2.0","jsonrpc":"2.0","id":2,"method":"ping"}`,
		// Duplicate nested key.
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"energia_list_provinces","arguments":{"query":"a","query":"b"}}}`,
		// Pre-I/O invalid postal code must return -32602 with ZERO upstream hits.
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"energia_compare_electricity","arguments":{"postal_code":"01000"}}}`,
		// Unpaired UTF-16 surrogate in argument.
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"energia_list_provinces","arguments":{"query":"\uD800"}}}`,
		// Unknown argument rejected.
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"energia_pvpc_latest_date","arguments":{"extra":1}}}`,
	}

	var stdout bytes.Buffer
	if err := ServeStdio(context.Background(), client, "0.1.0", strings.NewReader(strings.Join(frames, "\n")+"\n"), &stdout); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits for invalid MCP requests, got %d", hits.Load())
	}
	resps := parseResponses(t, stdout.String())
	if len(resps) != len(frames) {
		t.Fatalf("got %d responses, want %d", len(resps), len(frames))
	}
	// L10: Assert exact RPC error code and response ID for every hardening frame
	// (accounting for concurrent scheduling between async tools/call and synchronous parse errors).
	var nullBadReqCount int
	byID := map[float64]map[string]any{}
	for _, r := range resps[1:] {
		errObj, ok := r["error"].(map[string]any)
		if !ok {
			t.Fatalf("expected RPC error, got %+v", r)
		}
		if r["id"] == nil {
			if errObj["code"].(float64) != -32600 {
				t.Fatalf("null-id error code = %v, want -32600 (msg=%v)", errObj["code"], errObj["message"])
			}
			nullBadReqCount++
			continue
		}
		idNum, ok := r["id"].(float64)
		if !ok {
			t.Fatalf("unexpected non-numeric response id %#v", r["id"])
		}
		byID[idNum] = errObj
	}
	// Expect 2 null-id -32600 rejections (duplicate top-level key, unpaired UTF-16 surrogate in frame).
	if nullBadReqCount != 2 {
		t.Fatalf("expected 2 null-id -32600 responses, got %d (resps=%+v)", nullBadReqCount, resps)
	}
	// Expect exact -32602 responses for IDs 3, 4, and 6.
	for _, id := range []float64{3, 4, 6} {
		errObj, ok := byID[id]
		if !ok {
			t.Fatalf("missing expected error response for id=%v (resps=%+v)", id, resps)
		}
		if errObj["code"].(float64) != -32602 {
			t.Fatalf("id=%v error code = %v, want -32602 (msg=%v)", id, errObj["code"], errObj["message"])
		}
	}
}

func TestMCPInflightDuplicateIDAndCancellationVsTimeout(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
			_, _ = w.Write([]byte("2026-12-17"))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))

	t.Run("duplicate in-flight ID rejected and cancelled request suppressed", func(t *testing.T) {
		inR, inW := io.Pipe()
		var stdout bytes.Buffer
		done := make(chan error, 1)
		go func() {
			done <- serveStdio(context.Background(), client, "0.1.0", inR, &stdout, serveOptions{
				toolTimeout:     2 * time.Second,
				eofDrainTimeout: 2 * time.Second,
			})
		}()

		_, _ = io.WriteString(inW, initFrame+"\n")
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"energia_pvpc_latest_date","arguments":{}}}`+"\n")
		<-started
		// Colliding numeric spelling 10.0 while 10 is in-flight!
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":10.0,"method":"tools/call","params":{"name":"energia_pvpc_latest_date","arguments":{}}}`+"\n")
		// Cancel request 10 via notifications/cancelled -> response for 10 must be suppressed.
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":10}}`+"\n")
		_ = inW.Close()

		if err := <-done; err != nil {
			t.Fatalf("serveStdio: %v", err)
		}
		resps := parseResponses(t, stdout.String())
		// Expect init (id 1) + duplicate in-flight error (id 10.0), NOT a normal result for cancelled id 10.
		if len(resps) != 2 {
			t.Fatalf("expected 2 responses (init + dup id error), got %d: %s", len(resps), stdout.String())
		}
		errObj := resps[1]["error"].(map[string]any)
		if !strings.Contains(errObj["message"].(string), "duplicate in-flight") {
			t.Fatalf("unexpected error for colliding ID: %+v", errObj)
		}
	})

	t.Run("deadline timeout emits explicit isError timeout response", func(t *testing.T) {
		in := strings.Join([]string{
			initFrame,
			`{"jsonrpc":"2.0","id":20,"method":"tools/call","params":{"name":"energia_pvpc_latest_date","arguments":{}}}`,
		}, "\n") + "\n"
		var stdout bytes.Buffer
		err := serveStdio(context.Background(), client, "0.1.0", strings.NewReader(in), &stdout, serveOptions{
			toolTimeout:     80 * time.Millisecond,
			eofDrainTimeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("serveStdio: %v", err)
		}
		resps := parseResponses(t, stdout.String())
		if len(resps) != 2 {
			t.Fatalf("expected 2 responses, got %d: %s", len(resps), stdout.String())
		}
		res := resps[1]["result"].(map[string]any)
		if res["isError"] != true {
			t.Fatalf("expected isError=true on timeout, got %+v", res)
		}
		txt := res["content"].([]any)[0].(map[string]any)["text"].(string)
		if !strings.Contains(txt, `"timeout"`) {
			t.Fatalf("expected timeout code in tool text, got %s", txt)
		}
	})
}

func TestMCPOversizedFrameRecovery(t *testing.T) {
	huge := `{"jsonrpc":"2.0","id":2,"method":"ping","pad":"` + strings.Repeat("a", maxFrameBytes+64) + `"}`
	input := initFrame + "\n" + huge + "\n" + `{"jsonrpc":"2.0","id":3,"method":"ping"}` + "\n"
	var stdout bytes.Buffer
	if err := ServeStdio(context.Background(), cnmc.NewClient(), "0.1.0", strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	resps := parseResponses(t, stdout.String())
	if len(resps) != 3 {
		t.Fatalf("expected 3 responses (init, oversized error, recovered ping), got %d", len(resps))
	}
	if resps[1]["error"] == nil {
		t.Fatalf("expected error for oversized frame, got %+v", resps[1])
	}
	if resps[2]["error"] != nil {
		t.Fatalf("expected recovered ping to succeed, got %+v", resps[2])
	}
}
