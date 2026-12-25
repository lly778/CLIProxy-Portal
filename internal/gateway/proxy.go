package gateway

import (
	"bytes"
	"cliproxy-portal/internal/agy"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/resourcecontrol"
	"cliproxy-portal/internal/service"
	"cliproxy-portal/internal/store"
)

const modelListLimit = 2 << 20

type Gateway struct {
	AGY          *agy.Client
	Resources    *resourcecontrol.Controller
	upstream     *url.URL
	keys         *service.Keys
	store        *store.Store
	vault        *Vault
	logger       *slog.Logger
	captureSlots chan struct{}
	captureTasks sync.WaitGroup
	transport    *http.Transport
	idleTimeout  time.Duration
}

func New(upstreamURL string, keys *service.Keys, st *store.Store, vault *Vault, logger *slog.Logger) (*Gateway, error) {
	upstream, err := url.Parse(upstreamURL)
	if err != nil || upstream == nil || (upstream.Scheme != "http" && upstream.Scheme != "https") || upstream.Host == "" || upstream.User != nil || upstream.RawQuery != "" || upstream.Fragment != "" {
		return nil, errors.New("CPA_UPSTREAM_URL must be a plain http(s) URL")
	}
	if keys == nil || st == nil || vault == nil {
		return nil, errors.New("gateway dependencies are incomplete")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Gateway{
		upstream: upstream, keys: keys, store: st, vault: vault, logger: logger,
		captureSlots: make(chan struct{}, 1),
		// Do not add environment proxies, compression negotiation, or connection
		// deadlines to the explicitly configured CPA upstream.
		transport: &http.Transport{DisableCompression: true, ForceAttemptHTTP2: true},
	}, nil
}

func (g *Gateway) Handler() http.Handler {
	return http.HandlerFunc(g.serveHTTP)
}

func (g *Gateway) serveProtectedHTTP(w http.ResponseWriter, r *http.Request) {
	// Snapshot once, before reading the body, so a live switch never moves an upload.
	viaRelay := g.keys.Relay.Active()
	target := g.upstream
	if viaRelay {
		u := g.keys.Relay.Target()
		target = &u
		if r.URL.Path == "/healthz" {
			w.Write([]byte("ok"))
			return
		}
		if !relayPath(r.Method, r.URL.Path) {
			http.NotFound(w, r)
			return
		}
	}
	start, source, connection := requestStart(r)
	isModelList := r.Method == http.MethodGet && (r.URL.Path == "/v1/models" || viaRelay && r.URL.Path == "/v1beta/models")
	var capture *requestCapture
	var measurement *requestMeasurement
	if isDialoguePath(r.Method, r.URL.Path) || viaRelay && relayMetered(r.Method, r.URL.Path) {
		measurement = g.startMeasurement(r, start, source)
		if watch := idleWatch(r); watch != nil {
			watch.attachMeasurement(measurement)
		}
		if measurement != nil {
			// Register before handler completion: shutdown may observe an idle
			// connection before its final-flush callback has scheduled the save.
			g.captureTasks.Add(1)
			capture = g.startCapture(r, measurement.row)
			// Preserve net/http's panic handling, including aborted streams.
			defer func() {
				panicValue := recover()
				completed := panicValue == nil && r.Context().Err() == nil
				if connection == nil {
					g.completeMeasurement(measurement, time.Now(), time.Time{}, completed)
				} else {
					connection.mu.Lock()
					connection.finish = func(end, firstWrite time.Time, failed bool) {
						g.completeMeasurement(measurement, end, firstWrite, completed && !failed)
					}
					connection.mu.Unlock()
				}
				if panicValue != nil {
					panic(panicValue)
				}
			}()
		}
		if capture != nil {
			if state, ok := r.Context().Value(resourceRequestKey{}).(*resourceRequest); ok {
				capture.resourceDone = state.lease.Finish
				state.transferred = true
			}
			defer func() {
				if idleWatch(r).expired() {
					capture.status = http.StatusGatewayTimeout
				}
				g.saveCaptureInBackground(capture)
			}()
			if r.Body != nil {
				r.Body = &teeReadCloser{Reader: io.TeeReader(r.Body, capture.request), Closer: r.Body}
			}
		}
		if measurement != nil {
			if r.Body == nil || r.Body == http.NoBody {
				measurement.requestRead()
			} else {
				r.Body = &measuredRequestBody{ReadCloser: r.Body, measurement: measurement, remaining: r.ContentLength}
			}
		}
	}
	if g.AGY != nil {
		if g.routeAGY(w, r, measurement, capture) {
			return
		}
		defer r.Body.Close()
	}
	var meter *relayMeter
	if viaRelay {
		raw := apiKey(r)
		owner, err := g.store.KeyByHash(r.Context(), cpamp.HashAPIKey(raw))
		if raw == "" || err != nil || owner.Status != "active" {
			http.Error(w, "Invalid API key", 401)
			return
		}
		if measurement != nil {
			meter = newRelayMeter(r, measurement, capture)
			defer meter.finish()
		}
		cleanup, policyErr := g.applyRelayPolicy(r, measurement)
		if cleanup != nil {
			defer cleanup()
		}
		if policyErr != nil {
			status := 400
			msg := "无法读取模型或思考强度"
			if errors.Is(policyErr, errRelayDisabled) {
				status = 403
				msg = policyErr.Error()
			}
			if measurement != nil {
				measurement.failure("model_policy", status)
			}
			if capture != nil {
				capture.status = status
			}
			http.Error(w, msg, status)
			return
		}
	} else {
		// A CPA instance that was offline during revocation may still have
		// its old copy. Reject revoked portal keys until manual sync removes it.
		if raw := apiKey(r); raw != "" && g.store != nil && g.keys.Relay != nil {
			owner, err := g.store.KeyByHash(r.Context(), cpamp.HashAPIKey(raw))
			if err != nil && !store.IsNotFound(err) {
				http.Error(w, "Key verification unavailable", http.StatusServiceUnavailable)
				return
			}
			if err == nil && owner.Status != "active" {
				http.Error(w, "Invalid API key", http.StatusUnauthorized)
				return
			}
		}
		identityCleanup, identityErr := g.applyCodexIdentityCompatibility(r)
		if identityCleanup != nil {
			defer identityCleanup()
		}
		if identityErr != nil {
			if idleWatch(r).expired() {
				writeIdleTimeout(w, r)
				return
			}
			if measurement != nil {
				measurement.failure("preparation_failed", http.StatusBadGateway)
			}
			g.logger.Warn("gateway identity buffering failed", "path", r.URL.Path, "error_type", fmt.Sprintf("%T", identityErr))
			if capture != nil {
				capture.status = http.StatusBadGateway
				capture.responseContentType = "text/plain; charset=utf-8"
				_, _ = capture.response.Write([]byte("Bad Gateway\n"))
			}
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return
		}
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(out *httputil.ProxyRequest) {
			out.SetURL(target)
			out.Out.Host = out.In.Host
			out.Out.URL.RawQuery = out.In.URL.RawQuery
			// ReverseProxy removes these before Rewrite. Preserve client values
			// without inventing forwarding metadata.
			for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if values, ok := out.In.Header[name]; ok {
					out.Out.Header[name] = append([]string(nil), values...)
				}
			}
			if viaRelay {
				out.Out.Host = target.Host
				out.Out.Header.Del("Cookie")
				out.Out.Header.Del("X-Api-Key")
				out.Out.Header.Del("X-Goog-Api-Key")
				if strings.HasPrefix(r.URL.Path, "/v1beta/") {
					query := out.Out.URL.Query()
					query.Del("key")
					out.Out.URL.RawQuery = query.Encode()
				}
				out.Out.Header.Set("Authorization", "Bearer "+apiKey(out.In))
				if meter != nil {
					out.Out.Header.Set("Accept-Encoding", "identity")
				}
			}
			if isModelList {
				out.Out.Header.Set("Accept-Encoding", "identity")
				out.Out.Header.Del("If-None-Match")
				out.Out.Header.Del("If-Modified-Since")
			}
		},
		Transport:     g.transport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if idleWatch(r).expired() {
				return errGatewayIdleTimeout
			}
			if measurement != nil {
				measurement.upstreamResponse(resp)
			}
			if viaRelay {
				if meter != nil {
					meter.observe(resp)
				}
			}
			if isModelList && resp.StatusCode == http.StatusOK {
				if viaRelay {
					return g.mergeModelList(resp, true)
				}
				return g.filterModelList(resp)
			}
			if capture != nil {
				capture.status = resp.StatusCode
				capture.responseContentType = resp.Header.Get("Content-Type")
				capture.responseContentEncoding = resp.Header.Get("Content-Encoding")
				if !viaRelay {
					capture.cpaRequestID = cpaRequestID(resp.Header.Get("X-CPA-TRACE-ID"))
				}
				if !viaRelay || !relayMediaPath(r.URL.Path) {
					resp.Body = &teeReadCloser{Reader: io.TeeReader(resp.Body, capture.response), Closer: resp.Body}
				} else {
					capture.responseContentEncoding = ""
				}
			}
			if measurement != nil && resp.Header.Get("Content-Encoding") == "" && strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
				measurement.modelResponseStarted(false)
				resp.Body = &modelStreamBody{ReadCloser: resp.Body, measurement: measurement}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if idleWatch(r).expired() {
				writeIdleTimeout(w, r)
				return
			}
			if measurement != nil {
				measurement.failure("upstream_request_failed", http.StatusBadGateway)
			}
			// Transport errors may embed full URLs (including query credentials).
			g.logger.Warn("gateway upstream request failed", "path", r.URL.Path, "error_type", fmt.Sprintf("%T", err))
			if capture != nil {
				capture.status = http.StatusBadGateway
				capture.responseContentType = "text/plain; charset=utf-8"
				_, _ = capture.response.Write([]byte("Bad Gateway\n"))
			}
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
		},
	}
	if watch := idleWatch(r); watch != nil {
		proxy.Transport = idleProgressTransport{base: g.transport, watch: watch}
	}
	proxy.ServeHTTP(w, r)
}

