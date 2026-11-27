package telemetry

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type humanInputKind int

const (
	agentActivity humanInputKind = iota
	humanPrompt
	humanDecision
)

var promptEvents = []string{"claude_code.user_prompt", "codex.user_prompt"}
var decisionEvents = []string{"claude_code.tool_decision", "codex.tool_decision"}
var activitySessionKeys = []string{"conversation.id", "session.id"}
var nonInteractiveOriginators = []string{"codex_exec"}

type HumanInput struct {
	Agent     string
	Prompts   int64
	Decisions int64
	Idle      time.Duration
}

type activityMark struct {
	at   int64
	kind humanInputKind
}

type activityLog map[[2]string][]activityMark

func (a activityLog) add(agent string, record otlpRecord) {
	name := recordName(record)
	if name == "" {
		return
	}
	kind := agentActivity
	switch {
	case slices.Contains(nonInteractiveOriginators, text(record.Attributes, "originator")):
	case slices.Contains(promptEvents, name):
		kind = humanPrompt
	case slices.Contains(decisionEvents, name) && strings.HasPrefix(strings.ToLower(text(record.Attributes, "source")), "user"):
		kind = humanDecision
	}
	session := ""
	for _, key := range activitySessionKeys {
		if session = text(record.Attributes, key); session != "" {
			break
		}
	}
	key := [2]string{agent, session}
	a[key] = append(a[key], activityMark{at: recordTime(record), kind: kind})
}

func (a activityLog) resumed(agent string, at int64) {
	for key := range a {
		if key[0] == agent {
			a[key] = append(a[key], activityMark{at: at, kind: agentActivity})
		}
	}
}

func (a activityLog) humanInput() []HumanInput {
	byAgent := map[string]*HumanInput{}
	for key, marks := range a {
		input := byAgent[key[0]]
		if input == nil {
			input = &HumanInput{Agent: key[0]}
			byAgent[key[0]] = input
		}
		sort.SliceStable(marks, func(i, j int) bool { return marks[i].at < marks[j].at })
		var previous int64
		for _, mark := range marks {
			switch mark.kind {
			case humanPrompt:
				input.Prompts++
			case humanDecision:
				input.Decisions++
			}
			if mark.kind != agentActivity && previous > 0 && mark.at > previous {
				input.Idle += time.Duration(mark.at - previous)
			}
			if mark.at > 0 {
				previous = mark.at
			}
		}
	}
	var inputs []HumanInput
	for _, input := range byAgent {
		if input.Prompts > 0 || input.Decisions > 0 {
			inputs = append(inputs, *input)
		}
	}
	sort.Slice(inputs, func(i, j int) bool { return inputs[i].Agent < inputs[j].Agent })
	return inputs
}

func recordName(record otlpRecord) string {
	if name := text(record.Attributes, "event.name"); strings.Contains(name, ".") {
		return name
	}
	if record.Body.StringValue != nil {
		return *record.Body.StringValue
	}
	return ""
}

func recordTime(record otlpRecord) int64 {
	for _, stamp := range []string{record.TimeUnixNano.String(), record.ObservedTimeUnixNano.String()} {
		if at, err := strconv.ParseInt(stamp, 10, 64); err == nil && at > 0 {
			return at
		}
	}
	return 0
}
