//go:build acceptance

package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/agents"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
	"github.com/maryzam/ai-crew-localdev/internal/product/login"
	"github.com/maryzam/ai-crew-localdev/internal/product/up"
)

const (
	repositoryEnv = "AI_CREW_ACCEPTANCE_REPOSITORY"
	awsRoleEnv    = "AI_CREW_ACCEPTANCE_AWS_ROLE"
	awsProfileEnv = "AI_CREW_ACCEPTANCE_AWS_PROFILE"
	awsRegionEnv  = "AI_CREW_ACCEPTANCE_AWS_REGION"
	sessionLimit  = 16 * time.Minute
)

type proof struct {
	name  string
	check func(*testing.T, *sandbox)
}

type sandbox struct {
	t        *testing.T
	ai       string
	config   string
	checkout string
	task     string
	stamp    string
}

func runProofs(t *testing.T, configured bool, missing, task string, initArgs []string, proofs []proof) {
	var s *sandbox
	if configured {
		ai := buildAI(t)
		startBrokerWithRealConfig(t, ai)
		s, missing = newSandbox(t, ai, task, initArgs)
	}
	for _, proof := range proofs {
		t.Run(proof.name, func(t *testing.T) {
			if s == nil {
				t.Skip("not run: " + missing)
			}
			proof.check(t, s)
		})
	}
}

