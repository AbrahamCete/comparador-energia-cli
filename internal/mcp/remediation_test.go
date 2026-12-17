package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AbrahamCete/comparador-energia-cli/internal/cnmc"
)

func TestMCPRemediationValidationAndL01L05L06H02M10M11(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"resultadoComparador":[]}`))
	}))
	defer srv.Close()
	client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))

	hugeID := `"` + strings.Repeat("i", 1024*1024) + `"`
	depth64 := strings.Repeat("[", 64) + strings.Repeat("]", 64)
	depth65 := strings.Repeat("[", 65) + strings.Repeat("]", 65)

	cases := []struct {
		name     string
		frame    string
		wantErr  bool
		wantCode float64
		wantNull bool
	}{
		// H02: gas ceiling & tariff conflict
		{name: "H02 gas 50001 rejected", frame: `{"jsonrpc":"2.0","id":101,"method":"tools/call","params":{"name":"energia_compare_gas","arguments":{"postal_code":"28001","consumption_kwh":50001}}}`, wantErr: true, wantCode: -32602},
		{name: "H02 gas 6000 with RL.1 rejected", frame: `{"jsonrpc":"2.0","id":102,"method":"tools/call","params":{"name":"energia_compare_gas","arguments":{"postal_code":"28001","consumption_kwh":6000,"tariff":"RL.1"}}}`, wantErr: true, wantCode: -32602},
		// L01: exact out-of-range power
		{name: "L01 power below 0.1 rejected", frame: `{"jsonrpc":"2.0","id":103,"method":"tools/call","params":{"name":"energia_compare_electricity","arguments":{"postal_code":"28001","power_kw":0.099999999999999999}}}`, wantErr: true, wantCode: -32602},
		{name: "L01 power above 15.0 rejected", frame: `{"jsonrpc":"2.0","id":104,"method":"tools/call","params":{"name":"energia_compare_electricity","arguments":{"postal_code":"28001","power_kw":15.00000000000000001}}}`, wantErr: true, wantCode: -32602},
		// L05: unpaired surrogate in key, extension, _meta; depth 64 vs 65; mixed method+result
		{name: "L05 unpaired surrogate in key", frame: `{"jsonrpc":"2.0","id":105,"method":"ping","bad\uD800key":1}`, wantErr: true, wantCode: -32600, wantNull: true},
		{name: "L05 unpaired surrogate in extension value", frame: `{"jsonrpc":"2.0","id":106,"method":"ping","ext":"\uD800"}`, wantErr: true, wantCode: -32600, wantNull: true},
		{name: "L05 unpaired surrogate in _meta", frame: `{"jsonrpc":"2.0","id":107,"method":"ping","params":{"_meta":{"note":"\uDC00"}}}`, wantErr: true, wantCode: -32600, wantNull: true},
		{name: "L05 depth 64 extension passes", frame: `{"jsonrpc":"2.0","id":108,"method":"ping","ext":` + depth64 + `}`, wantErr: false},
		{name: "L05 depth 65 extension rejected", frame: `{"jsonrpc":"2.0","id":109,"method":"ping","ext":` + depth65 + `}`, wantErr: true, wantCode: -32600, wantNull: true},
		{name: "L05 mixed method and result rejected", frame: `{"jsonrpc":"2.0","id":110,"method":"ping","result":{}}`, wantErr: true, wantCode: -32600, wantNull: true},
		{name: "L05 mixed method and error rejected", frame: `{"jsonrpc":"2.0","id":111,"method":"ping","error":{"code":-1,"message":"x"}}`, wantErr: true, wantCode: -32600, wantNull: true},
		// L06: postal_code schema anchored 5 digits without whitespace
		{name: "L06 padded postal_code rejected", frame: `{"jsonrpc":"2.0","id":112,"method":"tools/call","params":{"name":"energia_compare_electricity","arguments":{"postal_code":" 28001 "}}}`, wantErr: true, wantCode: -32602},
		{name: "L06 padded gas postal_code rejected", frame: `{"jsonrpc":"2.0","id":113,"method":"tools/call","params":{"name":"energia_compare_gas","arguments":{"postal_code":" 28001 "}}}`, wantErr: true, wantCode: -32602},
		// M10: punctuation-only filter rejected
		{name: "M10 punctuation query rejected", frame: `{"jsonrpc":"2.0","id":114,"method":"tools/call","params":{"name":"energia_list_provinces","arguments":{"query":"..."}}}`, wantErr: true, wantCode: -32602},
		{name: "M10 punctuation group rejected", frame: `{"jsonrpc":"2.0","id":115,"method":"tools/call","params":{"name":"energia_list_params","arguments":{"group":"---"}}}`, wantErr: true, wantCode: -32602},
		// M11: 1 MiB request ID rejected and NOT reflected
		{name: "M11 oversized 1MiB request ID rejected", frame: `{"jsonrpc":"2.0","id":` + hugeID + `,"method":"ping"}`, wantErr: true, wantCode: -32600, wantNull: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			input := initFrame + "\n" + tc.frame + "\n"
			var stdout bytes.Buffer
			if err := ServeStdio(context.Background(), client, "0.1.0", strings.NewReader(input), &stdout); err != nil {
				t.Fatalf("ServeStdio: %v", err)
			}
			if hits.Load() != 0 {
				t.Fatalf("expected 0 upstream hits, got %d", hits.Load())
			}
			resps := parseResponses(t, stdout.String())
			if len(resps) != 2 {
				t.Fatalf("expected 2 responses, got %d: %s", len(resps), stdout.String())
			}
			r := resps[1]
			if !tc.wantErr {
				if r["error"] != nil {
					t.Fatalf("expected success, got error: %+v", r["error"])
				}
				return
			}
			errObj, ok := r["error"].(map[string]any)
			if !ok {
				t.Fatalf("expected RPC error, got %+v", r)
			}
			if errObj["code"].(float64) != tc.wantCode {
				t.Fatalf("error code = %v, want %v (msg=%v)", errObj["code"], tc.wantCode, errObj["message"])
			}
			if tc.wantNull && r["id"] != nil {
				t.Fatalf("expected null id, got %v", r["id"])
			}
			if len(stdout.Bytes()) > 64*1024 {
				t.Fatalf("oversized error response (%d bytes) — ID may have been reflected", len(stdout.Bytes()))
			}
		})
	}
}

func TestMCPH04MalformedSuccessAndL07DisplayControlEscaping(t *testing.T) {
	t.Run("H04 empty object and errorGestor return isError true", func(t *testing.T) {
		for _, body := range []string{`{}`, `{"resultadoComparador":null,"errorGestor":"Synthetic"}`} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))
			in := initFrame + "\n" + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"energia_compare_electricity","arguments":{"postal_code":"28001"}}}` + "\n"
			var stdout bytes.Buffer
			err := ServeStdio(context.Background(), client, "0.1.0", strings.NewReader(in), &stdout)
			srv.Close()
			if err != nil {
				t.Fatalf("ServeStdio: %v", err)
			}
			resps := parseResponses(t, stdout.String())
			res := resps[1]["result"].(map[string]any)
			if res["isError"] != true {
				t.Fatalf("body %s expected isError=true, got %+v", body, res)
			}
		}
	})

	t.Run("L07 raw C1 and BiDi controls escaped on wire while preserving parsed values", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"resultadoComparador":[{"id":1,"comercializadora":"Co\u009b\u061c","oferta":"Plan\u202e\u2066X","tipoElectricidad":"TE","importePrimerAnio":500}]}`))
		}))
		defer srv.Close()
		client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))
		in := initFrame + "\n" + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"energia_compare_electricity","arguments":{"postal_code":"28001"}}}` + "\n"
		var stdout bytes.Buffer
		if err := ServeStdio(context.Background(), client, "0.1.0", strings.NewReader(in), &stdout); err != nil {
			t.Fatalf("ServeStdio: %v", err)
		}
		rawWire := stdout.String()
		for _, rawCtrl := range []string{"\u009b", "\u061c", "\u202e", "\u2066"} {
			if strings.Contains(rawWire, rawCtrl) {
				t.Fatalf("MCP wire output contained literal raw display control %q", rawCtrl)
			}
		}
		// Parsed JSON must still decode cleanly to the exact original strings.
		resps := parseResponses(t, rawWire)
		text := resps[1]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		var decoded cnmc.ElectricityComparisonResult
		if err := json.Unmarshal([]byte(text), &decoded); err != nil {
			t.Fatalf("failed to decode tool text: %v", err)
		}
		if decoded.Offers[0].Supplier != "Co\u009b\u061c" || decoded.Offers[0].OfferName != "Plan\u202e\u2066X" {
			t.Fatalf("parsed values altered: supplier=%q offer=%q", decoded.Offers[0].Supplier, decoded.Offers[0].OfferName)
		}
	})
}

