package wirecapture

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
)

const (
	CaptureEvent = "wire.capture"
	drainBudget  = 10 * time.Second
	maxBodyBytes = 64 << 20
)

type Limits struct {
	MaxBodyBytes     int64
	MaxInFlightBytes int64
	MaxQueued        int
}

var DefaultLimits = Limits{MaxBodyBytes: maxBodyBytes, MaxInFlightBytes: 256 << 20, MaxQueued: 256}

var requestHeaders = map[string]bool{
	"Anthropic-Beta": true, "Anthropic-Version": true, "Content-Encoding": true, "Content-Type": true, "Openai-Beta": true, "Originator": true, "Session_id": true, "Traceparent": true, "User-Agent": true, "X-Claude-Code-Session-Id": true, "X-Client-Request-Id": true,
}

var responseHeaders = map[string]bool{
	"Content-Encoding": true, "Content-Type": true, "Request-Id": true, "Retry-After": true, "X-Request-Id": true, "X-Should-Retry": true,
}

var responseHeaderPrefixes = []string{"Anthropic-Ratelimit-", "X-Codex-", "X-Ratelimit-"}

type Stats struct {
	Stored uint64 `json:"stored"`
	Failed uint64 `json:"failed"`
}

type snapshot struct {
	Instance string `json:"instance"`
	Enabled  bool   `json:"enabled"`
	Stats
}

type pendingWrite struct {
	exchange *Exchange
	request  []byte
	response []byte
}

type Recorder struct {
	root      *evidence.Root
	run       string
	enabled   bool
	limits    Limits
	store     *store
	instance  string
	inFlight  atomic.Int64
	stored    atomic.Uint64
	failed    atomic.Uint64
	reportMu  sync.Mutex
	reported  uint64
	gate      sync.Mutex
	closed    bool
	sealed    bool
	open      int
	idle      chan struct{}
	queue     chan pendingWrite
	abandon   atomic.Bool
	writerEnd chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func Open(root *evidence.Root, run string, settings Settings, limits Limits) (*Recorder, error) {
	if root == nil {
		return nil, errors.New("wire capture needs an evidence root")
	}
	if err := evidence.ValidateRun(run); err != nil {
		return nil, err
	}
	if limits.MaxBodyBytes <= 0 || limits.MaxInFlightBytes <= 0 || limits.MaxQueued <= 0 {
		return nil, errors.New("wire capture limits must be positive")
	}
	if limits.MaxBodyBytes > maxBodyBytes {
		return nil, fmt.Errorf("wire capture keeps at most %d bytes per body", maxBodyBytes)
	}
	instance, err := randomID()
	if err != nil {
		return nil, fmt.Errorf("create wire capture instance ID: %w", err)
	}
	recorder := &Recorder{
		root: root, run: run, enabled: settings.Enabled, limits: limits, store: newStore(root, run), instance: instance,
		idle: make(chan struct{}), queue: make(chan pendingWrite, limits.MaxQueued), writerEnd: make(chan struct{}),
	}
	if err := recorder.report(); err != nil {
		return nil, fmt.Errorf("record wire capture state: %w", err)
	}
	go recorder.write()
	return recorder, nil
}

func (r *Recorder) Stats() Stats {
	return Stats{Stored: r.stored.Load(), Failed: r.failed.Load()}
}

func (r *Recorder) report() error {
	r.reportMu.Lock()
	defer r.reportMu.Unlock()
	stats := r.Stats()
	if err := r.root.AppendRunEvent(r.run, CaptureEvent, snapshot{Instance: r.instance, Enabled: r.enabled, Stats: stats}); err != nil {
		return err
	}
	r.reported = stats.Failed
	return nil
}

func (r *Recorder) reportNewFailures() {
	r.reportMu.Lock()
	unreported := r.failed.Load() != r.reported
	r.reportMu.Unlock()
	if unreported {
		_ = r.report()
	}
}

func (r *Recorder) admit() bool {
	r.gate.Lock()
	defer r.gate.Unlock()
	if r.closed {
		r.failed.Add(1)
		return false
	}
	r.open++
	return true
}

func (r *Recorder) handOff(item pendingWrite) {
	r.gate.Lock()
	defer r.gate.Unlock()
	if r.sealed {
		r.release(item)
		return
	}
	r.open--
	if r.closed && r.open == 0 {
		close(r.idle)
	}
	select {
	case r.queue <- item:
	default:
		r.release(item)
		r.failed.Add(1)
	}
}

func (r *Recorder) release(item pendingWrite) {
	r.inFlight.Add(-int64(len(item.request) + len(item.response)))
}

func (r *Recorder) write() {
	defer close(r.writerEnd)
	for item := range r.queue {
		switch {
		case r.abandon.Load():
			r.failed.Add(1)
		case r.store.write(item.exchange, item.request, item.response) != nil:
			r.failed.Add(1)
		default:
			r.stored.Add(1)
		}
		r.release(item)
		if !r.abandon.Load() {
			r.reportNewFailures()
		}
	}
}

func (r *Recorder) Close() error {
	r.closeOnce.Do(func() { r.closeErr = r.shutdown() })
	return r.closeErr
}

func (r *Recorder) shutdown() error {
	r.gate.Lock()
	r.closed = true
	if r.open == 0 {
		close(r.idle)
	}
	r.gate.Unlock()
	deadline := time.NewTimer(drainBudget)
	defer deadline.Stop()
	drained := true
	select {
	case <-r.idle:
	case <-deadline.C:
		drained = false
	}
	r.gate.Lock()
	r.sealed = true
	r.failed.Add(uint64(r.open))
	close(r.queue)
	r.gate.Unlock()
	if drained {
		select {
		case <-r.writerEnd:
		case <-deadline.C:
			drained = false
		}
	}
	if !drained {
		r.abandon.Store(true)
		<-r.writerEnd
	}
	err := r.report()
	if !drained {
		return errors.Join(fmt.Errorf("wire capture did not drain within %s; the rest was counted as failed", drainBudget), err)
	}
	return err
}

func (r *Recorder) Middleware(agent string, next http.Handler) http.Handler {
	if !r.enabled {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !r.admit() {
			next.ServeHTTP(w, req)
			_ = r.report()
			return
		}
		exchange := newExchange(agent, req)
		request := &tap{recorder: r, wholeWhenEmpty: req.ContentLength == 0}
		req.Body = &requestTap{ReadCloser: req.Body, tap: request}
		response := &responseTap{ResponseWriter: w, tap: tap{recorder: r}, started: exchange.Started}
		defer func() {
			failure := recover()
			r.finish(req, exchange, request, response)
			if failure != nil {
				panic(failure)
			}
		}()
		next.ServeHTTP(response, req)
		response.tap.mark(true)
	})
}

