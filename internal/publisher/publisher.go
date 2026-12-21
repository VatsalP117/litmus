package publisher

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/core"
)

// Publisher renders a verified ReviewReport to a destination (Terminal CLI or GitHub PR).
type Publisher interface {
	Publish(ctx context.Context, report *core.ReviewReport) error
}

type TerminalPublisher struct {
	Out io.Writer
}

func NewTerminalPublisher(w io.Writer) *TerminalPublisher {
	return &TerminalPublisher{Out: w}
}

func (p *TerminalPublisher) Publish(_ context.Context, report *core.ReviewReport) error {
	fmt.Fprintf(p.Out, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")
	fmt.Fprintf(p.Out, "Litmus Evidence-First Review  (%s -> %s)\n", report.BaseRef, report.HeadRef)
	fmt.Fprintf(p.Out, "Findings: %d kept (%d raw, %d filtered) | Cost: $%.4f | Duration: %s\n",
		len(report.Findings), report.Stats.FindingsRaw, report.Stats.FindingsDropped,
		report.Stats.TotalCostUSD, report.Stats.Duration.Round(time.Millisecond))
	for _, line := range report.SummaryLines {
		fmt.Fprintf(p.Out, "  • %s\n", line)
	}
	fmt.Fprintf(p.Out, "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")

	if len(report.Findings) == 0 {
		fmt.Fprintln(p.Out, "✓ No verified issues found.")
		return nil
	}

	for i, f := range report.Findings {
		loc := fmt.Sprintf("%s:%d", f.File, f.StartLine)
		if f.EndLine > f.StartLine {
			loc = fmt.Sprintf("%s:%d-%d", f.File, f.StartLine, f.EndLine)
		}
		fmt.Fprintf(p.Out, "\n%d. [%s][%s] %s — %s (%s)\n",
			i+1, f.Grade.String(), strings.ToUpper(string(f.Severity)), loc, f.Title, f.Analyzer)
		fmt.Fprintf(p.Out, "   %s\n", f.Body)
		if f.Proof != "" {
			fmt.Fprintf(p.Out, "   Proof: %s\n", f.Proof)
		}
		if f.Suggestion != "" {
			fmt.Fprintf(p.Out, "   Suggested Fix / Test:\n")
			for _, sline := range strings.Split(strings.TrimRight(f.Suggestion, "\n"), "\n") {
				fmt.Fprintf(p.Out, "     %s\n", sline)
			}
		}
	}
	return nil
}
