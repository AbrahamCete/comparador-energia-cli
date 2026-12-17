package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/AbrahamCete/comparador-energia-cli/internal/cnmc"
)

const (
	defaultProtocolVersion      = "2025-06-18"
	maxFrameBytes               = 10 << 20 // 10 MiB JSON input payload per line (excluding trailing LF/CRLF)
	maxResponseFrameBytes       = 2 << 20  // 2 MiB encoded JSON-RPC output line cap (M11)
	maxWriterQueueBytes         = 8 << 20  // 8 MiB aggregate queued outbound byte cap (M11)
	maxReadAheadBytes           = 1 << 20  // 1 MiB bounded stdin read-ahead so EOF is observed under stdout backpressure (M12)
	maxReadAheadEvents          = 256
	maxRequestIDBytes           = 256 // Maximum raw JSON-RPC request id token bytes (M11)
	maxConcurrentToolCalls      = 4
	maxInflightToolCalls        = 16
	defaultToolTimeout          = 25 * time.Second
	eofDrainTimeout             = 5 * time.Second
	defaultWriteShutdownTimeout = 150 * time.Millisecond
	writerQueueCapacity         = maxInflightToolCalls + 16
	maxJSONValidationDepth      = 64
)

var supportedProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-06-18": true,
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type toolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema map[string]any  `json:"inputSchema"`
	Annotations toolAnnotations `json:"annotations"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type readEvent struct {
	line     []byte
	tooLarge bool
	err      error
}

type outboundFrame struct {
	payload  []byte
	canceled *atomic.Bool
	onDone   func()
}

type inflightEntry struct {
	token          uint64
	cancel         context.CancelFunc
	clientCanceled *atomic.Bool
}

type serveOptions struct {
	toolTimeout          time.Duration
	eofDrainTimeout      time.Duration
	writeShutdownTimeout time.Duration
}

func defaultServeOptions() serveOptions {
	return serveOptions{
		toolTimeout:          defaultToolTimeout,
		eofDrainTimeout:      eofDrainTimeout,
		writeShutdownTimeout: defaultWriteShutdownTimeout,
	}
}

// ServeStdio runs a strictly read-only MCP JSON-RPC 2.0 server over stdin/stdout.
func ServeStdio(ctx context.Context, client *cnmc.Client, version string, stdin io.Reader, stdout io.Writer) error {
	return serveStdio(ctx, client, version, stdin, stdout, defaultServeOptions())
}

func serveStdio(ctx context.Context, client *cnmc.Client, version string, stdin io.Reader, stdout io.Writer, opts serveOptions) error {
	if client == nil {
		client = cnmc.NewClient()
	}
	if version == "" {
		version = "dev"
	}
	if opts.toolTimeout <= 0 {
		opts.toolTimeout = defaultToolTimeout
	}
	if opts.eofDrainTimeout <= 0 {
		opts.eofDrainTimeout = eofDrainTimeout
	}
	if opts.writeShutdownTimeout <= 0 {
		opts.writeShutdownTimeout = defaultWriteShutdownTimeout
	}

	sessionCtx, sessionCancel := context.WithCancel(ctx)
	defer sessionCancel()

	var writeErrMu sync.Mutex
	var fatalWriteErr error
	setWriteErr := func(err error) {
		writeErrMu.Lock()
		if fatalWriteErr == nil {
			fatalWriteErr = err
		}
		writeErrMu.Unlock()
	}
	getWriteErr := func() error {
		writeErrMu.Lock()
		defer writeErrMu.Unlock()
		return fatalWriteErr
	}

	outCh := make(chan outboundFrame, writerQueueCapacity)
	writerDone := make(chan struct{})

	var queueMu sync.Mutex
	queuedBytes := 0
	queueWake := make(chan struct{}, 1)
	notifyQueueWake := func() {
		select {
		case queueWake <- struct{}{}:
		default:
		}
	}

	stdinEOF := make(chan struct{})
	eofDrainExpired := make(chan struct{})
	go func() {
		select {
		case <-stdinEOF:
			timer := time.NewTimer(opts.eofDrainTimeout)
			defer timer.Stop()
			select {
			case <-timer.C:
				close(eofDrainExpired)
			case <-sessionCtx.Done():
			}
		case <-sessionCtx.Done():
		}
	}()

	go func() {
		defer close(writerDone)
		for frame := range outCh {
			skip := frame.canceled != nil && frame.canceled.Load()
			if !skip && getWriteErr() == nil {
				if _, err := stdout.Write(frame.payload); err != nil {
					setWriteErr(err)
					sessionCancel()
				}
			}
			if frame.onDone != nil {
				frame.onDone()
			}
			queueMu.Lock()
			queuedBytes -= len(frame.payload)
			if queuedBytes < 0 {
				queuedBytes = 0
			}
			queueMu.Unlock()
			notifyQueueWake()
		}
	}()

	encodeFrame := func(resp rpcResponse) ([]byte, error) {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(resp); err != nil {
			return nil, err
		}
		payload := cnmc.EscapeJSONDisplayControls(buf.Bytes())
		if len(payload) > maxResponseFrameBytes {
			fallback := toolJSONResponse(resp.ID, map[string]any{
				"error": map[string]any{
					"code":    "response_too_large",
					"message": fmt.Sprintf("response exceeded %d-byte output limit; retry with a smaller limit or narrower filter", maxResponseFrameBytes),
				},
			}, true)
			buf.Reset()
			enc2 := json.NewEncoder(&buf)
			enc2.SetEscapeHTML(false)
			if err := enc2.Encode(fallback); err != nil {
				return nil, err
			}
			payload = cnmc.EscapeJSONDisplayControls(buf.Bytes())
		}
		return payload, nil
	}

	sendWithLifecycle := func(resp rpcResponse, canceled *atomic.Bool, onDone func()) error {
		if err := getWriteErr(); err != nil {
			return err
		}
		payload, err := encodeFrame(resp)
		if err != nil {
			return err
		}

		// Enforce aggregate queued outbound byte cap while remaining responsive to EOF timeout & cancellation.
		for {
			queueMu.Lock()
			if queuedBytes == 0 || queuedBytes+len(payload) <= maxWriterQueueBytes {
				queuedBytes += len(payload)
				queueMu.Unlock()
				break
			}
			queueMu.Unlock()
			select {
			case <-queueWake:
			case <-writerDone:
				if err := getWriteErr(); err != nil {
					return err
				}
				return io.ErrClosedPipe
			case <-eofDrainExpired:
				err := errors.New("stdout write backpressure timed out during EOF shutdown")
				setWriteErr(err)
				sessionCancel()
				return err
			case <-sessionCtx.Done():
				if werr := getWriteErr(); werr != nil {
					return werr
				}
				return sessionCtx.Err()
			}
		}

		frame := outboundFrame{
			payload:  payload,
			canceled: canceled,
			onDone:   onDone,
		}
		select {
		case outCh <- frame:
			return nil
		case <-writerDone:
			queueMu.Lock()
			queuedBytes -= len(payload)
			if queuedBytes < 0 {
				queuedBytes = 0
			}
			queueMu.Unlock()
			notifyQueueWake()
			if err := getWriteErr(); err != nil {
				return err
			}
			return io.ErrClosedPipe
		case <-eofDrainExpired:
			queueMu.Lock()
			queuedBytes -= len(payload)
			if queuedBytes < 0 {
				queuedBytes = 0
			}
			queueMu.Unlock()
			notifyQueueWake()
			err := errors.New("stdout write backpressure timed out during EOF shutdown")
			setWriteErr(err)
			sessionCancel()
			return err
		case <-sessionCtx.Done():
			queueMu.Lock()
			queuedBytes -= len(payload)
			if queuedBytes < 0 {
				queuedBytes = 0
			}
			queueMu.Unlock()
			notifyQueueWake()
			return getWriteErr()
		}
	}

	send := func(resp rpcResponse) error {
		return sendWithLifecycle(resp, nil, nil)
	}

	events := make(chan readEvent, 1)
	go readFramesBuffered(sessionCtx, stdin, events, stdinEOF)

	var inflightMu sync.Mutex
	inflight := map[string]inflightEntry{}
	var tokenSeq atomic.Uint64
	sem := make(chan struct{}, maxConcurrentToolCalls)
	var wg sync.WaitGroup
	initialized := false

	waitWorkers := func(deadline time.Time, boundedDrain bool) bool {
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		if !boundedDrain {
			sessionCancel()
			<-done
			return false
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			sessionCancel()
			<-done
			return true
		}
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-done:
			return false
		case <-ctx.Done():
			sessionCancel()
			<-done
			return false
		case <-timer.C:
			sessionCancel()
			<-done
			return true
		}
	}

	shutdown := func(drain time.Duration) error {
		boundedDrain := drain > 0
		var deadline time.Time
		if boundedDrain {
			deadline = time.Now().Add(drain)
		}
		workersTimedOut := waitWorkers(deadline, boundedDrain)
		close(outCh)

		if boundedDrain && ctx.Err() == nil {
			flushWait := time.Until(deadline)
			if flushWait < opts.writeShutdownTimeout {
				flushWait = opts.writeShutdownTimeout
			}
			timer := time.NewTimer(flushWait)
			defer timer.Stop()
			select {
			case <-writerDone:
				if werr := getWriteErr(); werr != nil {
					return werr
				}
				if workersTimedOut {
					return errors.New("in-flight tool workers timed out during EOF shutdown")
				}
				return nil
			case <-ctx.Done():
			case <-timer.C:
				sessionCancel()
				if werr := getWriteErr(); werr != nil {
					return werr
				}
				return errors.New("stdout flush timed out during EOF shutdown")
			}
		}

		timer := time.NewTimer(opts.writeShutdownTimeout)
		defer timer.Stop()
		select {
		case <-writerDone:
		case <-timer.C:
		}
		return getWriteErr()
	}

	for {
		var ev readEvent
		var ok bool
		select {
		case <-sessionCtx.Done():
			return shutdown(0)
		case ev, ok = <-events:
			if !ok {
				return shutdown(opts.eofDrainTimeout)
			}
		}

		if ev.err != nil {
			if werr := shutdown(0); werr != nil {
				return werr
			}
			return ev.err
		}
		if ev.tooLarge {
			if err := send(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: fmt.Sprintf("invalid request: frame exceeds %d-byte limit", maxFrameBytes)},
			}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		trimmed := trimJSONWhitespace(ev.line)
		if len(trimmed) == 0 {
			continue
		}
		if !utf8.Valid(trimmed) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: invalid UTF-8"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		if !json.Valid(trimmed) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: malformed JSON"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		if trimmed[0] != '{' {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: expected JSON object"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		// L05: Apply unpaired UTF-16 surrogate check uniformly to the entire incoming JSON frame.
		if cnmc.HasUnpairedSurrogateEscape(trimmed) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: unpaired UTF-16 surrogate escape"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		raw, err := parseObjectNoDuplicateKeys(trimmed)
		if err != nil {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + err.Error()}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		// L05: Reject mixed request+response envelopes carrying reserved "result" or "error" fields.
		if _, hasResult := raw["result"]; hasResult {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: `invalid request: reserved response field "result" is not allowed`}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		if _, hasErr := raw["error"]; hasErr {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: `invalid request: reserved response field "error" is not allowed`}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		extErr := error(nil)
		for k, v := range raw {
			if k == "jsonrpc" || k == "method" || k == "id" || k == "params" {
				continue
			}
			if err := validateJSONStreaming(sessionCtx, v, maxJSONValidationDepth); err != nil {
				if sessionCtx.Err() != nil {
					return shutdown(0)
				}
				extErr = err
				break
			}
		}
		if extErr != nil {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + extErr.Error()}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		var jrpc string
		if rawJrpc, ok := raw["jsonrpc"]; !ok || cnmc.HasUnpairedSurrogateEscape(rawJrpc) || json.Unmarshal(rawJrpc, &jrpc) != nil || jrpc != "2.0" {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: jsonrpc must be \"2.0\""}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		var method string
		if rawMethod, ok := raw["method"]; !ok || cnmc.HasUnpairedSurrogateEscape(rawMethod) || json.Unmarshal(rawMethod, &method) != nil || strings.TrimSpace(method) == "" {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: method must be a non-empty string"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		idRaw, hasID := raw["id"]
		if !hasID {
			if method == "notifications/cancelled" {
				if p, ok := raw["params"]; ok {
					if err := validateJSONStreaming(sessionCtx, p, maxJSONValidationDepth); err == nil {
						if key, ok := parseCancelledNotificationParams(p); ok {
							inflightMu.Lock()
							if entry, exists := inflight[key]; exists {
								entry.clientCanceled.Store(true)
								entry.cancel()
							}
							inflightMu.Unlock()
						}
					}
				}
			}
			continue
		}

		idKey, validID := canonicalRequestID(idRaw)
		if !validID {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: id must be a string or integer"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		inflightMu.Lock()
		_, dupInflight := inflight[idKey]
		inflightMu.Unlock()
		if dupInflight {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: duplicate in-flight request id"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		params, hasParams := raw["params"]
		if hasParams {
			if err := validateJSONStreaming(sessionCtx, params, maxJSONValidationDepth); err != nil {
				if sessionCtx.Err() != nil {
					return shutdown(0)
				}
				if serr := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid params: " + err.Error()}}); serr != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return serr
				}
				continue
			}
		}

		switch method {
		case "initialize":
			if initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server already initialized"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			resp, okInit := handleInitialize(idRaw, version, params, hasParams)
			if okInit {
				initialized = true
			}
			if err := send(resp); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "ping":
			if hasParams {
				if err := validateEmptyObjectParams(params); err != nil {
					if serr := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid ping params: " + err.Error()}}); serr != nil {
						if werr := shutdown(0); werr != nil {
							return werr
						}
						return serr
					}
					continue
				}
			}
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "tools/list":
			if !initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server not initialized"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if hasParams {
				if err := validateToolsListParams(params); err != nil {
					if serr := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/list params: " + err.Error()}}); serr != nil {
						if werr := shutdown(0); werr != nil {
							return werr
						}
						return serr
					}
					continue
				}
			}
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{"tools": listTools()}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "tools/call":
			if !initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server not initialized"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if !hasParams {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: missing params"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}

			reqCtx, cancel := context.WithTimeout(sessionCtx, opts.toolTimeout)
			tok := tokenSeq.Add(1)
			clientCanceled := &atomic.Bool{}

			inflightMu.Lock()
			if _, dup := inflight[idKey]; dup {
				inflightMu.Unlock()
				cancel()
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: duplicate in-flight request id"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if len(inflight) >= maxInflightToolCalls {
				inflightMu.Unlock()
				cancel()
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32000, Message: "server busy: too many concurrent tool calls"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			inflight[idKey] = inflightEntry{token: tok, cancel: cancel, clientCanceled: clientCanceled}
			inflightMu.Unlock()

			idCopy := append(json.RawMessage(nil), idRaw...)
			paramsCopy := append(json.RawMessage(nil), params...)

			wg.Add(1)
			go func() {
				defer wg.Done()
				var releaseOnce sync.Once
				releaseID := func() {
					releaseOnce.Do(func() {
						cancel()
						inflightMu.Lock()
						if cur, exists := inflight[idKey]; exists && cur.token == tok {
							delete(inflight, idKey)
						}
						inflightMu.Unlock()
					})
				}
				handedOff := false
				defer func() {
					if !handedOff {
						releaseID()
					}
				}()

				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-reqCtx.Done():
					if !clientCanceled.Load() && sessionCtx.Err() == nil && errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
						if err := sendWithLifecycle(toolJSONResponse(idCopy, map[string]any{
							"error": map[string]any{
								"code":    "timeout",
								"message": "tool call timed out waiting for execution slot",
							},
						}, true), clientCanceled, releaseID); err == nil {
							handedOff = true
						}
					}
					return
				}

				resp := handleToolCall(reqCtx, client, idCopy, paramsCopy)
				if clientCanceled.Load() || sessionCtx.Err() != nil {
					return
				}
				if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
					if err := sendWithLifecycle(toolJSONResponse(idCopy, map[string]any{
						"error": map[string]any{
							"code":    "timeout",
							"message": "tool call timed out",
						},
					}, true), clientCanceled, releaseID); err == nil {
						handedOff = true
					}
					return
				}
				if reqCtx.Err() != nil {
					return
				}
				if err := sendWithLifecycle(resp, clientCanceled, releaseID); err == nil {
					handedOff = true
				}
			}()

		default:
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", method)}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
		}
	}
}

// readFramesBuffered decouples stdin reading from dispatcher backpressure using a strictly
// bounded read-ahead queue (<= maxReadAheadEvents and <= maxReadAheadBytes) so stdin EOF is
// observed promptly even when stdout backpressure temporarily stalls frame dispatch (M12).
func readFramesBuffered(ctx context.Context, r io.Reader, out chan<- readEvent, stdinEOF chan<- struct{}) {
	defer close(out)
	rawCh := make(chan readEvent, maxReadAheadEvents)
	var (
		mu         sync.Mutex
		bufBytes   int
		queue      []readEvent
		readerDone bool
		notify     = make(chan struct{}, 1)
		spaceAvail = make(chan struct{}, 1)
	)
	ping := func(ch chan struct{}) {
		select {
		case ch <- struct{}{}:
		default:
		}
	}

	go func() {
		readFrames(ctx, r, rawCh, stdinEOF)
	}()

	go func() {
		for ev := range rawCh {
			evSize := len(ev.line)
			for {
				mu.Lock()
				if len(queue) == 0 || (len(queue) < maxReadAheadEvents && bufBytes+evSize <= maxReadAheadBytes) {
					queue = append(queue, ev)
					bufBytes += evSize
					mu.Unlock()
					ping(notify)
					break
				}
				mu.Unlock()
				select {
				case <-spaceAvail:
				case <-ctx.Done():
					return
				}
			}
		}
		mu.Lock()
		readerDone = true
		mu.Unlock()
		ping(notify)
	}()

	for {
		mu.Lock()
		if len(queue) > 0 {
			ev := queue[0]
			queue[0] = readEvent{}
			queue = queue[1:]
			bufBytes -= len(ev.line)
			if bufBytes < 0 {
				bufBytes = 0
			}
			mu.Unlock()
			ping(spaceAvail)
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
			continue
		}
		if readerDone {
			mu.Unlock()
			return
		}
		mu.Unlock()
		select {
		case <-notify:
		case <-ctx.Done():
			return
		}
	}
}

func readFrames(ctx context.Context, r io.Reader, out chan<- readEvent, stdinEOF chan<- struct{}) {
	defer close(out)
	var eofOnce sync.Once
	signalEOF := func() {
		eofOnce.Do(func() {
			if stdinEOF != nil {
				close(stdinEOF)
			}
		})
	}
	br := bufio.NewReaderSize(r, 64*1024)
	var buf bytes.Buffer

	for {
		buf.Reset()
		tooLarge := false
		for {
			chunk, err := br.ReadSlice('\n')
			if errors.Is(err, bufio.ErrBufferFull) {
				if !tooLarge {
					if buf.Len()+len(chunk) > maxFrameBytes+2 {
						tooLarge = true
						buf.Reset()
					} else {
						buf.Write(chunk)
					}
				}
				continue
			}
			if err != nil {
				if !tooLarge {
					if buf.Len()+len(chunk) > maxFrameBytes {
						tooLarge = true
						buf.Reset()
					} else {
						buf.Write(chunk)
					}
				}
				if errors.Is(err, io.EOF) {
					signalEOF()
					if tooLarge {
						select {
						case out <- readEvent{tooLarge: true}:
						case <-ctx.Done():
						}
					} else if buf.Len() > 0 {
						line := append([]byte(nil), buf.Bytes()...)
						select {
						case out <- readEvent{line: line}:
						case <-ctx.Done():
						}
					}
					return
				}
				select {
				case out <- readEvent{err: err}:
				case <-ctx.Done():
				}
				return
			}

			if !tooLarge {
				if len(chunk) > 0 && chunk[len(chunk)-1] == '\n' {
					chunk = chunk[:len(chunk)-1]
				}
				if buf.Len()+len(chunk) > maxFrameBytes+1 {
					tooLarge = true
					buf.Reset()
				} else {
					buf.Write(chunk)
					b := buf.Bytes()
					if len(b) > 0 && b[len(b)-1] == '\r' {
						buf.Truncate(len(b) - 1)
					}
					if buf.Len() > maxFrameBytes {
						tooLarge = true
						buf.Reset()
					}
				}
			}

			ev := readEvent{tooLarge: tooLarge}
			if !tooLarge {
				ev.line = append([]byte(nil), buf.Bytes()...)
			}
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
			break
		}
	}
}

func trimJSONWhitespace(b []byte) []byte {
	start := 0
	for start < len(b) && isJSONWhitespace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isJSONWhitespace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isJSONWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func canonicalRequestID(raw json.RawMessage) (string, bool) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || len(trimmed) > maxRequestIDBytes || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		if cnmc.HasUnpairedSurrogateEscape(trimmed) {
			return "", false
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", false
		}
		return "s:" + s, true
	}
	if (trimmed[0] >= '0' && trimmed[0] <= '9') || trimmed[0] == '-' {
		n, err := cnmc.ParseExactJSONInt64(trimmed)
		if err != nil {
			return "", false
		}
		return "n:" + strconv.FormatInt(n, 10), true
	}
	return "", false
}

func parseCancelledNotificationParams(raw json.RawMessage) (string, bool) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return "", false
	}
	var reqIDRaw json.RawMessage
	var hasReqID bool
	for k, v := range fields {
		switch k {
		case "requestId":
			reqIDRaw = v
			hasReqID = true
		case "reason":
			if _, err := decodeString(v, "reason"); err != nil {
				return "", false
			}
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return "", false
			}
		default:
			return "", false
		}
	}
	if !hasReqID {
		return "", false
	}
	return canonicalRequestID(reqIDRaw)
}

func parseObjectNoDuplicateKeys(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected string key")
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("duplicate key %q", key)
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		fields[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, errors.New("unterminated JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens")
	}
	return fields, nil
}

type jsonContainerFrame struct {
	kind      byte
	expectKey bool
	seenKeys  map[string]struct{}
}

func validateJSONStreaming(ctx context.Context, raw []byte, maxDepth int) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty JSON value")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	var stack []jsonContainerFrame
	tokensSeen := 0
	sawRoot := false

	for {
		if ctx != nil && tokensSeen&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if !sawRoot || len(stack) != 0 {
				return errors.New("unexpected EOF in JSON value")
			}
			return nil
		}
		if err != nil {
			return err
		}
		tokensSeen++

		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				if len(stack) >= maxDepth {
					return errors.New("JSON nesting depth exceeded")
				}
				sawRoot = true
				stack = append(stack, jsonContainerFrame{
					kind:      '{',
					expectKey: true,
					seenKeys:  make(map[string]struct{}),
				})
			case '[':
				if len(stack) >= maxDepth {
					return errors.New("JSON nesting depth exceeded")
				}
				sawRoot = true
				stack = append(stack, jsonContainerFrame{kind: '['})
			case '}':
				if len(stack) == 0 || stack[len(stack)-1].kind != '{' {
					return errors.New("mismatched closing brace")
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
					stack[len(stack)-1].expectKey = true
				}
			case ']':
				if len(stack) == 0 || stack[len(stack)-1].kind != '[' {
					return errors.New("mismatched closing bracket")
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
					stack[len(stack)-1].expectKey = true
				}
			default:
				return fmt.Errorf("unexpected JSON delimiter %q", delim)
			}
			continue
		}

		sawRoot = true
		if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
			top := &stack[len(stack)-1]
			if top.expectKey {
				key, ok := tok.(string)
				if !ok {
					return errors.New("expected string key")
				}
				if _, dup := top.seenKeys[key]; dup {
					return fmt.Errorf("duplicate key %q", key)
				}
				top.seenKeys[key] = struct{}{}
				top.expectKey = false
			} else {
				top.expectKey = true
			}
		}
	}
}

func validateMetaObject(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("_meta must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	if v, ok := fields["progressToken"]; ok && !isValidProgressToken(v) {
		return errors.New("_meta.progressToken must be a string or integer")
	}
	return nil
}

func isValidProgressToken(raw json.RawMessage) bool {
	tv := trimJSONWhitespace(raw)
	if len(tv) == 0 {
		return false
	}
	if tv[0] == '"' {
		if cnmc.HasUnpairedSurrogateEscape(tv) {
			return false
		}
		var s string
		return json.Unmarshal(tv, &s) == nil
	}
	if (tv[0] >= '0' && tv[0] <= '9') || tv[0] == '-' {
		_, err := cnmc.ParseExactJSONInt64(tv)
		return err == nil
	}
	return false
}

func validateEmptyObjectParams(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("params must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k, v := range fields {
		if k != "_meta" {
			return fmt.Errorf("unexpected parameter %q", k)
		}
		if err := validateMetaObject(v); err != nil {
			return err
		}
	}
	return nil
}

func validateToolsListParams(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("params must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k, v := range fields {
		switch k {
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return err
			}
		case "cursor":
			s, err := decodeString(v, "cursor")
			if err != nil {
				return errors.New("cursor must be a string")
			}
			if s != "" {
				return errors.New("invalid cursor: tools/list does not support pagination")
			}
		default:
			return fmt.Errorf("unexpected parameter %q", k)
		}
	}
	return nil
}

func validateClientCapabilities(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("capabilities must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	if rawRoots, ok := fields["roots"]; ok {
		tr := trimJSONWhitespace(rawRoots)
		if len(tr) == 0 || tr[0] != '{' {
			return errors.New("capabilities.roots must be a JSON object")
		}
		rootsFields, err := parseObjectNoDuplicateKeys(tr)
		if err != nil {
			return fmt.Errorf("capabilities.roots: %w", err)
		}
		if rawLC, okLC := rootsFields["listChanged"]; okLC {
			tlc := trimJSONWhitespace(rawLC)
			if !bytes.Equal(tlc, []byte("true")) && !bytes.Equal(tlc, []byte("false")) {
				return errors.New("capabilities.roots.listChanged must be a boolean")
			}
		}
	}
	for _, key := range []string{"sampling", "elicitation", "experimental"} {
		if rawVal, ok := fields[key]; ok {
			tv := trimJSONWhitespace(rawVal)
			if len(tv) == 0 || tv[0] != '{' {
				return fmt.Errorf("capabilities.%s must be a JSON object", key)
			}
		}
	}
	return nil
}

func handleInitialize(id json.RawMessage, version string, rawParams json.RawMessage, hasParams bool) (rpcResponse, bool) {
	if !hasParams {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: params object is required"}}, false
	}
	trimmed := trimJSONWhitespace(rawParams)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: expected JSON object"}}, false
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()}}, false
	}
	if rawMeta, ok := fields["_meta"]; ok {
		if err := validateMetaObject(rawMeta); err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()}}, false
		}
	}
	rawProto, okProto := fields["protocolVersion"]
	if !okProto {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: protocolVersion must be a non-empty string"}}, false
	}
	protoReq, err := decodeString(rawProto, "protocolVersion")
	if err != nil || strings.TrimSpace(protoReq) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: protocolVersion must be a non-empty string"}}, false
	}
	rawCaps, okCaps := fields["capabilities"]
	if !okCaps {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: capabilities must be a JSON object"}}, false
	}
	if err := validateClientCapabilities(rawCaps); err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()}}, false
	}
	rawClient, okClient := fields["clientInfo"]
	trimmedClient := trimJSONWhitespace(rawClient)
	if !okClient || len(trimmedClient) == 0 || trimmedClient[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo must be a JSON object"}}, false
	}
	clientFields, err := parseObjectNoDuplicateKeys(trimmedClient)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo: " + err.Error()}}, false
	}
	rn, okN := clientFields["name"]
	if !okN {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.name must be a non-empty string"}}, false
	}
	clientName, err := decodeString(rn, "clientInfo.name")
	if err != nil || strings.TrimSpace(clientName) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.name must be a non-empty string"}}, false
	}
	rv, okV := clientFields["version"]
	if !okV {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.version must be a non-empty string"}}, false
	}
	clientVer, err := decodeString(rv, "clientInfo.version")
	if err != nil || strings.TrimSpace(clientVer) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.version must be a non-empty string"}}, false
	}

	proto := defaultProtocolVersion
	if supportedProtocolVersions[protoReq] {
		proto = protoReq
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"protocolVersion": proto,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "comparador-energia-cli", "version": version},
		},
	}, true
}

func listTools() []toolDefinition {
	ro := toolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: false,
		IdempotentHint:  true,
		OpenWorldHint:   true,
	}

	return []toolDefinition{
		{
			Name:        "energia_compare_electricity",
			Description: "Compare Spanish electricity tariffs (2.0TD + regulated PVPC) using CNMC's official public web comparator for a postal code, contracted power (kW), and annual consumption (kWh). Separates historical trailing-12m PVPC references from forward ranked offers. Source: CNMC public web comparator.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"postal_code"},
				"properties": map[string]any{
					"postal_code":        map[string]any{"type": "string", "pattern": `^(0[1-9]|[1-4][0-9]|5[0-2])(00[1-9]|0[1-9][0-9]|[1-9][0-9]{2})$`, "description": "5-digit Spanish postal code (01001-52999, e.g. '28001')."},
					"tariff":             map[string]any{"type": "string", "enum": cnmc.ValidElectricityTariffs, "description": "Electricity access tariff: 2.0TD (default)."},
					"power_kw":           map[string]any{"type": "number", "minimum": cnmc.MinPowerKW, "maximum": cnmc.MaxPower20TDKW, "description": "Contracted power in kW for P1 and P2 (default 3.5; range 0.1..15.0)."},
					"power_p1_kw":        map[string]any{"type": "number", "minimum": cnmc.MinPowerKW, "maximum": cnmc.MaxPower20TDKW, "description": "Optional peak contracted power override in kW (0.1..15.0)."},
					"power_p2_kw":        map[string]any{"type": "number", "minimum": cnmc.MinPowerKW, "maximum": cnmc.MaxPower20TDKW, "description": "Optional valley contracted power override in kW (0.1..15.0)."},
					"consumption_kwh":    map[string]any{"type": "integer", "minimum": cnmc.MinConsumptionKWh, "maximum": cnmc.MaxElectricityConsumptionKWh, "description": "Annual electricity consumption in kWh (default 2600; split using CNMC's observed 2.0TD default ratios P2=floor(24.6%), P3=floor(46.8%), P1=remainder unless explicit periods are passed)."},
					"consumption_p1_kwh": map[string]any{"type": "integer", "minimum": 0, "maximum": cnmc.MaxElectricityConsumptionKWh, "description": "Optional peak period (P1) consumption in kWh (requires p1, p2, and p3 together)."},
					"consumption_p2_kwh": map[string]any{"type": "integer", "minimum": 0, "maximum": cnmc.MaxElectricityConsumptionKWh, "description": "Optional flat period (P2) consumption in kWh (requires p1, p2, and p3 together)."},
					"consumption_p3_kwh": map[string]any{"type": "integer", "minimum": 0, "maximum": cnmc.MaxElectricityConsumptionKWh, "description": "Optional valley period (P3) consumption in kWh (requires p1, p2, and p3 together)."},
					"home":               map[string]any{"type": "boolean", "description": "Residential dwelling (vivienda=true, default true)."},
					"include_services":   map[string]any{"type": "boolean", "description": "Include offers requiring additional services (default false)."},
					"include_permanence": map[string]any{"type": "boolean", "description": "Include offers with permanence commitment/penalty (default false)."},
					"green_only":         map[string]any{"type": "boolean", "description": "Filter client-side to 100% certified renewable offers (default false)."},
					"limit":              map[string]any{"type": "integer", "minimum": 0, "maximum": cnmc.MaxComparatorLimit, "description": "Maximum offers to return (default 20; 0 returns all matching after offset)."},
					"offset":             map[string]any{"type": "integer", "minimum": 0, "maximum": cnmc.MaxComparatorOffset, "description": "Number of ranked offers to skip (default 0)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "energia_compare_gas",
			Description: "Compare Spanish natural gas tariffs (including regulated TUR) within the supported RL.1-RL.3 scope (1..50000 kWh/year) using CNMC's official public web comparator. Auto-selects RL.1 (<=5000), RL.2 (5001-15000), or RL.3 (15001-50000); explicit tariff must match consumption. Source: CNMC public web comparator.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"postal_code"},
				"properties": map[string]any{
					"postal_code":        map[string]any{"type": "string", "pattern": `^(0[1-9]|[1-4][0-9]|5[0-2])(00[1-9]|0[1-9][0-9]|[1-9][0-9]{2})$`, "description": "5-digit Spanish postal code (01001-52999, e.g. '28001')."},
					"consumption_kwh":    map[string]any{"type": "integer", "minimum": cnmc.MinConsumptionKWh, "maximum": cnmc.MaxGasConsumptionKWh, "description": "Annual gas consumption in kWh (default 6000; supported RL.1-RL.3 range 1..50000)."},
					"tariff":             map[string]any{"type": "string", "enum": cnmc.ValidGasTariffs, "description": "Optional gas access tariff: RL.1 (<=5000), RL.2 (5001-15000), or RL.3 (15001-50000); must match consumption."},
					"home":               map[string]any{"type": "boolean", "description": "Residential dwelling (vivienda=true, default true)."},
					"include_services":   map[string]any{"type": "boolean", "description": "Include offers requiring additional services (default false)."},
					"include_permanence": map[string]any{"type": "boolean", "description": "Include offers with permanence commitment/penalty (default false)."},
					"limit":              map[string]any{"type": "integer", "minimum": 0, "maximum": cnmc.MaxComparatorLimit, "description": "Maximum offers to return (default 20; 0 returns all matching after offset)."},
					"offset":             map[string]any{"type": "integer", "minimum": 0, "maximum": cnmc.MaxComparatorOffset, "description": "Number of ranked offers to skip (default 0)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "energia_list_offers",
			Description: "List active Spanish energy offers from CNMC's documented OpenAPI 3.0.1 catalog (/api/APIPublica/ofertas) for a date, with optional supply type, text, renewable, and no-permanence filters. Missing upstream company/brand fields are omitted rather than fabricated.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"date":          map[string]any{"type": "string", "description": "Optional catalog date in YYYY-MM-DD or dd/MM/yyyy format (defaults to today in Europe/Madrid)."},
					"type":          map[string]any{"type": "string", "enum": cnmc.ValidOfferTypes, "description": "Optional supply type filter: electricity, gas, or combined."},
					"query":         map[string]any{"type": "string", "minLength": 1, "maxLength": cnmc.MaxQueryLength, "pattern": `\S`, "description": "Optional accent-insensitive substring search across offer name, company, brand, and description."},
					"green_only":    map[string]any{"type": "boolean", "description": "Filter to electricity offers marked as renewable (default false)."},
					"no_permanence": map[string]any{"type": "boolean", "description": "Filter to offers explicitly without permanence (default false)."},
					"limit":         map[string]any{"type": "integer", "minimum": 0, "maximum": cnmc.MaxCatalogLimit, "description": "Maximum offers to return (default 20; 0 returns all matching after offset)."},
					"offset":        map[string]any{"type": "integer", "minimum": 0, "maximum": cnmc.MaxCatalogOffset, "description": "Number of matching offers to skip (default 0)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "energia_list_params",
			Description: "List Spanish energy regulatory parameters from CNMC's documented OpenAPI 3.0.1 endpoint (/api/APIPublica/parametros) for a date, preserving raw text and cleanly parsing Spanish comma decimals into value_numeric when valid.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"date":   map[string]any{"type": "string", "description": "Optional effective date in YYYY-MM-DD or dd/MM/yyyy format (defaults to today in Europe/Madrid)."},
					"group":  map[string]any{"type": "string", "minLength": 1, "maxLength": cnmc.MaxQueryLength, "pattern": `\S`, "description": "Optional accent-insensitive filter on parameter group (e.g. 'Electricidad', 'Gas')."},
					"query":  map[string]any{"type": "string", "minLength": 1, "maxLength": cnmc.MaxQueryLength, "pattern": `\S`, "description": "Optional accent-insensitive substring filter on parameter name, group, or value."},
					"limit":  map[string]any{"type": "integer", "minimum": 0, "maximum": cnmc.MaxCatalogLimit, "description": "Maximum parameters to return (default 50; 0 returns all matching after offset)."},
					"offset": map[string]any{"type": "integer", "minimum": 0, "maximum": cnmc.MaxCatalogOffset, "description": "Number of matching parameters to skip (default 0)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "energia_pvpc_latest_date",
			Description: "Fetch the latest available PVPC regulated electricity pricing date from CNMC (/api/publico/preciosPVPC/ultimaFecha).",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{},
			},
			Annotations: ro,
		},
		{
			Name:        "energia_list_provinces",
			Description: "List Spanish provinces and their postal code prefixes from CNMC (/api/publico/provincias), with an optional accent-insensitive filter.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "minLength": 1, "maxLength": cnmc.MaxQueryLength, "pattern": `\S`, "description": "Optional accent-insensitive filter on province name or postal code prefix (e.g. 'Madrid', '28')."},
				},
			},
			Annotations: ro,
		},
	}
}

func parseStrictArgs(raw json.RawMessage, allowed map[string]bool) (map[string]json.RawMessage, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("arguments must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return nil, err
	}
	for k, v := range fields {
		if !allowed[k] {
			return nil, fmt.Errorf("unknown argument %q", k)
		}
		if bytes.Equal(trimJSONWhitespace(v), []byte("null")) {
			return nil, fmt.Errorf("argument %q must not be null", k)
		}
	}
	return fields, nil
}

func decodeString(raw json.RawMessage, name string) (string, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	if cnmc.HasUnpairedSurrogateEscape(trimmed) {
		return "", fmt.Errorf("argument %q contains an unpaired UTF-16 surrogate escape", name)
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	return s, nil
}

func decodeBool(raw json.RawMessage, name string) (bool, error) {
	trimmed := trimJSONWhitespace(raw)
	if bytes.Equal(trimmed, []byte("true")) {
		return true, nil
	}
	if bytes.Equal(trimmed, []byte("false")) {
		return false, nil
	}
	return false, fmt.Errorf("argument %q must be a boolean", name)
}

func decodeIntegral(raw json.RawMessage, name string, minVal, maxVal int) (int, error) {
	trimmed := trimJSONWhitespace(raw)
	n, err := cnmc.ParseExactJSONInt64(trimmed)
	if err != nil {
		return 0, fmt.Errorf("argument %q must be an integer", name)
	}
	if n < int64(minVal) || n > int64(maxVal) {
		return 0, fmt.Errorf("argument %q must be an integer between %d and %d", name, minVal, maxVal)
	}
	return int(n), nil
}

func decodePowerKW(raw json.RawMessage, name string) (float64, error) {
	trimmed := trimJSONWhitespace(raw)
	rat, v, err := cnmc.ParseBoundedJSONDecimal(trimmed)
	if err != nil {
		return 0, fmt.Errorf("argument %q must be a finite number", name)
	}
	if err := cnmc.ValidatePowerRat(rat, v, name); err != nil {
		return 0, err
	}
	return v, nil
}

func validateStrictMCPPostalCode(cp string) error {
	if len(cp) != 5 || cp != strings.TrimSpace(cp) {
		return fmt.Errorf("postal_code must be an exact 5-digit Spanish postal code without surrounding whitespace")
	}
	_, err := cnmc.ValidatePostalCode(cp)
	return err
}

func invalidParamsError(id json.RawMessage, msg string) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid arguments: " + msg}}
}

func toolJSONResponse(id json.RawMessage, payload any, isError bool) rpcResponse {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32603, Message: "failed to encode tool response"}}
	}
	text := strings.TrimSuffix(buf.String(), "\n")
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: toolCallResult{
			Content: []toolContent{{Type: "text", Text: text}},
			IsError: isError,
		},
	}
}

func mapDomainError(id json.RawMessage, err error) rpcResponse {
	var valErr *cnmc.ValidationError
	if errors.As(err, &valErr) {
		return invalidParamsError(id, valErr.Message)
	}
	var nfErr *cnmc.NotFoundError
	if errors.As(err, &nfErr) {
		return toolJSONResponse(id, map[string]any{
			"error": map[string]any{
				"code":    "not_found",
				"message": nfErr.Message,
			},
		}, true)
	}
	var upErr *cnmc.UpstreamError
	if errors.As(err, &upErr) {
		code := "upstream_error"
		if upErr.Blocked {
			code = "rate_limited"
		}
		errObj := map[string]any{
			"code":    code,
			"message": upErr.Error(),
		}
		if upErr.StatusCode > 0 {
			errObj["status_code"] = upErr.StatusCode
		}
		if upErr.RetryAfter != "" {
			errObj["retry_after"] = upErr.RetryAfter
		}
		return toolJSONResponse(id, map[string]any{"error": errObj}, true)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return toolJSONResponse(id, map[string]any{
			"error": map[string]any{
				"code":    "timeout",
				"message": "request timed out",
			},
		}, true)
	}
	return toolJSONResponse(id, map[string]any{
		"error": map[string]any{
			"code":    "internal_error",
			"message": err.Error(),
		},
	}, true)
}

func handleToolCall(ctx context.Context, client *cnmc.Client, id json.RawMessage, rawParams json.RawMessage) rpcResponse {
	trimmed := trimJSONWhitespace(rawParams)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: expected JSON object"}}
	}
	topFields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}}
	}
	for k, v := range topFields {
		switch k {
		case "name", "arguments":
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}}
			}
		default:
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("invalid tools/call params: unknown field %q", k)}}
		}
	}
	rawName, okName := topFields["name"]
	if !okName {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: name must be a non-empty string"}}
	}
	toolName, err := decodeString(rawName, "name")
	if err != nil || strings.TrimSpace(toolName) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: name must be a non-empty string"}}
	}
	rawArgs := topFields["arguments"]

	switch toolName {
	case "energia_compare_electricity":
		return callCompareElectricity(ctx, client, id, rawArgs)
	case "energia_compare_gas":
		return callCompareGas(ctx, client, id, rawArgs)
	case "energia_list_offers":
		return callListOffers(ctx, client, id, rawArgs)
	case "energia_list_params":
		return callListParams(ctx, client, id, rawArgs)
	case "energia_pvpc_latest_date":
		return callPVPCLatestDate(ctx, client, id, rawArgs)
	case "energia_list_provinces":
		return callListProvinces(ctx, client, id, rawArgs)
	default:
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool %q", toolName)}}
	}
}

func callCompareElectricity(ctx context.Context, client *cnmc.Client, id json.RawMessage, rawArgs json.RawMessage) rpcResponse {
	allowed := map[string]bool{
		"postal_code": true, "tariff": true,
		"power_kw": true, "power_p1_kw": true, "power_p2_kw": true,
		"consumption_kwh": true, "consumption_p1_kwh": true, "consumption_p2_kwh": true, "consumption_p3_kwh": true,
		"home": true, "include_services": true, "include_permanence": true, "green_only": true,
		"limit": true, "offset": true,
	}
	fields, err := parseStrictArgs(rawArgs, allowed)
	if err != nil {
		return invalidParamsError(id, err.Error())
	}
	rawCP, okCP := fields["postal_code"]
	if !okCP {
		return invalidParamsError(id, "postal_code is required")
	}
	cp, err := decodeString(rawCP, "postal_code")
	if err != nil {
		return invalidParamsError(id, err.Error())
	}
	if err := validateStrictMCPPostalCode(cp); err != nil {
		return invalidParamsError(id, err.Error())
	}
	opts := cnmc.ElectricityOptions{
		PostalCode: cp,
		Tariff:     "2.0TD",
		Home:       true,
		Limit:      cnmc.DefaultComparatorLimit,
	}
	if r, ok := fields["tariff"]; ok {
		v, err := decodeString(r, "tariff")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if v != "2.0TD" {
			return invalidParamsError(id, "tariff must be 2.0TD")
		}
		opts.Tariff = v
	}
	if r, ok := fields["power_kw"]; ok {
		v, err := decodePowerKW(r, "power_kw")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.PowerKW = v
		opts.PowerSet = true
	}
	if r, ok := fields["power_p1_kw"]; ok {
		v, err := decodePowerKW(r, "power_p1_kw")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.PowerP1KW = &v
	}
	if r, ok := fields["power_p2_kw"]; ok {
		v, err := decodePowerKW(r, "power_p2_kw")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.PowerP2KW = &v
	}
	if r, ok := fields["consumption_kwh"]; ok {
		v, err := decodeIntegral(r, "consumption_kwh", cnmc.MinConsumptionKWh, cnmc.MaxElectricityConsumptionKWh)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.ConsumptionKWh = v
		opts.ConsumptionSet = true
	}
	if r, ok := fields["consumption_p1_kwh"]; ok {
		v, err := decodeIntegral(r, "consumption_p1_kwh", 0, cnmc.MaxElectricityConsumptionKWh)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.ConsumptionP1KWh = &v
	}
	if r, ok := fields["consumption_p2_kwh"]; ok {
		v, err := decodeIntegral(r, "consumption_p2_kwh", 0, cnmc.MaxElectricityConsumptionKWh)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.ConsumptionP2KWh = &v
	}
	if r, ok := fields["consumption_p3_kwh"]; ok {
		v, err := decodeIntegral(r, "consumption_p3_kwh", 0, cnmc.MaxElectricityConsumptionKWh)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.ConsumptionP3KWh = &v
	}
	if r, ok := fields["home"]; ok {
		v, err := decodeBool(r, "home")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.Home = v
	}
	if r, ok := fields["include_services"]; ok {
		v, err := decodeBool(r, "include_services")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.IncludeServices = v
	}
	if r, ok := fields["include_permanence"]; ok {
		v, err := decodeBool(r, "include_permanence")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.IncludePermanence = v
	}
	if r, ok := fields["green_only"]; ok {
		v, err := decodeBool(r, "green_only")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.GreenOnly = v
	}
	if r, ok := fields["limit"]; ok {
		v, err := decodeIntegral(r, "limit", 0, cnmc.MaxComparatorLimit)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.Limit = v
	}
	if r, ok := fields["offset"]; ok {
		v, err := decodeIntegral(r, "offset", 0, cnmc.MaxComparatorOffset)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.Offset = v
	}
	if _, err := cnmc.ResolveElectricityOptions(opts); err != nil {
		return mapDomainError(id, err)
	}
	res, err := client.CompareElectricity(ctx, opts)
	if err != nil {
		return mapDomainError(id, err)
	}
	return toolJSONResponse(id, res, false)
}

func callCompareGas(ctx context.Context, client *cnmc.Client, id json.RawMessage, rawArgs json.RawMessage) rpcResponse {
	allowed := map[string]bool{
		"postal_code": true, "consumption_kwh": true, "tariff": true,
		"home": true, "include_services": true, "include_permanence": true,
		"limit": true, "offset": true,
	}
	fields, err := parseStrictArgs(rawArgs, allowed)
	if err != nil {
		return invalidParamsError(id, err.Error())
	}
	rawCP, okCP := fields["postal_code"]
	if !okCP {
		return invalidParamsError(id, "postal_code is required")
	}
	cp, err := decodeString(rawCP, "postal_code")
	if err != nil {
		return invalidParamsError(id, err.Error())
	}
	if err := validateStrictMCPPostalCode(cp); err != nil {
		return invalidParamsError(id, err.Error())
	}
	opts := cnmc.GasOptions{
		PostalCode:     cp,
		ConsumptionKWh: cnmc.DefaultGasConsumption,
		Home:           true,
		Limit:          cnmc.DefaultComparatorLimit,
	}
	if r, ok := fields["consumption_kwh"]; ok {
		v, err := decodeIntegral(r, "consumption_kwh", cnmc.MinConsumptionKWh, cnmc.MaxGasConsumptionKWh)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.ConsumptionKWh = v
	}
	if r, ok := fields["tariff"]; ok {
		v, err := decodeString(r, "tariff")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if v != "RL.1" && v != "RL.2" && v != "RL.3" {
			return invalidParamsError(id, "tariff must be RL.1, RL.2, or RL.3")
		}
		opts.Tariff = v
	}
	if r, ok := fields["home"]; ok {
		v, err := decodeBool(r, "home")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.Home = v
	}
	if r, ok := fields["include_services"]; ok {
		v, err := decodeBool(r, "include_services")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.IncludeServices = v
	}
	if r, ok := fields["include_permanence"]; ok {
		v, err := decodeBool(r, "include_permanence")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.IncludePermanence = v
	}
	if r, ok := fields["limit"]; ok {
		v, err := decodeIntegral(r, "limit", 0, cnmc.MaxComparatorLimit)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.Limit = v
	}
	if r, ok := fields["offset"]; ok {
		v, err := decodeIntegral(r, "offset", 0, cnmc.MaxComparatorOffset)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.Offset = v
	}
	if _, err := cnmc.ResolveGasOptions(opts); err != nil {
		return mapDomainError(id, err)
	}
	res, err := client.CompareGas(ctx, opts)
	if err != nil {
		return mapDomainError(id, err)
	}
	return toolJSONResponse(id, res, false)
}

func callListOffers(ctx context.Context, client *cnmc.Client, id json.RawMessage, rawArgs json.RawMessage) rpcResponse {
	allowed := map[string]bool{
		"date": true, "type": true, "query": true,
		"green_only": true, "no_permanence": true,
		"limit": true, "offset": true,
	}
	fields, err := parseStrictArgs(rawArgs, allowed)
	if err != nil {
		return invalidParamsError(id, err.Error())
	}
	opts := cnmc.OffersOptions{Limit: cnmc.DefaultCatalogLimit}
	if r, ok := fields["date"]; ok {
		v, err := decodeString(r, "date")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if strings.TrimSpace(v) == "" {
			return invalidParamsError(id, "date must not be blank")
		}
		opts.Date = v
	}
	if r, ok := fields["type"]; ok {
		v, err := decodeString(r, "type")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if v != "electricity" && v != "gas" && v != "combined" {
			return invalidParamsError(id, "type must be electricity, gas, or combined")
		}
		opts.Type = v
	}
	if r, ok := fields["query"]; ok {
		v, err := decodeString(r, "query")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if cnmc.HasInvalidInputText(v) || strings.TrimSpace(v) == "" {
			return invalidParamsError(id, "query must not be empty or contain control characters")
		}
		opts.Query = v
	}
	if r, ok := fields["green_only"]; ok {
		v, err := decodeBool(r, "green_only")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.GreenOnly = v
	}
	if r, ok := fields["no_permanence"]; ok {
		v, err := decodeBool(r, "no_permanence")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.NoPermanence = v
	}
	if r, ok := fields["limit"]; ok {
		v, err := decodeIntegral(r, "limit", 0, cnmc.MaxCatalogLimit)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.Limit = v
	}
	if r, ok := fields["offset"]; ok {
		v, err := decodeIntegral(r, "offset", 0, cnmc.MaxCatalogOffset)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.Offset = v
	}
	if _, _, _, err := cnmc.ValidateOffersOptions(opts, client.Now()); err != nil {
		return mapDomainError(id, err)
	}
	res, err := client.ListOffers(ctx, opts)
	if err != nil {
		return mapDomainError(id, err)
	}
	return toolJSONResponse(id, res, false)
}

func callListParams(ctx context.Context, client *cnmc.Client, id json.RawMessage, rawArgs json.RawMessage) rpcResponse {
	allowed := map[string]bool{
		"date": true, "group": true, "query": true, "limit": true, "offset": true,
	}
	fields, err := parseStrictArgs(rawArgs, allowed)
	if err != nil {
		return invalidParamsError(id, err.Error())
	}
	opts := cnmc.ParamsOptions{Limit: cnmc.DefaultParamsLimit}
	if r, ok := fields["date"]; ok {
		v, err := decodeString(r, "date")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if strings.TrimSpace(v) == "" {
			return invalidParamsError(id, "date must not be blank")
		}
		opts.Date = v
	}
	if r, ok := fields["group"]; ok {
		v, err := decodeString(r, "group")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if cnmc.HasInvalidInputText(v) || strings.TrimSpace(v) == "" {
			return invalidParamsError(id, "group must not be empty or contain control characters")
		}
		opts.Group = v
	}
	if r, ok := fields["query"]; ok {
		v, err := decodeString(r, "query")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if cnmc.HasInvalidInputText(v) || strings.TrimSpace(v) == "" {
			return invalidParamsError(id, "query must not be empty or contain control characters")
		}
		opts.Query = v
	}
	if r, ok := fields["limit"]; ok {
		v, err := decodeIntegral(r, "limit", 0, cnmc.MaxCatalogLimit)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.Limit = v
	}
	if r, ok := fields["offset"]; ok {
		v, err := decodeIntegral(r, "offset", 0, cnmc.MaxCatalogOffset)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts.Offset = v
	}
	if _, _, err := cnmc.ValidateParamsOptions(opts, client.Now()); err != nil {
		return mapDomainError(id, err)
	}
	res, err := client.ListParams(ctx, opts)
	if err != nil {
		return mapDomainError(id, err)
	}
	return toolJSONResponse(id, res, false)
}

func callPVPCLatestDate(ctx context.Context, client *cnmc.Client, id json.RawMessage, rawArgs json.RawMessage) rpcResponse {
	if _, err := parseStrictArgs(rawArgs, map[string]bool{}); err != nil {
		return invalidParamsError(id, err.Error())
	}
	res, err := client.LatestPVPCDate(ctx)
	if err != nil {
		return mapDomainError(id, err)
	}
	return toolJSONResponse(id, res, false)
}

func callListProvinces(ctx context.Context, client *cnmc.Client, id json.RawMessage, rawArgs json.RawMessage) rpcResponse {
	fields, err := parseStrictArgs(rawArgs, map[string]bool{"query": true})
	if err != nil {
		return invalidParamsError(id, err.Error())
	}
	query := ""
	if r, ok := fields["query"]; ok {
		v, err := decodeString(r, "query")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if cnmc.HasInvalidInputText(v) || strings.TrimSpace(v) == "" {
			return invalidParamsError(id, "query must not be empty or contain control characters")
		}
		query = v
	}
	if err := cnmc.ValidateProvincesQuery(query); err != nil {
		return mapDomainError(id, err)
	}
	res, err := client.ListProvinces(ctx, query)
	if err != nil {
		return mapDomainError(id, err)
	}
	return toolJSONResponse(id, res, false)
}