func TestMCPM11OutputByteLimitReturnsDeterministicError(t *testing.T) {
	t.Run("1.7 MiB angle-bracket fixture stays compact without HTML expansion", func(t *testing.T) {
		bigVal := strings.Repeat("<", 1700000)
		body := `[{"grupo":"G","nombre":"BIG","valor":"` + bigVal + `"}]`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))
		in := initFrame + "\n" + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"energia_list_params","arguments":{"date":"2026-12-17"}}}` + "\n"
		var stdout bytes.Buffer
		if err := ServeStdio(context.Background(), client, "0.1.0", strings.NewReader(in), &stdout); err != nil {
			t.Fatalf("ServeStdio: %v", err)
		}
		resps := parseResponses(t, stdout.String())
		if len(resps) != 2 {
			t.Fatalf("expected 2 valid JSON lines, got %d", len(resps))
		}
		for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
			if len(line) > maxResponseFrameBytes {
				t.Fatalf("response line exceeded %d-byte cap: got %d bytes", maxResponseFrameBytes, len(line))
			}
		}
	})

	t.Run("3 MiB payload exceeds output byte cap and returns deterministic pagination error", func(t *testing.T) {
		bigVal := strings.Repeat("X", 3*1024*1024)
		body := `[{"grupo":"G","nombre":"HUGE","valor":"` + bigVal + `"}]`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))
		in := initFrame + "\n" + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"energia_list_params","arguments":{"date":"2026-12-17"}}}` + "\n"
		var stdout bytes.Buffer
		if err := ServeStdio(context.Background(), client, "0.1.0", strings.NewReader(in), &stdout); err != nil {
			t.Fatalf("ServeStdio: %v", err)
		}
		resps := parseResponses(t, stdout.String())
		if len(resps) != 2 {
			t.Fatalf("expected 2 valid JSON lines, got %d", len(resps))
		}
		res := resps[1]["result"].(map[string]any)
		if res["isError"] != true {
			t.Fatalf("expected isError=true for oversized output, got %+v", res)
		}
		txt := res["content"].([]any)[0].(map[string]any)["text"].(string)
		if !strings.Contains(txt, "response_too_large") || !strings.Contains(txt, "limit") {
			t.Fatalf("expected response_too_large pagination guidance, got %s", txt)
		}
	})
}

