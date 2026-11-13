package awssts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const (
	SessionSeconds  = 900
	ReadOnlyPolicy  = "arn:aws:iam::aws:policy/ReadOnlyAccess"
	NoRoleChaining  = `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"sts:AssumeRole*","Resource":"*"}]}`
	sessionPrefix   = "ai-crew-"
	sessionNameMax  = 64
	callBudget      = time.Minute
	reapBudget      = 5 * time.Second
	lifetimeMargin  = 5 * time.Minute
	diagnosticLimit = 2 << 10
)

var (
	roleShape    = regexp.MustCompile(`^arn:(aws|aws-cn|aws-us-gov):iam::([0-9]{12}):role/([A-Za-z0-9+=,.@_/-]{1,128})$`)
	profileShape = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)
	regionShape  = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
)

type Request struct {
	Role           string
	Profile        string
	SourceIdentity string
}

type Session struct {
	AccessKeyID     string    `json:"-"`
	SecretAccessKey string    `json:"-"`
	SessionToken    string    `json:"-"`
	Role            string    `json:"role"`
	SourceIdentity  string    `json:"source_identity"`
	Expiration      time.Time `json:"expiration"`
}

func ValidateRole(role string) error {
	if !roleShape.MatchString(role) {
		return fmt.Errorf("AWS role %q must be an IAM role ARN such as arn:aws:iam::123456789012:role/name", role)
	}
	return nil
}

func ValidateProfile(profile string) error {
	if !profileShape.MatchString(profile) {
		return fmt.Errorf("AWS profile %q must be 1 to 64 letters, digits, dots, underscores, or hyphens, and must not start with a dot or hyphen", profile)
	}
	return nil
}

func ValidateRegion(region string) error {
	if !regionShape.MatchString(region) {
		return fmt.Errorf("AWS region %q does not look like a region name such as eu-west-1", region)
	}
	return nil
}

func Assume(ctx context.Context, request Request) (Session, error) {
	if err := ValidateRole(request.Role); err != nil {
		return Session{}, err
	}
	name := sessionPrefix + request.SourceIdentity
	args := []string{"sts", "assume-role", "--output", "json",
		"--role-arn", request.Role,
		"--role-session-name", name[:min(len(name), sessionNameMax)],
		"--source-identity", request.SourceIdentity,
		"--duration-seconds", fmt.Sprint(SessionSeconds),
		"--policy-arns", "arn=" + ReadOnlyPolicy,
		"--policy", NoRoleChaining}
	if request.Profile != "" {
		if err := ValidateProfile(request.Profile); err != nil {
			return Session{}, err
		}
		args = append(args, "--profile", request.Profile)
	}
	bounded, cancel := context.WithTimeout(ctx, callBudget)
	defer cancel()
	command := exec.CommandContext(bounded, "aws", args...)
	command.Env = append(os.Environ(), "AWS_PAGER=", "AWS_CLI_AUTO_PROMPT=off")
	command.WaitDelay = reapBudget
	var diagnostic bytes.Buffer
	command.Stderr = &diagnostic
	out, err := command.Output()
	if err != nil {
		said := strings.TrimSpace(diagnostic.String())
		return Session{}, fmt.Errorf("aws sts assume-role for %s: %w: %s", request.Role, err, said[:min(len(said), diagnosticLimit)])
	}
	var answer struct {
		Credentials struct {
			AccessKeyID     string    `json:"AccessKeyId"`
			SecretAccessKey string    `json:"SecretAccessKey"`
			SessionToken    string    `json:"SessionToken"`
			Expiration      time.Time `json:"Expiration"`
		} `json:"Credentials"`
		AssumedRoleUser struct {
			ARN string `json:"Arn"`
		} `json:"AssumedRoleUser"`
		SourceIdentity string `json:"SourceIdentity"`
	}
	if err := json.Unmarshal(out, &answer); err != nil {
		return Session{}, errors.New("aws sts assume-role printed an unreadable answer")
	}
	issued := answer.Credentials
	parts := roleShape.FindStringSubmatch(request.Role)
	assumed := fmt.Sprintf("arn:%s:sts::%s:assumed-role/%s/", parts[1], parts[2], parts[3][strings.LastIndex(parts[3], "/")+1:])
	switch {
	case issued.AccessKeyID == "" || issued.SecretAccessKey == "" || issued.SessionToken == "":
		return Session{}, errors.New("AWS returned an incomplete session")
	case !strings.HasPrefix(answer.AssumedRoleUser.ARN, assumed):
		return Session{}, fmt.Errorf("AWS returned a session for %s instead of %s", answer.AssumedRoleUser.ARN, request.Role)
	case answer.SourceIdentity != request.SourceIdentity:
		return Session{}, fmt.Errorf("AWS returned a session with source identity %q instead of %q", answer.SourceIdentity, request.SourceIdentity)
	case !time.Now().Before(issued.Expiration):
		return Session{}, errors.New("AWS returned a session with no expiry or one that has already passed")
	case time.Until(issued.Expiration) > SessionSeconds*time.Second+lifetimeMargin:
		return Session{}, fmt.Errorf("AWS returned a session that lasts until %s, longer than the %d seconds requested", issued.Expiration.Format(time.RFC3339), SessionSeconds)
	}
	return Session{AccessKeyID: issued.AccessKeyID, SecretAccessKey: issued.SecretAccessKey, SessionToken: issued.SessionToken,
		Role: request.Role, SourceIdentity: request.SourceIdentity, Expiration: issued.Expiration}, nil
}

func (s Session) CredentialProcess() map[string]any {
	return map[string]any{"Version": 1, "AccessKeyId": s.AccessKeyID, "SecretAccessKey": s.SecretAccessKey, "SessionToken": s.SessionToken, "Expiration": s.Expiration.UTC().Format(time.RFC3339)}
}