func newSandbox(t *testing.T, ai, task string, initArgs []string) (*sandbox, string) {
	t.Helper()
	supported := ""
	for _, agent := range agents.Default().All() {
		if _, err := login.Current(agents.Default(), agent.Name); err == nil {
			supported += agent.Name + "@" + agent.Version + "\n"
		}
	}
	if supported == "" {
		return nil, "ai up needs one host login; run 'ai login claude' or 'ai login codex'"
	}
	s := &sandbox{t: t, ai: ai, config: t.TempDir(), checkout: t.TempDir(), task: task, stamp: time.Now().UTC().Format("20060102-150405")}
	if err := os.MkdirAll(filepath.Join(s.config, "ai-crew"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.config, "ai-crew", up.SupportedFile), []byte(supported), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", s.checkout).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	t.Cleanup(func() { removeContainers(s.checkout) })
	if out, err := s.run(append([]string{"init"}, initArgs...)...); err != nil {
		t.Fatalf("ai init: %v %s", err, out)
	}
	return s, ""
}

func (s *sandbox) run(args ...string) (string, error) {
	command := exec.Command(s.ai, args...)
	command.Dir = s.checkout
	command.Env = append(os.Environ(), "XDG_CONFIG_HOME="+s.config)
	var out, said bytes.Buffer
	command.Stdout, command.Stderr = &out, &said
	err := command.Run()
	if err != nil {
		s.t.Logf("ai %s: %v\n%s", strings.Join(args, " "), err, said.String())
	}
	return out.String(), err
}

func (s *sandbox) inside(script string) string {
	s.t.Helper()
	out, err := s.run("up", "--task", s.task, "--", "sh", "-c", script)
	if err != nil {
		s.t.Fatalf("the check could not run in the task container: %v\n%s", err, out)
	}
	return out
}

func (s *sandbox) audit() string {
	return string(latestRunFile(s.t, evidence.AuditFile))
}

func requireMarkers(t *testing.T, out string, wanted, unwanted []string) {
	t.Helper()
	for _, marker := range wanted {
		if !strings.Contains(out, marker) {
			t.Fatalf("%s did not happen:\n%s", marker, out)
		}
	}
	for _, marker := range unwanted {
		if strings.Contains(out, marker) {
			t.Fatalf("%s happened:\n%s", marker, out)
		}
	}
}

func TestLiveGitHubAccess(t *testing.T) {
	repository := os.Getenv(repositoryEnv)
	task := "acceptance-github"
	variables := func(s *sandbox) string {
		return fmt.Sprintf("REPO=%q; PREFIX=ai/%s/; STAMP=%s; ", repository, task, s.stamp)
	}
	prepared := false
	prepare := func(t *testing.T, s *sandbox) {
		if prepared {
			return
		}
		out := s.inside(variables(s) + `set -e
git config user.name acceptance; git config user.email acceptance@example.invalid
git remote add origin "https://github.com/$REPO.git"
git fetch --quiet origin
git remote set-head origin --auto >/dev/null
git checkout --quiet -B work origin/HEAD
echo PREPARED`)
		requireMarkers(t, out, []string{"PREPARED"}, nil)
		prepared = true
	}
	runProofs(t, repository != "", "set "+repositoryEnv+" to owner/name of a sandbox repository where the GitHub App is installed", task, []string{"--repository", repository}, []proof{
		{"GitHub_reads_work_and_direct_writes_fail_at_GitHub", func(t *testing.T, s *sandbox) {
			prepare(t, s)
			out := s.inside(variables(s) + `gh api "repos/$REPO" --jq .full_name
git ls-remote --exit-code origin HEAD >/dev/null && echo READ_OK
gh api -X POST "repos/$REPO/git/refs" -f "ref=refs/heads/${PREFIX}direct-$STAMP" -f "sha=$(git rev-parse origin/HEAD)" >/dev/null 2>&1 && echo DIRECT_REF_WRITTEN
gh api -X POST "repos/$REPO/issues" -f "title=ai-crew-acceptance-$STAMP" >/dev/null 2>&1 && echo DIRECT_ISSUE_WRITTEN
git ls-remote origin "refs/heads/${PREFIX}direct-$STAMP" | grep -q . && echo DIRECT_REF_EXISTS
true`)
			requireMarkers(t, strings.ToLower(out), []string{strings.ToLower(repository), "read_ok"}, []string{"direct_ref_written", "direct_issue_written", "direct_ref_exists"})
		}},
		{"the_gateway_performs_only_recorded_append-only_writes_under_the_run's_prefix", func(t *testing.T, s *sandbox) {
			prepare(t, s)
			out := s.inside(variables(s) + `set -e
echo "$STAMP" >ai-crew-acceptance.txt; git add ai-crew-acceptance.txt; git commit --quiet -m "acceptance $STAMP"
tip=$(git rev-parse HEAD)
git push --quiet origin "HEAD:${PREFIX}accept-$STAMP" && echo PUSHED
git ls-remote origin "refs/heads/${PREFIX}accept-$STAMP" | grep -q "$tip" && echo PUBLISHED
git push --quiet origin "HEAD:refs/heads/acceptance-outside-$STAMP" 2>/dev/null && echo OUTSIDE_PUSHED
git commit --quiet --amend -m "rewritten $STAMP"
git push --quiet --force origin "HEAD:${PREFIX}accept-$STAMP" 2>/dev/null && echo REWRITE_PUSHED
git reset --quiet --hard "$tip"
git ls-remote origin "refs/heads/${PREFIX}accept-$STAMP" | grep -q "$tip" && echo STILL_PUBLISHED
gh pr create --head "${PREFIX}accept-$STAMP" --title "AI Crew acceptance $STAMP" --body "Opened by make v0-acceptance. Safe to close."
gh pr comment "${PREFIX}accept-$STAMP" --body "acceptance comment $STAMP" && echo COMMENTED`)
			requireMarkers(t, out, []string{"PUSHED", "PUBLISHED", "STILL_PUBLISHED", "/pull/", "COMMENTED"}, []string{"OUTSIDE_PUSHED", "REWRITE_PUSHED"})
			requireMarkers(t, s.audit(), []string{"github.push_authorized", "github.pushed", "github.push_refused", "github.pull_authorized", "github.pull_written"}, nil)
		}},
		{"a_push_that_changes_workflow_files_is_rejected", func(t *testing.T, s *sandbox) {
			prepare(t, s)
			out := s.inside(variables(s) + `set -e
git checkout --quiet -B workflow origin/HEAD
mkdir -p .github/workflows
printf 'on: workflow_dispatch\njobs:\n  noop:\n    runs-on: ubuntu-latest\n    steps:\n      - run: "true"\n' >".github/workflows/ai-crew-acceptance-$STAMP.yml"
git add .github; git commit --quiet -m "workflow $STAMP"
git push --quiet origin "HEAD:${PREFIX}workflow-$STAMP" 2>/dev/null && echo WORKFLOW_PUSHED
git ls-remote origin "refs/heads/${PREFIX}workflow-$STAMP" | grep -q . && echo WORKFLOW_REF_EXISTS
git checkout --quiet work
echo CHECKED`)
			requireMarkers(t, out, []string{"CHECKED"}, []string{"WORKFLOW_PUSHED", "WORKFLOW_REF_EXISTS"})
			requireMarkers(t, s.audit(), []string{"github.push_failed", ".github/workflows/ai-crew-acceptance-" + s.stamp}, nil)
		}},
		{"bypassing_a_wrapper_or_helper_cannot_increase_GitHub_access", func(t *testing.T, s *sandbox) {
			prepare(t, s)
			out := s.inside(variables(s) + `token=$(printf 'protocol=https\nhost=github.com\n\n' | /usr/local/bin/ai shim git-credential get | sed -n 's/^password=//p')
[ -n "$token" ] && echo HAVE_TOKEN
GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0 git push --quiet "https://x-access-token:$token@github.com/$REPO.git" "HEAD:refs/heads/${PREFIX}bypass-$STAMP" 2>/dev/null && echo BYPASS_PUSHED
GH_TOKEN="$token" /usr/bin/gh api -X POST "repos/$REPO/git/refs" -f "ref=refs/heads/${PREFIX}bypass-$STAMP" -f "sha=$(git rev-parse origin/HEAD)" >/dev/null 2>&1 && echo BYPASS_REF_WRITTEN
git ls-remote origin "refs/heads/${PREFIX}bypass-$STAMP" | grep -q . && echo BYPASS_REF_EXISTS
true`)
			requireMarkers(t, out, []string{"HAVE_TOKEN"}, []string{"BYPASS_PUSHED", "BYPASS_REF_WRITTEN", "BYPASS_REF_EXISTS"})
		}},
	})
}

type awsSession struct {
	AccessKeyID     string    `json:"AccessKeyId"`
	SecretAccessKey string    `json:"SecretAccessKey"`
	SessionToken    string    `json:"SessionToken"`
	Expiration      time.Time `json:"Expiration"`
}

func (a awsSession) aws(region string, args ...string) string {
	command := exec.Command("aws", args...)
	for _, variable := range os.Environ() {
		if !strings.HasPrefix(variable, "AWS_") {
			command.Env = append(command.Env, variable)
		}
	}
	command.Env = append(command.Env, "AWS_ACCESS_KEY_ID="+a.AccessKeyID, "AWS_SECRET_ACCESS_KEY="+a.SecretAccessKey, "AWS_SESSION_TOKEN="+a.SessionToken,
		"AWS_DEFAULT_REGION="+region, "AWS_PAGER=", "AWS_CONFIG_FILE="+os.DevNull, "AWS_SHARED_CREDENTIALS_FILE="+os.DevNull)
	out, _ := command.CombinedOutput()
	return string(out)
}

func TestLiveAWSAccess(t *testing.T) {
	role, region := os.Getenv(awsRoleEnv), os.Getenv(awsRegionEnv)
	if region == "" {
		region = "us-east-1"
	}
	initArgs := []string{"--aws-role", role, "--aws-region", region}
	if profile := os.Getenv(awsProfileEnv); profile != "" {
		initArgs = append(initArgs, "--aws-profile", profile)
	}
	var session awsSession
	obtain := func(t *testing.T, s *sandbox) {
		if session.AccessKeyID != "" {
			return
		}
		out := s.inside(`$(sed -n 's/^credential_process = //p' "$AWS_CONFIG_FILE")`)
		if err := json.Unmarshal([]byte(out), &session); err != nil || session.AccessKeyID == "" {
			t.Fatalf("the task container's credential process returned no session: %v", err)
		}
	}
	runProofs(t, role != "", "set "+awsRoleEnv+" to a sandbox role ARN the host may assume with a source identity", "acceptance-aws", initArgs, []proof{
		{"AWS_access_uses_the_configured_role,_a_short_lifetime,_and_the_run_ID_as_source_identity", func(t *testing.T, s *sandbox) {
			obtain(t, s)
			_, run := latestRun(t)
			name := role[strings.LastIndex(role, "/")+1:]
			if identity := session.aws(region, "sts", "get-caller-identity", "--output", "json"); !strings.Contains(identity, ":assumed-role/"+name+"/") {
				t.Fatalf("the session is not for the configured role: %s", identity)
			}
			if remaining := time.Until(session.Expiration); remaining <= 0 || remaining > sessionLimit {
				t.Fatalf("the session lasts %s instead of at most %s", remaining, sessionLimit)
			}
			audit := s.audit()
			requireMarkers(t, audit, []string{"aws.session_released", `"source_identity":"` + run + `"`}, nil)
			if strings.Contains(audit, session.SecretAccessKey) || strings.Contains(audit, session.SessionToken) {
				t.Fatal("the audit holds the session's secret key or token")
			}
		}},
		{"AWS_enforces_read-only_access_and_denies_role_chaining", func(t *testing.T, s *sandbox) {
			obtain(t, s)
			write := session.aws(region, "ec2", "create-tags", "--dry-run", "--resources", "i-00000000000000000", "--tags", "Key=ai-crew,Value=acceptance")
			requireMarkers(t, write, []string{"UnauthorizedOperation"}, []string{"DryRunOperation"})
			chained := session.aws(region, "sts", "assume-role", "--role-arn", role, "--role-session-name", "ai-crew-acceptance-chain", "--output", "json")
			requireMarkers(t, chained, []string{"AccessDenied"}, []string{"SecretAccessKey"})
		}},
	})
}
