package shim

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"
)

const (
	HookEvent        = "ai_crew.hook"
	hookPayloadLimit = 4 << 20
	hookBudget       = 2 * time.Second
)

type hookRecord struct {
	TimeUnixNano string            `json:"timeUnixNano"`
	Body         map[string]string `json:"body"`
	Attributes   []any             `json:"attributes"`
}

func (s Shim) hook(ctx context.Context, args []string) int {
	recorded := make(chan error, 1)
	go func() {
		if len(args) != 1 {
			recorded <- errors.New("the hook adapter is started by an agent as: ai shim hook <agent>")
			return
		}
		recorded <- s.recordHook(ctx, args[0])
	}()
	var err error
	select {
	case err = <-recorded:
	case <-time.After(hookBudget):
		err = fmt.Errorf("it took longer than %s", hookBudget)
	}
	if err != nil {
		_, _ = fmt.Fprintf(s.Err, "ai: this hook event was not recorded: %v\n", err)
	}
	return 0
}

func (s Shim) recordHook(ctx context.Context, agent string) error {
	payload, err := io.ReadAll(io.LimitReader(s.In, hookPayloadLimit+1))
	if err != nil {
		return err
	}
	if len(payload) > hookPayloadLimit {
		return fmt.Errorf("its payload is larger than %d MiB", hookPayloadLimit>>20)
	}
	body := map[string]string{"stringValue": string(payload)}
	if !utf8.Valid(payload) {
		body = map[string]string{"bytesValue": base64.StdEncoding.EncodeToString(payload)}
	}
	record := hookRecord{
		TimeUnixNano: strconv.FormatInt(time.Now().UnixNano(), 10),
		Body:         body,
		Attributes:   []any{map[string]any{"key": "event.name", "value": map[string]string{"stringValue": HookEvent}}},
	}
	export, err := json.Marshal(map[string]any{"resourceLogs": []any{map[string]any{"scopeLogs": []any{map[string]any{
		"scope": map[string]string{"name": HookEvent}, "logRecords": []hookRecord{record},
	}}}}})
	if err != nil {
		return err
	}
	return s.exchange(ctx, http.MethodPost, "/otlp/"+agent+"/v1/logs", "application/json", bytes.NewReader(export), hookBudget, nil)
}
