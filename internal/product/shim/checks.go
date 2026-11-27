package shim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

func (s Shim) Check(ctx context.Context, args []string) error {
	if len(args) < 2 || len(args) > 4 {
		return errors.New("usage: ai check NAME SHA [RUN [TEST-OR-STEP]]")
	}
	method := http.MethodGet
	if len(args) == 2 {
		method = http.MethodPost
	}
	path := "/checks"
	for _, arg := range args {
		path += "/" + url.PathEscape(arg)
	}
	var reply json.RawMessage
	if err := s.call(ctx, method, path, nil, requestBudget, &reply); err != nil {
		return err
	}
	_, err := fmt.Fprintln(s.Out, string(reply))
	return err
}