// Final parsing, encryption, and SQLite writes must not delay response EOF or
// prevent the client from starting its next request on the same connection.
func (g *Gateway) saveCaptureInBackground(capture *requestCapture) {
	g.captureTasks.Add(1)
	go func() {
		defer g.captureTasks.Done()
		g.finishCapture(capture)
	}()
}

// WaitCaptures is called after HTTP shutdown, or after completed requests in
// tests, so every capture has been scheduled before waiting begins.
func (g *Gateway) WaitCaptures(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		g.captureTasks.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func isDialoguePath(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	for _, suffix := range []string{"/responses", "/chat/completions", "/messages"} {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	if strings.HasPrefix(path, "/v1beta/models/") && (strings.HasSuffix(path, ":generateContent") || strings.HasSuffix(path, ":streamGenerateContent")) {
		return true
	}
	return false
}

type teeReadCloser struct {
	io.Reader
	io.Closer
}

type requestCapture struct {
	resourceDone            func()
	row                     store.GatewayCapture
	request                 *CaptureWriter
	response                *CaptureWriter
	status                  int
	responseContentType     string
	responseContentEncoding string
	requestContentEncoding  string
	cpaRequestID            string
}

func apiKey(r *http.Request) string {
	if header := strings.TrimSpace(r.Header.Get("Authorization")); len(header) > 7 && strings.EqualFold(header[:7], "Bearer ") {
		return strings.TrimSpace(header[7:])
	}
	for _, name := range []string{"X-Api-Key", "X-Goog-Api-Key"} {
		if key := strings.TrimSpace(r.Header.Get(name)); key != "" {
			return key
		}
	}
	if strings.HasPrefix(r.URL.Path, "/v1beta/") {
		return strings.TrimSpace(r.URL.Query().Get("key"))
	}
	return ""
}

func newCaptureID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func (g *Gateway) startCapture(r *http.Request, timing store.GatewayRequestTiming) *requestCapture {
	id := timing.ID
	request, err := g.vault.Create(id, "rawrequest")
	if err != nil {
		g.logger.Warn("gateway request capture unavailable", "error", err)
		return nil
	}
	response, err := g.vault.Create(id, "rawresponse")
	if err != nil {
		_, _ = request.Close()
		g.vault.Delete(id)
		g.logger.Warn("gateway response capture unavailable", "error", err)
		return nil
	}
	return &requestCapture{
		row:     store.GatewayCapture{ID: id, UserID: timing.UserID, APIKeyHash: timing.APIKeyHash, CreatedAt: timing.StartedAt.UTC(), Method: r.Method, Path: r.URL.Path, RequestContentType: r.Header.Get("Content-Type")},
		request: request, response: response, requestContentEncoding: r.Header.Get("Content-Encoding"),
	}
}

func (g *Gateway) finishCapture(capture *requestCapture) {
	if capture.resourceDone != nil {
		defer capture.resourceDone()
	}
	requestTruncated, requestErr := capture.request.Close()
	responseTruncated, responseErr := capture.response.Close()
	if requestErr != nil || responseErr != nil {
		g.vault.Delete(capture.row.ID)
		g.logger.Warn("gateway capture incomplete", "request_error", requestErr, "response_error", responseErr)
		return
	}
	g.captureSlots <- struct{}{}
	defer func() { <-g.captureSlots }()
	g.vault.LockSharedMessages()
	defer g.vault.UnlockSharedMessages()
	capture.row.RequestTruncated = requestTruncated
	capture.row.ResponseTruncated = responseTruncated
	capture.row.StatusCode = capture.status
	capture.row.ResponseContentType = capture.responseContentType
	capture.row.CPARequestID = capture.cpaRequestID
	requestRaw, err := g.vault.Read(capture.row.ID, "rawrequest")
	if err != nil {
		g.vault.Delete(capture.row.ID)
		g.logger.Warn("gateway request dialogue extraction failed", "error", err)
		return
	}
	responseRaw, err := g.vault.Read(capture.row.ID, "rawresponse")
	if err != nil {
		g.vault.Delete(capture.row.ID)
		g.logger.Warn("gateway response dialogue extraction failed", "error", err)
		return
	}
	requestRaw, requestDecodedTruncated, requestDecodeErr := decodeCaptureBody(requestRaw, capture.requestContentEncoding)
	responseRaw, responseDecodedTruncated, responseDecodeErr := decodeCaptureBody(responseRaw, capture.responseContentEncoding)
	if requestDecodeErr != nil || responseDecodeErr != nil {
		g.vault.Delete(capture.row.ID)
		g.logger.Warn("gateway capture decoding unavailable", "request_error", requestDecodeErr, "response_error", responseDecodeErr)
		return
	}
	capture.row.RequestTruncated = capture.row.RequestTruncated || requestDecodedTruncated
	capture.row.ResponseTruncated = capture.row.ResponseTruncated || responseDecodedTruncated
	var payload struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(requestRaw, &payload) == nil {
		capture.row.RequestedModel = payload.Model
	}
	var requestEvents []RecordEvent
	if relayMediaPath(capture.row.Path) && strings.HasPrefix(capture.cpaRequestID, "cpr:") {
		capture.row.RequestedModel, requestEvents = relayMediaEvents(requestRaw, capture.row.RequestContentType)
	} else {
		if model, _, ok := relayGeminiAction(capture.row.Path); ok {
			capture.row.RequestedModel = model
		}
		requestEvents = requestRecordEvents(requestRaw)
	}
	requestMessages, requestTextTruncated := limitRecordEvents(requestEvents, CaptureLimit)
	responseMessages, responseTextTruncated := limitRecordEvents(responseRecordEvents(responseRaw, capture.responseContentType), CaptureLimit)
	// Raw wire data is a temporary encrypted parsing input, never a log entry.
	for _, kind := range []string{"rawrequest", "rawresponse"} {
		if path, err := g.vault.filePath(capture.row.ID, kind); err == nil {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				g.vault.Delete(capture.row.ID)
				g.logger.Warn("gateway raw capture removal failed", "error", err)
				return
			}
		}
	}
	if len(requestMessages) == 0 && len(responseMessages) == 0 {
		return
	}
	// Empty encrypted markers identify the two sides of an indexed capture;
	// actual events are stored as shared encrypted records.
	for _, kind := range []string{"request", "response"} {
		if _, err := g.saveDialogue(capture.row.ID, kind, ""); err != nil {
			g.vault.Delete(capture.row.ID)
			g.logger.Warn("gateway dialogue marker save failed", "side", kind, "error", err)
			return
		}
	}
	capture.row.RequestContentType = StructuredCaptureContentType
	capture.row.ResponseContentType = StructuredCaptureContentType
	capture.row.RequestTruncated = capture.row.RequestTruncated || requestTextTruncated
	capture.row.ResponseTruncated = capture.row.ResponseTruncated || responseTextTruncated
	var references []store.GatewayCaptureMessage
	var newlyCreated []string
	for _, side := range []struct {
		name     string
		messages []RecordEvent
	}{{"request", requestMessages}, {"response", responseMessages}} {
		for _, message := range side.messages {
			encoded, err := json.Marshal(message)
			if err != nil {
				g.vault.Delete(capture.row.ID)
				for _, id := range newlyCreated {
					g.vault.DeleteSharedMessage(id)
				}
				g.logger.Warn("gateway structured event encoding failed", "error", err)
				return
			}
			id, created, err := g.vault.SaveSharedMessage(capture.row.UserID, StructuredMessageRole, string(encoded))
			if err != nil {
				g.vault.Delete(capture.row.ID)
				for _, id := range newlyCreated {
					g.vault.DeleteSharedMessage(id)
				}
				g.logger.Warn("gateway shared dialogue save failed", "error", err)
				return
			}
			if created {
				newlyCreated = append(newlyCreated, id)
			}
			references = append(references, store.GatewayCaptureMessage{Side: side.name, ID: id, Role: StructuredMessageRole})
		}
	}
	// The client may have disconnected, but the capture must still be indexed.
	saveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := g.store.SaveGatewayCaptureWithMessages(saveCtx, capture.row, references); err != nil {
		g.vault.Delete(capture.row.ID)
		for _, id := range newlyCreated {
			g.vault.DeleteSharedMessage(id)
		}
		g.logger.Warn("gateway capture index failed", "error", err)
		return
	}
	deleted, err := g.store.DeleteExcessGatewayCaptures(saveCtx, capture.row.UserID, 100)
	if err != nil {
		g.logger.Warn("gateway capture cleanup failed", "error", err)
		return
	}
	for _, id := range deleted.CaptureIDs {
		g.vault.Delete(id)
	}
	for _, id := range deleted.MessageIDs {
		g.vault.DeleteSharedMessage(id)
	}
}

func (g *Gateway) saveDialogue(id, kind, value string) (bool, error) {
	writer, err := g.vault.Create(id, kind)
	if err != nil {
		return false, err
	}
	_, _ = writer.Write([]byte(value))
	return writer.Close()
}

func cpaRequestID(traceID string) string {
	traceID = strings.ToLower(strings.TrimSpace(traceID))
	// CPA trace IDs end with the request ID. Recent CPA versions use a UUID
	// instead of the earlier eight-character hex ID; splitting at the last
	// hyphen would discard most of a UUID and break capture/log correlation.
	if len(traceID) >= 36 {
		part := traceID[len(traceID)-36:]
		if (len(traceID) == 36 || traceID[len(traceID)-37] == '-') && validCPAUUID(part) {
			return part
		}
	}
	part := traceID
	if index := strings.LastIndexByte(traceID, '-'); index >= 0 {
		part = traceID[index+1:]
	}
	if len(part) != 8 || !validCPAHex(part) {
		return ""
	}
	return part
}

func validCPAUUID(id string) bool {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		return false
	}
	for _, part := range []string{id[:8], id[9:13], id[14:18], id[19:23], id[24:]} {
		if !validCPAHex(part) {
			return false
		}
	}
	return true
}