type blockingWriter struct {
	mu          sync.Mutex
	blockAfter  int
	writes      int
	unblockCh   chan struct{}
	unblockOnce sync.Once
	buf         bytes.Buffer
	blockedCh   chan struct{}
}

func newBlockingWriter(blockAfter int) *blockingWriter {
	return &blockingWriter{
		blockAfter: blockAfter,
		unblockCh:  make(chan struct{}),
		blockedCh:  make(chan struct{}, 1),
	}
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	shouldBlock := w.writes > w.blockAfter
	w.mu.Unlock()
	if shouldBlock {
		select {
		case w.blockedCh <- struct{}{}:
		default:
		}
		<-w.unblockCh
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *blockingWriter) Unblock() {
	w.unblockOnce.Do(func() { close(w.unblockCh) })
}

func TestMCPM12BackpressureEOFDrainAndSlowHTTPClassification(t *testing.T) {
	t.Run("M12 backpressure with saturated queue terminates on stdin EOF within drain timeout", func(t *testing.T) {
		bw := newBlockingWriter(1) // allow init reply, block subsequent writes
		defer bw.Unblock()

		var in strings.Builder
		in.WriteString(initFrame + "\n")
		for i := 2; i <= 50; i++ {
			in.WriteString(`{"jsonrpc":"2.0","id":` + string(rune('0'+(i%10))) + `,"method":"ping"}` + "\n")
		}
		// Distinct IDs 2..50 so all pings enqueue and saturate writer queue.
		in.Reset()
		in.WriteString(initFrame + "\n")
		for i := 2; i <= 50; i++ {
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": i, "method": "ping"})
			in.Write(b)
			in.WriteByte('\n')
		}

		done := make(chan error, 1)
		go func() {
			done <- serveStdio(context.Background(), cnmc.NewClient(), "0.1.0", strings.NewReader(in.String()), bw, serveOptions{
				toolTimeout:          1 * time.Second,
				eofDrainTimeout:      250 * time.Millisecond,
				writeShutdownTimeout: 100 * time.Millisecond,
			})
		}()

		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("expected stdout backpressure/timeout error on blocked writer")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("M12: backpressure defeated EOF drain and hung dispatcher")
		}
	})

	t.Run("M12 slow HTTP worker timeout during EOF is NOT mislabeled as stdout flush timeout", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
				_, _ = w.Write([]byte("2026-12-17"))
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))
		in := initFrame + "\n" + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"energia_pvpc_latest_date","arguments":{}}}` + "\n"
		var stdout bytes.Buffer
		err := serveStdio(context.Background(), client, "0.1.0", strings.NewReader(in), &stdout, serveOptions{
			toolTimeout:          5 * time.Second,
			eofDrainTimeout:      150 * time.Millisecond,
			writeShutdownTimeout: 100 * time.Millisecond,
		})
		if err == nil {
			t.Fatal("expected worker drain timeout error")
		}
		if strings.Contains(strings.ToLower(err.Error()), "stdout flush") {
			t.Fatalf("slow HTTP worker drain was mislabeled as stdout flush timeout: %v", err)
		}
	})
}

func TestMCPL04ActiveIDHeldThroughWriteAndQueuedReplyCancelled(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("2026-12-17"))
	}))
	defer srv.Close()
	client := cnmc.NewClient(cnmc.WithBaseURL(srv.URL), cnmc.WithRetryDelay(0))

	t.Run("reusing ID while first reply is blocked in stdout write is rejected", func(t *testing.T) {
		bw := newBlockingWriter(1) // write 1 = init passes; write 2 = id 7 reply blocks in stdout.Write!
		inR, inW := io.Pipe()
		done := make(chan error, 1)
		go func() {
			done <- serveStdio(context.Background(), client, "0.1.0", inR, bw, serveOptions{
				toolTimeout:          2 * time.Second,
				eofDrainTimeout:      2 * time.Second,
				writeShutdownTimeout: 200 * time.Millisecond,
			})
		}()

		_, _ = io.WriteString(inW, initFrame+"\n")
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"energia_pvpc_latest_date","arguments":{}}}`+"\n")
		// Wait until reply for ID 7 is actively blocked inside stdout.Write.
		select {
		case <-bw.blockedCh:
		case <-time.After(2 * time.Second):
			bw.Unblock()
			t.Fatal("timed out waiting for ID 7 write to block")
		}
		// Now reuse ID 7 while first reply has NOT completed delivery!
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"energia_pvpc_latest_date","arguments":{}}}`+"\n")
		time.Sleep(80 * time.Millisecond)
		bw.Unblock()
		_ = inW.Close()

		if err := <-done; err != nil {
			t.Fatalf("serveStdio: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("L04: expected only 1 upstream GET (duplicate ID 7 must be rejected while undelivered), got %d", hits.Load())
		}
		resps := parseResponses(t, bw.buf.String())
		foundDupErr := false
		for _, r := range resps {
			if errObj, ok := r["error"].(map[string]any); ok && strings.Contains(errObj["message"].(string), "duplicate in-flight") {
				foundDupErr = true
			}
		}
		if !foundDupErr {
			t.Fatalf("expected duplicate in-flight error for reused ID 7, got: %s", bw.buf.String())
		}
	})

	t.Run("canceling request while reply is queued behind stalled write suppresses queued reply", func(t *testing.T) {
		hits.Store(0)
		bw := newBlockingWriter(1) // write 1 = init passes; write 2 = ping blocks!
		inR, inW := io.Pipe()
		done := make(chan error, 1)
		go func() {
			done <- serveStdio(context.Background(), client, "0.1.0", inR, bw, serveOptions{
				toolTimeout:          2 * time.Second,
				eofDrainTimeout:      2 * time.Second,
				writeShutdownTimeout: 200 * time.Millisecond,
			})
		}()

		_, _ = io.WriteString(inW, initFrame+"\n")
		// Send ping (id 2) to occupy and block the writer goroutine.
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":2,"method":"ping"}`+"\n")
		select {
		case <-bw.blockedCh:
		case <-time.After(2 * time.Second):
			bw.Unblock()
			t.Fatal("timed out waiting for ping write to block")
		}
		// Now send tool call (id 99): HTTP completes immediately and queues reply in outCh behind blocked ping.
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"energia_pvpc_latest_date","arguments":{}}}`+"\n")
		time.Sleep(100 * time.Millisecond)
		// Cancel id 99 while its reply is sitting queued in outCh!
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":99}}`+"\n")
		time.Sleep(80 * time.Millisecond)
		bw.Unblock()
		_ = inW.Close()

		if err := <-done; err != nil {
			t.Fatalf("serveStdio: %v", err)
		}
		resps := parseResponses(t, bw.buf.String())
		for _, r := range resps {
			if id, ok := r["id"].(float64); ok && id == 99 {
				t.Fatalf("L04: queued reply for canceled ID 99 should have been suppressed, got: %+v", r)
			}
		}
	})
}
