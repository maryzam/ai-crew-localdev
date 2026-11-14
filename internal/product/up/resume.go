package up

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/maryzam/ai-crew-localdev/internal/product/broker"
	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
)

const (
	MaxResumes      = 5
	MaxLimitWait    = 8 * 24 * time.Hour
	resumeMargin    = 2 * time.Second
	signalExitFloor = 128
)

type limitState struct {
	inForce bool
	resetAt *time.Time
}

func resumeCommand(agent string, command []string) ([]string, bool) {
	switch agent {
	case "claude":
		for _, flag := range []string{"-c", "--continue", "-r", "--resume"} {
			if slices.Contains(command, flag) {
				return command, true
			}
		}
		return slices.Insert(slices.Clone(command), 1, "--continue"), true
	case "codex":
		if slices.Contains(command, "resume") {
			return command, true
		}
		if len(command) >= 3 && command[1] == "exec" {
			return slices.Insert(slices.Clone(command), len(command)-1, "resume", "--last"), true
		}
		if len(command) == 1 {
			return []string{command[0], "resume", "--last"}, true
		}
	}
	return nil, false
}

func latestLimit(root *evidence.Root, run, agent string, since time.Time) (limitState, error) {
	var state limitState
	_, err := root.RunEvents(run, func(event evidence.RunEvent) {
		if event.Event != broker.UsageLimitEvent && event.Event != broker.UsageLimitClearedEvent {
			return
		}
		var limit broker.UsageLimit
		if json.Unmarshal(event.Data, &limit) != nil || limit.Agent != agent {
			return
		}
		state = limitState{inForce: event.Event == broker.UsageLimitEvent && !event.Time.Before(since), resetAt: limit.ResetAt}
	})
	return state, err
}

func (s *Service) continueAfterLimits(ctx context.Context, root *evidence.Root, client *broker.Client, spec broker.RunSpec, name, workdir string, command []string, started time.Time, failure error) error {
	if len(command) == 0 {
		return failure
	}
	agent, known := s.registry.Find(filepath.Base(command[0]))
	note := func(event string, data map[string]any) {
		data["agent"] = agent.Name
		if err := root.AppendRunEvent(spec.Run, event, data); err != nil {
			_, _ = fmt.Fprintf(s.console.Err, "ai: could not record %s: %v\n", event, err)
		}
	}
	for resumes := 0; ; resumes++ {
		var exit ExitError
		if !known || !errors.As(failure, &exit) || exit.Code == 0 || exit.Code > signalExitFloor {
			return failure
		}
		limit, err := latestLimit(root, spec.Run, agent.Name, started)
		if err != nil || !limit.inForce {
			return failure
		}
		resumed, resumable := resumeCommand(agent.Name, command)
		skip := ""
		switch {
		case !resumable:
			skip = "this command has no native resume form"
		case limit.resetAt == nil:
			skip = "the provider gave no reset time"
		case resumes == MaxResumes:
			skip = fmt.Sprintf("the command was already resumed %d times", MaxResumes)
		case time.Until(*limit.resetAt) > MaxLimitWait:
			skip = "the reset is more than " + MaxLimitWait.String() + " away"
		}
		if skip != "" {
			note("run.resume_skipped", map[string]any{"reason": skip})
			_, _ = fmt.Fprintf(s.console.Err, "ai: %s hit its usage limit and is not resumed: %s\n", agent.Name, skip)
			return failure
		}
		wake := limit.resetAt.Add(resumeMargin)
		note("run.limit_wait", map[string]any{"reset_at": limit.resetAt, "resume": resumes + 1})
		_, _ = fmt.Fprintf(s.console.Err, "ai: %s hit its usage limit; resuming at %s (interrupt to cancel)\n", agent.Name, wake.Local().Format(time.RFC1123))
		reset := time.NewTimer(time.Until(wake))
		select {
		case <-reset.C:
		case <-ctx.Done():
		}
		reset.Stop()
		if ctx.Err() != nil {
			note("run.limit_wait_cancelled", map[string]any{"reset_at": limit.resetAt})
			return failure
		}
		if _, err := client.Attach(ctx, spec); err != nil {
			return fmt.Errorf("the run ended while waiting for the %s usage limit to reset: %w", agent.Name, err)
		}
		if err := client.BindContainer(ctx, spec.Run, name); err != nil {
			return fmt.Errorf("the task container stopped while waiting for the %s usage limit to reset: %w", agent.Name, err)
		}
		note("run.resumed", map[string]any{"command": resumed, "resume": resumes + 1})
		started = time.Now()
		failure = s.exec(ctx, name, workdir, resumed)
	}
}
