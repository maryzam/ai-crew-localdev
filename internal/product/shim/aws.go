package shim

import (
	"context"
	"encoding/json"
	"net/http"
)

func (s Shim) awsCredentials(ctx context.Context) int {
	var credentials json.RawMessage
	if err := s.call(ctx, http.MethodPost, "/aws/credentials", nil, requestBudget, &credentials); err != nil {
		return s.fail(err)
	}
	_, _ = s.Out.Write(append(credentials, '\n'))
	return 0
}