func validCPAHex(part string) bool {
	for _, ch := range part {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func (g *Gateway) filterModelList(resp *http.Response) error {
	return g.mergeModelList(resp, false)
}
func (g *Gateway) mergeModelList(resp *http.Response, viaRelay bool) error {
	if resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity" {
		return errors.New("compressed model list cannot be filtered")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, modelListLimit+1))
	if err != nil || len(data) > modelListLimit {
		return errors.New("model list exceeds filtering limit")
	}
	var hidden map[string]bool
	if viaRelay {
		p, e := g.store.RelayPolicy(resp.Request.Context())
		if e != nil {
			return e
		}
		data, e = relayModelList(data, p)
		if e != nil {
			return e
		}
		resp.ContentLength = int64(len(data))
		resp.Header.Set("Content-Length", fmt.Sprint(len(data)))
		resp.Header.Del("ETag")
		resp.Header.Set("Cache-Control", "no-store")
	}
	if !viaRelay {
		hidden, err = g.keys.HiddenModelAliases(resp.Request.Context())
	}
	if err != nil {
		return fmt.Errorf("read visible models: %w", err)
	}
	var payload struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || payload.Data == nil {
		// Codex uses a rich models envelope instead of the OpenAI data array.
		if viaRelay {
			resp.Body = io.NopCloser(bytes.NewReader(data))
			return nil
		}
		return errors.New("invalid upstream model list")
	}
	filtered := make([]json.RawMessage, 0, len(payload.Data))
	catalog := make([]cpamp.Model, 0, len(payload.Data))
	for _, item := range payload.Data {
		var model struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(item, &model) != nil || model.ID == "" {
			return errors.New("invalid upstream model entry")
		}
		if !hidden[strings.ToLower(strings.TrimSpace(model.ID))] {
			filtered = append(filtered, item)
		}
		catalog = append(catalog, cpamp.Model{ID: model.ID})
	}
	// Preserve original entries and their extension fields; only append models
	// verified against CPA's current credential/registration snapshot.
	if !viaRelay {
		for _, model := range g.keys.RestoreSchedulableModels(resp.Request.Context(), catalog)[len(catalog):] {
			if hidden[strings.ToLower(strings.TrimSpace(model.ID))] {
				continue
			}
			item, err := json.Marshal(model)
			if err != nil {
				return err
			}
			filtered = append(filtered, item)
		}
	}
	if g.AGY != nil {
		owner, keyErr := g.store.KeyByHash(resp.Request.Context(), cpamp.HashAPIKey(apiKey(resp.Request)))
		if keyErr == nil && owner.Status == "active" {
			models, readErr := g.keys.AGYVisibleModels(resp.Request.Context(), owner.UserID)
			if readErr != nil {
				return readErr
			}
			for _, m := range models {
				item, _ := json.Marshal(m)
				filtered = append(filtered, item)
			}
		}
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return err
	}
	envelope["data"] = encoded
	data, err = json.Marshal(envelope)
	if err != nil {
		return err
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	resp.ContentLength = int64(len(data))
	resp.Header.Set("Content-Length", fmt.Sprint(len(data)))
	resp.Header.Set("Cache-Control", "no-store")
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("ETag")
	resp.Header.Del("Content-MD5")
	return nil
}
