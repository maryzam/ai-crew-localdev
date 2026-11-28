package telemetry

import (
	"encoding/json"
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
	prefix := agent + "."
	if agent == "claude" {
		prefix = "claude_code."
	}
	name := recordName(record, prefix)
	if name == "" {
		return
	}
	kind := agentActivity
	switch {
	case agent == "codex" && text(record.Attributes, "originator") == "codex_exec":
	case name == "user_prompt":
		kind = humanPrompt
	case name == "tool_decision" && strings.HasPrefix(strings.ToLower(text(record.Attributes, "source")), "user"):
		kind = humanDecision
	}
	session := text(record.Attributes, "conversation.id")
	if session == "" {
		session = text(record.Attributes, "session.id")
	}
	key := [2]string{agent, session}
	a[key] = append(a[key], activityMark{at: recordTime(record), kind: kind})
}

type limitWait struct {
	start int64
	end   int64
}

func idleDuration(previous, current int64, waits []limitWait) time.Duration {
	idle := current - previous
	for _, wait := range waits {
		start, end := max(previous, wait.start), min(current, wait.end)
		if start < end {
			idle -= end - start
			previous = end
		}
	}
	return time.Duration(idle)
}

func (a activityLog) humanInput(waits map[string][]limitWait) []HumanInput {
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
			if mark.kind != agentActivity && key[1] != "" && previous > 0 && mark.at > previous {
				input.Idle += idleDuration(previous, mark.at, waits[key[0]])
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

func recordName(record otlpRecord, prefix string) string {
	name := text(record.Attributes, "event.name")
	if native, ok := strings.CutPrefix(name, prefix); ok {
		return native
	}
	if name != "" && !strings.Contains(name, ".") {
		return name
	}
	if record.Body.StringValue != nil {
		if native, ok := strings.CutPrefix(*record.Body.StringValue, prefix); ok {
			return native
		}
	}
	return ""
}

func recordTime(record otlpRecord) int64 {
	for _, stamp := range []json.RawMessage{record.TimeUnixNano, record.ObservedTimeUnixNano} {
		var number json.Number
		if json.Unmarshal(stamp, &number) == nil {
			if at, err := strconv.ParseInt(number.String(), 10, 64); err == nil && at > 0 {
				return at
			}
		}
	}
	return 0
}
