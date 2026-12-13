package publisher

import (
	"context"
	"fmt"
	"io"
	"strings"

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
	fmt.Fprintf(p.Out, "Litmus Review (%s -> %s)\n", report.BaseRef, report.HeadRef)
	fmt.Fprintf(p.Out, "Findings: %d kept (%d dropped) | Cost: $%.4f | Duration: %s\n",
		len(report.Findings), report.Stats.FindingsDropped, report.Stats.TotalCostUSD, report.Stats.Duration)

	for _, l := range report.SummaryLines {
		fmt.Fprintf(p.Out, "  - %s\n", l)
	}

	if len(report.Findings) == 0 {
		fmt.Fprintln(p.Out, "No verified issues found.")
		return nil
	}

	for i, f := range report.Findings {
		fmt.Fprintf(p.Out, "\n%d. [%s][%s] %s:%d — %s (%s)\n",
			i+1, f.Grade.String(), f.Severity, f.File, f.StartLine, f.Title, f.Analyzer)
		if f.EndLine > f.StartLine {
			fmt.Fprintf(p.Out, "   Lines %d-%d\n", f.StartLine, f.EndLine)
		}
		fmt.Fprintf(p.Out, "   %s\n", f.Body)
		if f.Proof != "" {
			fmt.Fprintf(p.Out, "   Proof: %s\n", strings.ReplaceAll(f.Proof, "\n", "\n          "))
		}
		if f.Suggestion != "" {
			fmt.Fprintf(p.Out, "   Suggestion: %s\n", f.Suggestion)
		}
	}
	return nil
}
