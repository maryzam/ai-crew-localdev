package broker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/shim"
)

const (
	awsRole         = "arn:aws:iam::123456789012:role/team/reader"
	awsSecret       = "fake-secret-access-key"
	awsSessionToken = "fake-session-token"
)

type awsHost struct {
	*host
	base string
}

func startAWSHost(t *testing.T) awsHost {
	t.Helper()
	h := startHost(t)
	base := filepath.Dir(h.podman)
	script := "#!/bin/sh\ncd \"" + base + "\"\necho \"$*\" >>aws-calls\nidentity=\"\"\n" +
		"while [ $# -gt 0 ]; do [ \"$1\" = --source-identity ] && identity=\"$2\"; shift; done\n" +
		"[ -e aws-fails ] && { echo \"AccessDenied reading /home/operator/.aws/credentials\" >&2; exit 254; }\n" +
		"assumed=\"arn:aws:sts::123456789012:assumed-role/reader/ai-crew-$identity\"\n" +
		"[ -e aws-other-role ] && assumed=\"arn:aws:sts::123456789012:assumed-role/admin/ai-crew-$identity\"\n" +
		"[ -e aws-other-identity ] && identity=someone-else\n" +
		"lifetime=\"+15 minutes\"\n[ -e aws-long-lived ] && lifetime=\"+12 hours\"\n" +
		"expires=$(date -u -d \"$lifetime\" +%Y-%m-%dT%H:%M:%S+00:00)\n" +
		"echo \"{\\\"Credentials\\\":{\\\"AccessKeyId\\\":\\\"ASIAFAKEKEY\\\",\\\"SecretAccessKey\\\":\\\"" + awsSecret + "\\\",\\\"SessionToken\\\":\\\"" + awsSessionToken + "\\\",\\\"Expiration\\\":\\\"$expires\\\"},\\\"AssumedRoleUser\\\":{\\\"Arn\\\":\\\"$assumed\\\"},\\\"SourceIdentity\\\":\\\"$identity\\\"}\"\n"
	if err := os.WriteFile(filepath.Join(h.podman, "aws"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return awsHost{host: h, base: base}
}

func (a awsHost) run(t *testing.T, run, role string) broker.Registration {
	t.Helper()
	asked := spec(run)
	asked.AWSRole, asked.AWSProfile = role, "work"
	if role == "" {
		asked.AWSProfile = ""
	}
	registration, err := a.client.Create(context.Background(), asked)
	if err != nil {
		t.Fatal(err)
	}
	return registration
}

func (a awsHost) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(a.base, "aws-calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (a awsHost) behave(t *testing.T, marker string, on bool) {
	t.Helper()
	path := filepath.Join(a.base, marker)
	if !on {
		_ = os.Remove(path)
		return
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRunSocketReleasesOnlyShortReadOnlySessionsForTheRunsRole(t *testing.T) {
	a := startAWSHost(t)
	registration := a.run(t, "run-a", awsRole)
	client := runClient(registration)
	status, first := post(t, client, "/aws/credentials", "", "application/json", `{"role":"arn:aws:iam::999999999999:role/admin","duration":43200}`)
	var released struct {
		Version         int
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string
		SessionToken    string
		Expiration      string
	}
	if err := json.Unmarshal([]byte(first), &released); status != http.StatusOK || err != nil || released.Version != 1 || released.AccessKeyID == "" || released.SecretAccessKey != awsSecret || released.SessionToken != awsSessionToken || released.Expiration == "" {
		t.Fatalf("the run did not receive a session in the credential_process form: %d %v %s", status, err, first)
	}
	calls := a.calls(t)
	if len(calls) != 1 {
		t.Fatalf("aws was called %d times", len(calls))
	}
	for _, want := range []string{"sts assume-role", "--role-arn " + awsRole, "--source-identity run-a", "--duration-seconds 900", "--policy-arns arn=arn:aws:iam::aws:policy/ReadOnlyAccess", `"Effect":"Deny","Action":"sts:AssumeRole*"`, "--profile work"} {
		if !strings.Contains(calls[0], want) {
			t.Fatalf("the host did not ask AWS for %q: %s", want, calls[0])
		}
	}
	if strings.Contains(calls[0], "999999999999") || strings.Contains(calls[0], "43200") {
		t.Fatalf("the request body changed what the host asked AWS for: %s", calls[0])
	}
	if status, second := post(t, client, "/aws/credentials", "", "", ""); status != http.StatusOK || second != first || len(a.calls(t)) != 1 {
		t.Fatalf("a valid session was not reused: %d, %d calls", status, len(a.calls(t)))
	}
	auditPath := filepath.Join(a.evidence, "runs", "run-a", evidence.AuditFile)
	if names := eventNames(events(t, auditPath)); strings.Count(names, "aws.session_released") != 2 {
		t.Fatalf("each release was not audited: %s", names)
	}
	if recorded, err := os.ReadFile(auditPath); err != nil || bytes.Contains(recorded, []byte(awsSecret)) || bytes.Contains(recorded, []byte(awsSessionToken)) || !bytes.Contains(recorded, []byte(awsRole)) {
		t.Fatalf("the audit holds the session's secrets or lacks its role: %v", err)
	}

	var out, errOut bytes.Buffer
	socket := filepath.Join(registration.SocketDir, broker.RunSocketName)
	if code := (shim.Shim{Socket: socket, In: strings.NewReader(""), Out: &out, Err: &errOut}).Run(context.Background(), []string{"aws-credentials"}); code != 0 || !strings.Contains(out.String(), `"Version":1`) || !strings.Contains(out.String(), awsSecret) {
		t.Fatalf("the credential_process command did not print the session: %d %q %q", code, out.String(), errOut.String())
	}

	without := runClient(a.run(t, "run-b", ""))
	if status, body := post(t, without, "/aws/credentials", "", "", ""); status != http.StatusForbidden || !strings.Contains(body, "ai init --aws-role") || len(a.calls(t)) != 1 {
		t.Fatalf("a run without an AWS role was not refused with the way forward: %d %s", status, body)
	}
	if names := eventNames(events(t, filepath.Join(a.evidence, "runs", "run-b", evidence.AuditFile))); !strings.Contains(names, "aws.refused") {
		t.Fatalf("the refusal was not audited: %s", names)
	}
}

func TestAWSSessionIsWithheldWhenItIsNotTheOneRequestedOrCannotBeAudited(t *testing.T) {
	a := startAWSHost(t)
	for serial, marker := range []string{"aws-other-role", "aws-other-identity", "aws-long-lived", "aws-fails"} {
		a.behave(t, marker, true)
		client := runClient(a.run(t, "run-"+string(rune('a'+serial)), awsRole))
		status, body := post(t, client, "/aws/credentials", "", "", "")
		if status != http.StatusBadGateway || strings.Contains(body, awsSecret) || strings.Contains(body, "/home/operator") || strings.Contains(body, "admin") {
			t.Fatalf("with %s the session was released or host details reached the container: %d %s", marker, status, body)
		}
		a.behave(t, marker, false)
	}
	registration := a.run(t, "run-audit", awsRole)
	if err := os.Chmod(filepath.Join(a.evidence, "runs", "run-audit", evidence.AuditFile), 0o400); err != nil {
		t.Fatal(err)
	}
	if status, body := post(t, runClient(registration), "/aws/credentials", "", "", ""); status != http.StatusServiceUnavailable || strings.Contains(body, awsSecret) {
		t.Fatalf("a session was released without durable audit: %d %s", status, body)
	}
}