func newExchange(agent string, req *http.Request) *Exchange {
	id, err := randomID()
	if err != nil {
		id = fmt.Sprintf("time-%d", time.Now().UnixNano())
	}
	return &Exchange{ID: id, Agent: agent, Method: req.Method, Path: req.URL.Path, Started: time.Now().UTC(), RequestHeaders: selectHeaders(req.Header, requestHeaders, nil)}
}

func (r *Recorder) finish(req *http.Request, exchange *Exchange, request *tap, response *responseTap) {
	exchange.DurationMS = time.Since(exchange.Started).Milliseconds()
	exchange.FirstByteMS = response.firstByte.Milliseconds()
	exchange.Status = response.finalStatus()
	exchange.ResponseHeaders = response.headers
	exchange.Interrupted = req.Context().Err() != nil
	requestBody, requestSummary := request.seal()
	responseBody, responseSummary := response.tap.seal()
	responseSummary.Complete = responseSummary.Complete && !response.hijacked
	exchange.Request, exchange.Response = requestSummary, responseSummary
	r.handOff(pendingWrite{exchange: exchange, request: requestBody, response: responseBody})
}

type tap struct {
	recorder       *Recorder
	wholeWhenEmpty bool
	mu             sync.Mutex
	data           []byte
	total          int64
	truncated      bool
	sealed         bool
	ended          bool
}

func (t *tap) add(chunk []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.total += int64(len(chunk))
	if t.sealed || t.truncated || len(chunk) == 0 {
		return
	}
	size := int64(len(chunk))
	if int64(len(t.data))+size > t.recorder.limits.MaxBodyBytes || t.recorder.inFlight.Add(size) > t.recorder.limits.MaxInFlightBytes {
		if int64(len(t.data))+size <= t.recorder.limits.MaxBodyBytes {
			t.recorder.inFlight.Add(-size)
		}
		t.truncated = true
		return
	}
	t.data = append(t.data, chunk...)
}

func (t *tap) mark(ended bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ended = t.ended || ended
}

func (t *tap) seal() ([]byte, Body) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sealed = true
	complete := !t.truncated && (t.ended || t.wholeWhenEmpty)
	return t.data, Body{Bytes: t.total, Complete: complete}
}

type requestTap struct {
	io.ReadCloser
	tap *tap
}

func (r *requestTap) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.tap.add(p[:n])
	if errors.Is(err, io.EOF) {
		r.tap.mark(true)
	}
	return n, err
}

type responseTap struct {
	http.ResponseWriter
	tap       tap
	started   time.Time
	firstByte time.Duration
	status    int
	hijacked  bool
	headers   map[string][]string
}

func (r *responseTap) finalStatus() int {
	switch {
	case r.status != 0:
		return r.status
	case r.hijacked:
		return http.StatusSwitchingProtocols
	default:
		return http.StatusOK
	}
}

func (r *responseTap) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	r.hijacked = true
	return http.NewResponseController(r.ResponseWriter).Hijack()
}

func (r *responseTap) settle(code int) {
	if r.status != 0 {
		return
	}
	r.status = code
	r.firstByte = time.Since(r.started)
	r.headers = selectHeaders(r.Header(), responseHeaders, responseHeaderPrefixes)
}

func (r *responseTap) WriteHeader(code int) {
	if code >= http.StatusOK || code == http.StatusSwitchingProtocols {
		r.settle(code)
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseTap) Write(p []byte) (int, error) {
	r.settle(http.StatusOK)
	n, err := r.ResponseWriter.Write(p)
	r.tap.add(p[:n])
	return n, err
}

func (r *responseTap) Flush() {
	r.settle(http.StatusOK)
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (r *responseTap) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func selectHeaders(headers http.Header, names map[string]bool, prefixes []string) map[string][]string {
	selected := map[string][]string{}
	for name, values := range headers {
		if names[name] || hasAnyPrefix(name, prefixes) {
			selected[name] = append([]string(nil), values...)
		}
	}
	return selected
}

func hasAnyPrefix(name string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func randomID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}
