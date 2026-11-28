package cli

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/maryzam/ai-crew-localdev/internal/product/runevidence"
	"github.com/spf13/cobra"
)

type evidenceService interface {
	Logs(run string) (runevidence.Logs, error)
	Export(run string, visit func(runevidence.Exchange, []byte, []byte) error) error
	CaptureEnabled() (bool, error)
	SetCapture(enabled bool) error
}

func runArgument(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

func newLogsCommand(service evidenceService, out io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "logs [run-id]",
		Short: "Show a run's stored telemetry, usage, and any loss",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			logs, err := service.Logs(runArgument(args))
			if err != nil {
				return err
			}
			return renderLogs(out, logs)
		},
	}
}

func renderLogs(out io.Writer, logs runevidence.Logs) error {
	summary := logs.Telemetry
	var report strings.Builder
	fmt.Fprintf(&report, "Run %s\n", summary.Run)
	fmt.Fprintf(&report, "Telemetry: %d bytes; %d logs, %d metrics, %d spans", summary.TelemetryBytes, summary.Records["logs"], summary.Records["metrics"], summary.Records["spans"])
	if summary.Malformed > 0 {
		fmt.Fprintf(&report, "; %d unreadable lines", summary.Malformed)
	}
	report.WriteString("\n")
	if summary.Receiver != nil {
		fmt.Fprintf(&report, "Receiver: %d stored, %d rejected, %d failed\n", summary.Receiver.Stored, summary.Receiver.Rejected, summary.Receiver.Failed)
	} else {
		report.WriteString("Receiver: no counters recorded\n")
	}
	report.WriteString(wireLine(logs))
	report.WriteString(phoenixLine(logs))
	report.WriteString(requestLines(logs))
	report.WriteString(humanInputLines(logs))
	if err := renderUsage(&report, logs); err != nil {
		return err
	}
	for _, pruned := range summary.Pruned {
		fmt.Fprintf(&report, "Pruned: %s, %d bytes, at %s\n", pruned.File, pruned.Bytes, pruned.Time.Format("2006-01-02 15:04:05Z"))
	}
	_, err := io.WriteString(out, report.String())
	return err
}

type usageRow struct {
	source, agent, session, model                   string
	requests                                        int64
	input, output, cacheRead, cacheWrite, reasoning *int64
	cacheHit, cost                                  *float64
}

func renderUsage(report io.Writer, logs runevidence.Logs) error {
	var rows []usageRow
	for _, usage := range logs.Telemetry.Usage {
		rows = append(rows, usageRow{"agent", usage.Agent, usage.Session, usage.Model, usage.Requests, usage.Input, usage.Output, usage.CacheRead, usage.CacheWrite, usage.Reasoning, usage.CacheHitShare(), usage.CostUSD})
	}
	for _, usage := range logs.Requests.Usage {
		rows = append(rows, usageRow{"broker", usage.Agent, usage.Session, "", usage.Requests, usage.Input, usage.Output, usage.CacheRead, usage.CacheWrite, usage.Reasoning, nil, nil})
	}
	if len(rows) == 0 {
		return nil
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].agent < rows[j].agent })
	_, _ = io.WriteString(report, "\nUsage (agent-reported and broker-counted):\n")
	table := tabwriter.NewWriter(report, 2, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "SOURCE\tAGENT\tSESSION\tMODEL\tREQUESTS\tINPUT\tOUTPUT\tCACHE_READ\tCACHE_WRITE\tREASONING\tCACHE_HIT\tEST_COST_USD")
	for _, row := range rows {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", row.source, terminalSafe(row.agent), label(row.session), label(row.model), row.requests, count(row.input), count(row.output), count(row.cacheRead), count(row.cacheWrite), count(row.reasoning), share(row.cacheHit), money(row.cost))
	}
	return table.Flush()
}

func label(value string) string {
	if value == "" {
		return "-"
	}
	return terminalSafe(value)
}

func wireLine(logs runevidence.Logs) string {
	wire := logs.Wire
	state := "not recorded"
	if wire.Enabled != nil {
		state = onOff(*wire.Enabled)
	}
	line := fmt.Sprintf("Wire capture: %s; %d exchanges, %d incomplete, %d failed, %d bytes on the wire, %d bytes stored", state, wire.Exchanges, wire.Incomplete, wire.Failed, wire.WireBytes, wire.StoredBytes)
	if wire.Malformed > 0 {
		line += fmt.Sprintf(", %d unreadable lines", wire.Malformed)
	}
	return line + "\n"
}

