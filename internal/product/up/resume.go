package up

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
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
		if len(command) == 1 {
			return []string{command[0], "resume", "--last"}, true
		}
		position := codexSubcommand(command, 1)
		if position < 0 {
			return nil, false
		}
		if command[position] == "resume" {
			return command, true
		}
		if command[position] == "exec" || command[position] == "e" {
			if subcommand := codexSubcommand(command, position+1); subcommand >= 0 && command[subcommand] == "resume" {
				return command, true
			}
			insert := len(command) - 1
			if delimiter := slices.Index(command[position+1:], "--"); delimiter >= 0 {
				insert = position + 1 + delimiter
			}
			for index := position + 1; index < insert; index++ {
				if strings.HasPrefix(command[index], "-i") || command[index] == "--image" || strings.HasPrefix(command[index], "--image=") {
					insert = index
					break
				}
			}
			for _, argument := range command[insert : len(command)-1] {
				option, _, _ := strings.Cut(argument, "=")
				if len(option) > 2 && option[0] == '-' && strings.Contains("psC", option[1:2]) {
					return nil, false
				}
				switch option {
				case "-p", "--profile", "-s", "--sandbox", "-C", "--cd", "--add-dir", "--color", "--oss", "--local-provider", "--approve-for-me":
					return nil, false
				}
			}
			return slices.Insert(slices.Clone(command), insert, "resume", "--last"), true
		}
	}
	return nil, false
}

func codexSubcommand(command []string, start int) int {
	for index := start; index < len(command)-1; index++ {
		argument := command[index]
		if argument == "--" {
			return -1
		}
		if strings.HasPrefix(argument, "-i") || argument == "--image" || strings.HasPrefix(argument, "--image=") {
			for index+1 < len(command)-1 && !strings.HasPrefix(command[index+1], "-") {
				index++
			}
			continue
		}
		if !strings.HasPrefix(argument, "-") {
			return index
		}
		switch argument {
		case "-c", "--config", "--enable", "--disable", "--remote", "--remote-auth-token-env", "-m", "--model", "--local-provider", "-p", "--profile", "-s", "--sandbox", "-C", "--cd", "--add-dir", "-a", "--ask-for-approval", "--output-schema", "--color", "-o", "--output-last-message":
			index++
		}
	}
	return -1
}

func latestLimit(root *evidence.Root, run, agent string, since time.Time) (limitState, error) {
	var state limitState
	invalid := false
	malformed, err := root.RunEvents(run, func(event evidence.RunEvent) {
		if event.Event != broker.UsageLimitEvent && event.Event != broker.UsageLimitClearedEvent {
			return
		}
		var limit broker.UsageLimit
		if json.Unmarshal(event.Data, &limit) != nil || limit.Agent == "" {
			invalid = true
			return
		}
		if limit.Agent != agent {
			return
		}
		state = limitState{inForce: event.Event == broker.UsageLimitEvent && !event.Time.Before(since), resetAt: limit.ResetAt}
	})
	if malformed > 0 || invalid {
		err = errors.Join(err, errors.New("usage-limit history contains malformed records"))
	}
	return state, err
}

func (s *Service) continueAfterLimits(ctx context.Context, root *evidence.Root, client *broker.Client, spec broker.RunSpec, name, workdir string, command []string, started time.Time, failure error) error {
	if len(command) == 0 {
		return failure
	}
	agent, known := s.registry.Find(filepath.Base(command[0]))
	note := func(event string, data map[string]any) error {
		data["agent"] = agent.Name
		if err := root.AppendRunEvent(spec.Run, event, data); err != nil {
			err = fmt.Errorf("could not record %s: %w", event, err)
			_, _ = fmt.Fprintf(s.console.Err, "ai: %v\n", err)
			return err
		}
		return nil
	}
	for resumes := 0; ; resumes++ {
		var exit ExitError
		if !known || !errors.As(failure, &exit) || exit.Code == 0 || exit.Code > signalExitFloor {
			return failure
		}
		limit, err := latestLimit(root, spec.Run, agent.Name, started)
		if err != nil {
			_, _ = fmt.Fprintf(s.console.Err, "ai: could not read usage-limit evidence: %v\n", err)
			return errors.Join(failure, fmt.Errorf("read usage-limit evidence: %w", err))
		}
		if !limit.inForce {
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
			_, _ = fmt.Fprintf(s.console.Err, "ai: %s hit its usage limit and is not resumed: %s\n", agent.Name, skip)
			return errors.Join(failure, note("run.resume_skipped", map[string]any{"reason": skip}))
		}
		wake := limit.resetAt.Add(resumeMargin)
		if err := note(evidence.RunLimitWaitEvent, map[string]any{"reset_at": limit.resetAt, "resume": resumes + 1}); err != nil {
			return errors.Join(failure, err)
		}
		_, _ = fmt.Fprintf(s.console.Err, "ai: %s hit its usage limit; resuming at %s (interrupt to cancel)\n", agent.Name, wake.Local().Format(time.RFC1123))
		reset := time.NewTimer(time.Until(wake))
		select {
		case <-reset.C:
		case <-ctx.Done():
		}
		reset.Stop()
		if ctx.Err() != nil {
			return errors.Join(failure, note("run.limit_wait_cancelled", map[string]any{"reset_at": limit.resetAt}))
		}
		if _, err := client.Attach(ctx, spec); err != nil {
			return fmt.Errorf("the run ended while waiting for the %s usage limit to reset: %w", agent.Name, err)
		}
		if err := client.BindContainer(ctx, spec.Run, name); err != nil {
			return fmt.Errorf("the task container stopped while waiting for the %s usage limit to reset: %w", agent.Name, err)
		}
		if err := note(evidence.RunResumedEvent, map[string]any{"command": resumed, "resume": resumes + 1}); err != nil {
			return errors.Join(failure, err)
		}
		started = time.Now()
		failure = s.exec(ctx, name, workdir, resumed)
	}
}
