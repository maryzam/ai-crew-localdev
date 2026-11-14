package shim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const (
	HookEvent        = "ai_crew.hook"
	hookPayloadLimit = 16 << 20
	hookBudget       = 5 * time.Second
)

type otlpText struct {
	StringValue string `json:"stringValue"`
}

type otlpAttribute struct {
	Key   string   `json:"key"`
	Value otlpText `json:"value"`
}

type hookRecord struct {
	TimeUnixNano string          `json:"timeUnixNano"`
	Body         otlpText        `json:"body"`
	Attributes   []otlpAttribute `json:"attributes"`
}

func (s Shim) hook(ctx context.Context, args []string) int {
	if len(args) != 1 {
		return s.fail(errors.New("the hook adapter is started by an agent as: ai shim hook <agent>"))
	}
	if err := s.recordHook(ctx, args[0]); err != nil {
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
	record := hookRecord{
		TimeUnixNano: strconv.FormatInt(time.Now().UnixNano(), 10),
		Body:         otlpText{StringValue: string(payload)},
		Attributes:   []otlpAttribute{{Key: "event.name", Value: otlpText{StringValue: HookEvent}}},
	}
	export, err := json.Marshal(map[string]any{"resourceLogs": []any{map[string]any{"scopeLogs": []any{map[string]any{
		"scope": map[string]string{"name": HookEvent}, "logRecords": []hookRecord{record},
	}}}}})
	if err != nil {
		return err
	}
	return s.exchange(ctx, http.MethodPost, "/otlp/"+agent+"/v1/logs", "application/json", bytes.NewReader(export), hookBudget, nil)
}