func requestLines(logs runevidence.Logs) string {
	requests := logs.Requests
	budget := "no budget recorded"
	if requests.Limit != nil && *requests.Limit == 0 {
		budget = "budget off"
	} else if requests.Limit != nil {
		budget = fmt.Sprintf("budget %d", *requests.Limit)
	}
	switch {
	case requests.Exhausted:
		budget += ", exhausted"
	case requests.Warned:
		budget += ", 80% used"
	}
	var agents []string
	for agent, admitted := range requests.ByAgent {
		agents = append(agents, fmt.Sprintf("%s %d", terminalSafe(agent), admitted))
	}
	sort.Strings(agents)
	var reported, cached, prompt int64
	for _, usage := range logs.Telemetry.Usage {
		reported += usage.Requests
		prompt += usage.PromptTokens
		if usage.CacheRead != nil {
			cached += *usage.CacheRead
		}
	}
	line := fmt.Sprintf("Model requests: %d forwarded by the broker", requests.Forwarded)
	if len(agents) > 0 {
		line += " (" + strings.Join(agents, ", ") + ")"
	}
	line += fmt.Sprintf(", %s; %d reported by agent telemetry", budget, reported)
	if logs.Unreadable > 0 {
		line += fmt.Sprintf("; %d unreadable audit records", logs.Unreadable)
	}
	line += "\n"
	if prompt > 0 {
		hit := float64(cached) / float64(prompt)
		line += fmt.Sprintf("Prompt tokens: %d cached, %d uncached, %s cached\n", cached, prompt-cached, share(&hit))
	}
	return line
}

func humanInputLines(logs runevidence.Logs) string {
	inputs := logs.Telemetry.HumanInput
	if len(inputs) == 0 {
		return "Human input: none reported by agent telemetry\n"
	}
	lines := "Human input (reported by agent telemetry):\n"
	for _, input := range inputs {
		lines += fmt.Sprintf("  %s: %d prompts, %d permission decisions, %s idle awaiting input\n", terminalSafe(input.Agent), input.Prompts, input.Decisions, input.Idle.Round(time.Second))
	}
	return lines
}

func terminalSafe(value string) string {
	const limit = 128
	safe := strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return '?'
		}
		return r
	}, value)
	if len(safe) > limit {
		return safe[:limit] + "..."
	}
	return safe
}

func count(value *int64) string {
	if value == nil {
		return "-"
	}
	return strconv.FormatInt(*value, 10)
}

func share(value *float64) string {
	if value == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", *value*100)
}

func money(value *float64) string {
	if value == nil {
		return "-"
	}
	return fmt.Sprintf("%.4f", *value)
}

func onOff(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}

func newCaptureCommand(service evidenceService, out io.Writer) *cobra.Command {
	command := &cobra.Command{
		Use:   "capture",
		Short: "Control full request and response capture for new runs",
	}
	report := func() error {
		enabled, err := service.CaptureEnabled()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "Wire capture is %s for new runs\n", onOff(enabled))
		return err
	}
	set := func(enabled bool) func(*cobra.Command, []string) error {
		return func(*cobra.Command, []string) error {
			if err := service.SetCapture(enabled); err != nil {
				return err
			}
			return report()
		}
	}
	command.AddCommand(
		&cobra.Command{Use: "status", Short: "Show whether capture is on for new runs", Args: cobra.NoArgs, RunE: func(*cobra.Command, []string) error { return report() }},
		&cobra.Command{Use: "on", Short: "Capture model traffic for new runs (the default)", Args: cobra.NoArgs, RunE: set(true)},
		&cobra.Command{Use: "off", Short: "Stop capturing model traffic for new runs", Args: cobra.NoArgs, RunE: set(false)},
		&cobra.Command{Use: "export [run-id]", Short: "Print a run's captured traffic as JSON lines", Args: cobra.MaximumNArgs(1), RunE: func(_ *cobra.Command, args []string) error {
			return exportWire(out, service, runArgument(args))
		}},
	)
	return command
}

type exportedBody struct {
	Text   *string `json:"text,omitempty"`
	Base64 *string `json:"base64,omitempty"`
}

func exportWire(out io.Writer, service evidenceService, run string) error {
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	return service.Export(run, func(exchange runevidence.Exchange, request, response []byte) error {
		return encoder.Encode(struct {
			runevidence.Exchange
			RequestBody  exportedBody `json:"request_body"`
			ResponseBody exportedBody `json:"response_body"`
		}{exchange, exportBody(request), exportBody(response)})
	})
}

func exportBody(content []byte) exportedBody {
	if utf8.Valid(content) {
		text := string(content)
		return exportedBody{Text: &text}
	}
	encoded := base64.StdEncoding.EncodeToString(content)
	return exportedBody{Base64: &encoded}
}

func phoenixLine(logs runevidence.Logs) string {
	if logs.Phoenix == nil {
		return "Phoenix: forwarding is recorded when the run's socket closes; view at " + logs.PhoenixURL + "\n"
	}
	return fmt.Sprintf("Phoenix: %d trace batches forwarded, %d refused, %d bytes not forwarded; view at %s\n", logs.Phoenix.Batches, logs.Phoenix.Refused, logs.Phoenix.PendingBytes, logs.PhoenixURL)
}
