package broker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
)

const (
	UsageLimitEvent        = "run.usage_limit"
	UsageLimitClearedEvent = "run.usage_limit_cleared"
	limitBodyPeek          = 64 << 10
	maximumResetUnix       = 253402300799
)

type UsageLimit struct {
	Agent   string     `json:"agent"`
	ResetAt *time.Time `json:"reset_at,omitempty"`
}

type limitWatch struct {
	agent    string
	next     http.Handler
	record   func(event string, limit UsageLimit) error
	mu       sync.Mutex
	requests int
	limited  bool
	refused  int
	failure  error
}

func (d *Daemon) watchLimits(run, agent string, next http.Handler) http.Handler {
	watch := &limitWatch{agent: agent, next: next, record: func(event string, limit UsageLimit) error {
		return d.root.AppendRunEvent(run, event, limit)
	}}
	malformed, err := d.root.RunEvents(run, func(event evidence.RunEvent) {
		if event.Event != UsageLimitEvent && event.Event != UsageLimitClearedEvent {
			return
		}
		var limit UsageLimit
		if json.Unmarshal(event.Data, &limit) != nil || limit.Agent == "" {
			watch.failure = errors.New("invalid usage-limit evidence")
		} else if limit.Agent == agent {
			watch.limited = event.Event == UsageLimitEvent
		}
	})
	if err != nil || malformed > 0 {
		watch.failure = errors.Join(errors.New("cannot restore usage-limit evidence"), err)
	}
	return watch
}

func (l *limitWatch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	if l.failure != nil {
		l.mu.Unlock()
		refuseModel(w, http.StatusServiceUnavailable, "usage-limit evidence is unavailable; fix storage and restart the broker")
		return
	}
	l.requests++
	started := l.requests
	l.mu.Unlock()
	seen := &observedResponse{ResponseWriter: w}
	l.next.ServeHTTP(seen, r)
	limit, refused := l.refusal(seen)
	generated := seen.status >= 200 && seen.status < 300 && r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/messages") || strings.HasSuffix(r.URL.Path, "/responses"))
	l.mu.Lock()
	defer l.mu.Unlock()
	var err error
	switch {
	case refused:
		l.limited, l.refused = true, l.requests
		err = l.record(UsageLimitEvent, limit)
	case generated && l.limited && started > l.refused:
		l.limited = false
		err = l.record(UsageLimitClearedEvent, UsageLimit{Agent: l.agent})
	}
	if err != nil {
		l.failure = err
		_, _ = fmt.Fprintf(os.Stderr, "record a usage limit for %s: %v\n", l.agent, err)
	}
}

func (l *limitWatch) refusal(seen *observedResponse) (UsageLimit, bool) {
	limit := UsageLimit{Agent: l.agent}
	if seen.status != http.StatusTooManyRequests {
		return limit, false
	}
	header := seen.Header()
	if header.Get("Anthropic-Ratelimit-Unified-Status") == "rejected" {
		limit.ResetAt = unixSeconds(header.Get("Anthropic-Ratelimit-Unified-Reset"))
		return limit, true
	}
	var refusal struct {
		Error struct {
			Type            string      `json:"type"`
			ResetsAt        json.Number `json:"resets_at"`
			ResetsInSeconds json.Number `json:"resets_in_seconds"`
		} `json:"error"`
	}
	if json.Unmarshal(seen.body.Bytes(), &refusal) != nil || refusal.Error.Type != "usage_limit_reached" {
		return limit, false
	}
	if refusal.Error.ResetsAt != "" {
		limit.ResetAt = unixSeconds(string(refusal.Error.ResetsAt))
	} else if seconds, err := refusal.Error.ResetsInSeconds.Int64(); err == nil && seconds > 0 {
		now := time.Now()
		if seconds <= maximumResetUnix-now.Unix() {
			reset := time.Unix(now.Unix()+seconds, int64(now.Nanosecond())).UTC()
			limit.ResetAt = &reset
		}
	}
	return limit, true
}

func unixSeconds(value string) *time.Time {
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds <= 0 || seconds > maximumResetUnix {
		return nil
	}
	reset := time.Unix(seconds, 0).UTC()
	return &reset
}

type observedResponse struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (o *observedResponse) WriteHeader(status int) {
	if o.status == 0 {
		o.status = status
	}
	o.ResponseWriter.WriteHeader(status)
}

func (o *observedResponse) Write(data []byte) (int, error) {
	if o.status == 0 {
		o.status = http.StatusOK
	}
	if o.status == http.StatusTooManyRequests {
		if room := limitBodyPeek - o.body.Len(); room > 0 {
			o.body.Write(data[:min(room, len(data))])
		}
	}
	return o.ResponseWriter.Write(data)
}

func (o *observedResponse) Unwrap() http.ResponseWriter { return o.ResponseWriter }
