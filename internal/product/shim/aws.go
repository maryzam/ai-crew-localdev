package shim

import (
	"context"
	"encoding/json"
)

func (s Shim) awsCredentials(ctx context.Context) int {
	var credentials json.RawMessage
	if err := s.post(ctx, "/aws/credentials", &credentials); err != nil {
		return s.fail(err)
	}
	_, _ = s.Out.Write(append(credentials, '\n'))
	return 0
}
