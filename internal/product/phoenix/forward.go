package phoenix

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"time"
)

const (
	ForwardedEvent = "telemetry.phoenix"
	tracesPath     = "/v1/traces"
	emptyTraces    = `{"resourceSpans":[]}`
	pollInterval   = time.Second
	postBudget     = 10 * time.Second
	drainBudget    = 5 * time.Second
	readBuffer     = 64 << 10
)

var errRefused = errors.New("the Collector refused the batch")

type Forwarded struct {
	Batches      int64 `json:"batches"`
	Refused      int64 `json:"refused"`
	PendingBytes int64 `json:"pending_bytes"`
}

func (v View) Follow(ctx context.Context, telemetryPath string) Forwarded {
	client := &http.Client{Timeout: postBudget}
	var done Forwarded
	var offset int64
	for {
		offset = v.forward(ctx, client, telemetryPath, offset, &done)
		select {
		case <-ctx.Done():
			draining, cancel := context.WithTimeout(context.Background(), drainBudget)
			defer cancel()
			offset = v.forward(draining, client, telemetryPath, offset, &done)
			if info, err := os.Stat(telemetryPath); err == nil {
				done.PendingBytes = max(info.Size()-offset, 0)
			}
			return done
		case <-time.After(pollInterval):
		}
	}
}

func (v View) forward(ctx context.Context, client *http.Client, telemetryPath string, offset int64, done *Forwarded) int64 {
	file, err := os.Open(telemetryPath)
	if err != nil {
		return offset
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return offset
	}
	lines := bufio.NewReaderSize(file, readBuffer)
	for ctx.Err() == nil {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			return offset
		}
		var batch struct {
			Spans json.RawMessage `json:"resourceSpans"`
		}
		if json.Unmarshal(line, &batch) == nil && batch.Spans != nil {
			switch err := v.post(ctx, client, line); {
			case errors.Is(err, errRefused):
				done.Refused++
			case err != nil:
				return offset
			default:
				done.Batches++
			}
		}
		offset += int64(len(line))
	}
	return offset
}

func (v View) post(ctx context.Context, client *http.Client, batch []byte) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, v.collector()+tracesPath, bytes.NewReader(batch))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, readBuffer))
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		return nil
	case response.StatusCode >= 400 && response.StatusCode < 500 && response.StatusCode != http.StatusTooManyRequests:
		return errRefused
	}
	return errors.New("the Collector answered " + response.Status)
}
