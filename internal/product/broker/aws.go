package broker

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/awssts"
)

const (
	awsCredentialsRoute = "POST /aws/credentials"
	awsReuseMargin      = 5 * time.Minute
	awsHostFailure      = "AWS access failed on the host; the run's audit records why"
	awsAuditFailure     = "the host could not record this in the run's audit, so no AWS session was released"
	awsNoRole           = "this run has no AWS role; run 'ai init --aws-role <role ARN>' on the host and start a new run"
)

type awsAccess struct {
	daemon *Daemon
	spec   RunSpec
	mu     sync.Mutex
	held   awssts.Session
}

type awsRelease struct {
	awssts.Session
	Minted bool `json:"minted"`
}

func (a *awsAccess) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	refuse := func(status int, shown, reason string) {
		if err := a.daemon.audit.run(a.spec.Run, "aws.refused", map[string]string{"reason": reason}); err != nil {
			status, shown = http.StatusServiceUnavailable, awsAuditFailure
		}
		http.Error(w, "ai broker: "+shown, status)
	}
	if a.spec.AWSRole == "" {
		refuse(http.StatusForbidden, awsNoRole, awsNoRole)
		return
	}
	session, minted := a.held, false
	if time.Until(session.Expiration) <= awsReuseMargin {
		var err error
		if session, err = awssts.Assume(r.Context(), awssts.Request{Role: a.spec.AWSRole, Profile: a.spec.AWSProfile, SourceIdentity: a.spec.Run}); err != nil {
			refuse(http.StatusBadGateway, awsHostFailure, err.Error())
			return
		}
		minted = true
	}
	if err := a.daemon.audit.run(a.spec.Run, "aws.session_released", awsRelease{Session: session, Minted: minted}); err != nil {
		http.Error(w, "ai broker: "+awsAuditFailure, http.StatusServiceUnavailable)
		return
	}
	a.held = session
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(session.CredentialProcess())
}
