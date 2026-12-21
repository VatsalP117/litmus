package config

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Load reads <repoRoot>/.litmus.yaml if it exists, overlaying onto Default().
// Missing config files are not an error; Default() is returned.
func Load(repoRoot string) (Config, error) {
	cfg := Default()
	path := filepath.Join(repoRoot, ".litmus.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("config: read %s: %w", path, err)
	}
	if err := ParseYAML(string(data), &cfg); err != nil {
		return cfg, fmt.Errorf("config: parse %s: %w", path, err)
	}
	return cfg, nil
}

// ParseYAML parses the structured .litmus.yaml subset into cfg without external CGO/third-party deps.
func ParseYAML(src string, cfg *Config) error {
	scanner := bufio.NewScanner(strings.NewReader(src))
	var pathStack []string
	var indentStack []int
	lineNum := 0

	for scanner.Scan() {
		lineNum++
		raw := scanner.Text()
		line := stripInlineComment(raw)
		if strings.TrimSpace(line) == "" {
			continue
		}

		indent := countLeadingSpaces(line)
		trimmed := strings.TrimSpace(line)

		colonIdx := strings.IndexByte(trimmed, ':')
		if colonIdx < 0 {
			return fmt.Errorf("line %d: expected key: value", lineNum)
		}
		key := strings.TrimSpace(trimmed[:colonIdx])
		val := strings.TrimSpace(trimmed[colonIdx+1:])

		for len(indentStack) > 0 && indent <= indentStack[len(indentStack)-1] {
			indentStack = indentStack[:len(indentStack)-1]
			pathStack = pathStack[:len(pathStack)-1]
		}

		if val == "" {
			pathStack = append(pathStack, key)
			indentStack = append(indentStack, indent)
			continue
		}

		fullKey := strings.Join(append(append([]string{}, pathStack...), key), ".")
		val = unquoteYAML(val)
		if err := applyConfigKey(cfg, fullKey, val); err != nil {
			return fmt.Errorf("line %d (%s): %w", lineNum, fullKey, err)
		}
	}
	return scanner.Err()
}

func applyConfigKey(cfg *Config, key, val string) error {
	switch key {
	case "llm.default_provider":
		cfg.LLM.DefaultProvider = val
	case "llm.base_url":
		cfg.LLM.BaseURL = val
	case "llm.fast_model":
		cfg.LLM.FastModel = val
	case "llm.strong_model":
		cfg.LLM.StrongModel = val
	case "llm.max_cost_usd":
		f, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return err
		}
		cfg.LLM.MaxCostUSD = f
	case "review.max_comments":
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		cfg.Review.MaxComments = n
	case "review.max_workers":
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		cfg.Review.MaxWorkers = n
	case "review.trace_path":
		cfg.Review.TracePath = val
	case "analyzers.invariants.enabled":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.Invariants.Enabled = b
	case "analyzers.invariants.min_support":
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.Invariants.MinSupport = n
	case "analyzers.invariants.min_confidence":
		f, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return err
		}
		cfg.Analyzers.Invariants.MinConfidence = f
	case "analyzers.openpr.enabled":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.OpenPR.Enabled = b
	case "analyzers.openpr.max_open_prs":
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.OpenPR.MaxOpenPRs = n
	case "analyzers.mutation.enabled":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.Mutation.Enabled = b
	case "analyzers.mutation.max_mutants":
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.Mutation.MaxMutants = n
	case "analyzers.mutation.timeout_sec":
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.Mutation.TimeoutSec = n
	case "analyzers.difffuzz.enabled":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.DiffFuzz.Enabled = b
	case "analyzers.difffuzz.max_functions":
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.DiffFuzz.MaxFunctions = n
	case "analyzers.difffuzz.inputs_per_fn":
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.DiffFuzz.InputsPerFn = n
	case "analyzers.llmreview.enabled":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.LLMReview.Enabled = b
	case "analyzers.llmreview.max_tool_turns":
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.LLMReview.MaxToolTurns = n
	case "analyzers.aislop.enabled":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return err
		}
		cfg.Analyzers.AISlop.Enabled = b
	default:
		// Ignore unknown keys for forward compatibility.
	}
	return nil
}

func stripInlineComment(line string) string {
	inSingle := false
	inDouble := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '"' && !inSingle {
			inDouble = !inDouble
		} else if c == '#' && !inSingle && !inDouble {
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return line[:i]
			}
		}
	}
	return line
}

func countLeadingSpaces(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			n++
		} else if s[i] == '\t' {
			n += 2
		} else {
			break
		}
	}
	return n
}

func unquoteYAML(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}
