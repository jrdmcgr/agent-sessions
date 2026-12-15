package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// sessionRecord is the per-session JSON emitted by `sessions show`. It is the
// contract both consumers (note-archiver, memory-logger) bind to. Field order
// here is the emitted key order. See docs/plans/002-extract-archive-session.md.
//
// Usage/Tokens/Cost/Priced are totals including any subagents this session
// spawned (Task tool calls write their own transcript files Claude Code
// never rolls into the parent's own usage) -- "what did this session cost me"
// should mean everything it caused. Subagent* fields isolate that portion,
// and Subagents lists each spawned agent individually.
type sessionRecord struct {
	Harness         string           `json:"harness"`
	SessionID       string           `json:"session_id"`
	Path            string           `json:"path"`
	CWD             string           `json:"cwd"`
	Project         string           `json:"project"`
	GitBranch       string           `json:"git_branch"`
	Provider        string           `json:"provider"`
	Model           string           `json:"model"`
	Models          []string         `json:"models"`
	Slug            string           `json:"slug"`
	Version         string           `json:"version"`
	CustomTitle     string           `json:"custom_title"`
	AITitle         string           `json:"ai_title"`
	Name            string           `json:"name"`
	Summary         string           `json:"summary"`
	StartedAt       string           `json:"started_at"`
	EndedAt         string           `json:"ended_at"`
	MessageCount    int              `json:"message_count"`
	RenderableCount int              `json:"renderable_count"`
	Usage           Usage            `json:"usage"`
	Tokens          int64            `json:"tokens"`
	Cost            float64          `json:"cost"`
	Priced          bool             `json:"priced"`
	SubagentCount   int              `json:"subagent_count"`
	SubagentUsage   Usage            `json:"subagent_usage"`
	SubagentTokens  int64            `json:"subagent_tokens"`
	SubagentCost    float64          `json:"subagent_cost"`
	SubagentPriced  bool             `json:"subagent_priced"`
	Subagents       []subagentRecord `json:"subagents,omitempty"`
	Messages        []messageRecord  `json:"messages,omitempty"`
}

// subagentRecord is one spawned subagent's summary in a sessionRecord.
type subagentRecord struct {
	ID          string   `json:"id"`
	Name        string   `json:"name,omitempty"`
	Description string   `json:"description,omitempty"`
	AgentType   string   `json:"agent_type,omitempty"`
	Models      []string `json:"models"`
	Usage       Usage    `json:"usage"`
	Tokens      int64    `json:"tokens"`
	Cost        float64  `json:"cost"`
	Priced      bool     `json:"priced"`
	Messages    int      `json:"messages"`
	StartedAt   string   `json:"started_at"`
	EndedAt     string   `json:"ended_at"`
}

// messageRecord is one renderable user/assistant message in a sessionRecord.
type messageRecord struct {
	UUID   string  `json:"uuid"`
	Role   string  `json:"role"`
	TS     string  `json:"ts"`
	Model  string  `json:"model,omitempty"`
	Blocks []Block `json:"blocks"`
}

// detectHarness reads a transcript and decides which harness wrote it. Ports
// archive-session's detect_harness: pi opens with a `session` header carrying a
// `version`, or a `message` entry whose message has a role but no top-level
// `uuid`; a top-level `uuid`/`sessionId` marks Claude Code. Defaults to Claude.
func detectHarness(path string) string {
	for _, entry := range iterJSONL(path) {
		switch getString(entry, "type") {
		case "session":
			if _, ok := entry["version"]; ok {
				return HarnessPi
			}
		case "message":
			if msg := getMap(entry, "message"); msg != nil {
				if _, hasRole := msg["role"]; hasRole {
					if _, hasUUID := entry["uuid"]; !hasUUID {
						return HarnessPi
					}
				}
			}
		}
		if getString(entry, "uuid") != "" || getString(entry, "sessionId") != "" {
			return HarnessClaude
		}
	}
	return HarnessClaude
}

// readSessionFile detects the harness of a single transcript and parses it.
func readSessionFile(path string) *Session {
	if detectHarness(path) == HarnessPi {
		return readPiSession(path)
	}
	return readClaudeSession(path)
}

// isCommandNoise reports whether a user body is just a slash-command wrapper
// (e.g. /clear output). Ports archive-session's is_command_noise. Distinct from
// NoisePrefixes, which fallbackName uses for a broader skip.
func isCommandNoise(text string) bool {
	s := strings.TrimSpace(text)
	return strings.HasPrefix(s, "<command-name>") ||
		strings.HasPrefix(s, "<local-command-") ||
		strings.HasPrefix(s, "<command-message>")
}

// tagRe-free tag stripping: extract_summary removes any <...> spans and
// collapses whitespace. We avoid regexp to keep the dependency surface flat.
func stripTags(s string) string {
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch r {
		case '<':
			depth++
		case '>':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// eventBody joins an event's text blocks with spaces.
func eventBody(ev Event) string {
	var parts []string
	for _, b := range ev.Blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, " ")
}

// extractSummary returns the first substantive user message as a one-line
// summary: skip command-noise, strip tags, collapse whitespace, truncate 120.
// Ports archive-session's extract_summary.
func extractSummary(s *Session) string {
	for _, ev := range s.Events {
		if ev.Role != "user" || ev.Meta {
			continue
		}
		body := strings.TrimSpace(eventBody(ev))
		if body == "" || isCommandNoise(body) {
			continue
		}
		body = strings.Join(strings.Fields(stripTags(body)), " ")
		if body != "" {
			return truncateRunes(body, 120)
		}
	}
	return ""
}

// truncateRunes truncates to n runes, appending an ellipsis when it cuts.
// Mirrors archive-session's truncate (n-1 chars + "…").
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// renderableBlocks drops empty text blocks; tool_use blocks always survive.
func renderableBlocks(blocks []Block) []Block {
	var out []Block
	for _, b := range blocks {
		if b.Type == "text" {
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			out = append(out, b)
		} else {
			out = append(out, b)
		}
	}
	return out
}

// buildRecord aggregates a whole session (not per-day) into the emitted record.
// withMessages controls whether the messages[] array is populated.
func buildRecord(s *Session, withMessages bool) sessionRecord {
	rec := sessionRecord{
		Harness:     s.Harness,
		SessionID:   s.ID,
		Path:        s.Path,
		CWD:         s.CWD,
		Project:     projectName(s.CWD),
		GitBranch:   s.GitBranch,
		Provider:    s.Provider,
		Slug:        s.Slug,
		Version:     s.Version,
		CustomTitle: s.CustomTitle,
		AITitle:     s.AITitle,
		Summary:     extractSummary(s),
		Models:      []string{},
		Priced:      true,
	}
	rec.Name = s.Name
	if rec.Name == "" {
		rec.Name = fallbackName(s)
	}

	// Models here are raw ids, not shortened: `show` is a data interface, and
	// shortening is display formatting the consumer owns (decision 2).
	seenModel := map[string]bool{}
	var first, last time.Time
	var firstRaw, lastRaw string
	lastModel := ""
	for _, ev := range s.Events {
		rec.MessageCount++
		rec.Usage.Add(ev.Usage)
		if ev.Model != "" {
			lastModel = ev.Model
			if !seenModel[ev.Model] {
				seenModel[ev.Model] = true
				rec.Models = append(rec.Models, ev.Model)
			}
		}
		if ev.Usage.Any() {
			cost := ev.Cost
			if cost == nil {
				cost = price(ev.Model, ev.Usage)
			}
			if cost == nil {
				rec.Priced = false
			} else {
				rec.Cost += *cost
			}
		}

		// Only user/assistant turns are conversation. pi records toolResult,
		// bashExecution, etc. as their own message entries (they count toward
		// message_count above, matching the table) but carry no dialogue, so
		// archive-session drops them from the rendered body and so do we.
		// isMeta is a system-injected turn (render_user skips it), and
		// toolResult/bashExecution are not dialogue: excluded from renderable
		// and messages[], but still counted above.
		if ev.Meta || (ev.Role != "user" && ev.Role != "assistant") {
			continue
		}
		// The session span is the conversation boundary: earliest to latest
		// user/assistant turn. Consistent across harnesses, unlike
		// archive-session (claude counted trailing system/summary writes, pi
		// did not); computed here over conversation turns regardless of whether
		// their blocks render, so a thinking-only reply still bounds the span.
		if !ev.TS.IsZero() {
			if first.IsZero() || ev.TS.Before(first) {
				first, firstRaw = ev.TS, ev.TSRaw
			}
			if last.IsZero() || ev.TS.After(last) {
				last, lastRaw = ev.TS, ev.TSRaw
			}
		}
		blocks := renderableBlocks(ev.Blocks)
		if len(blocks) == 0 {
			continue
		}
		if ev.Role == "user" && isCommandNoise(eventBody(ev)) {
			continue
		}
		rec.RenderableCount++
		if withMessages {
			mr := messageRecord{UUID: ev.UUID, Role: ev.Role, TS: ev.TSRaw, Blocks: blocks}
			if ev.Role == "assistant" {
				mr.Model = ev.Model
			}
			rec.Messages = append(rec.Messages, mr)
		}
	}

	rec.SubagentPriced = true
	for _, sub := range s.Subagents {
		rec.SubagentUsage.Add(sub.Usage)
		// sub.Cost already sums only the priced turns (readSubagentTranscript),
		// a valid lower bound even when sub.Priced is false.
		rec.SubagentCost += sub.Cost
		if !sub.Priced {
			rec.SubagentPriced = false
		}
		rec.Subagents = append(rec.Subagents, subagentRecord{
			ID:          sub.ID,
			Name:        sub.Name,
			Description: sub.Description,
			AgentType:   sub.AgentType,
			Models:      sub.Models,
			Usage:       sub.Usage,
			Tokens:      sub.Usage.Total(),
			Cost:        sub.Cost,
			Priced:      sub.Priced,
			Messages:    sub.Messages,
			StartedAt:   formatTS(sub.Start),
			EndedAt:     formatTS(sub.End),
		})
	}
	rec.SubagentCount = len(s.Subagents)
	rec.SubagentTokens = rec.SubagentUsage.Total()

	// Session totals include subagents: "what did this cost me" means
	// everything the session caused, not just its own transcript.
	rec.Usage.Add(rec.SubagentUsage)
	rec.Cost += rec.SubagentCost
	if !rec.SubagentPriced {
		rec.Priced = false
	}
	rec.Tokens = rec.Usage.Total()
	rec.Model = lastModel
	rec.StartedAt = firstRaw
	rec.EndedAt = lastRaw
	return rec
}

// projectName is basename(cwd), falling back to the whole cwd for the
// degenerate roots, matching sessionDays.
func projectName(cwd string) string {
	p := filepath.Base(cwd)
	if p == "" || p == "/" || p == "." {
		return cwd
	}
	return p
}

const showUsage = "usage: sessions show <transcript.jsonl | session-id-prefix> [--messages]"

// looksLikePath reports whether a show argument names a file rather than a
// session ID: IDs never contain a separator or the .jsonl extension.
func looksLikePath(arg string) bool {
	return strings.ContainsRune(arg, filepath.Separator) || strings.HasSuffix(arg, ".jsonl")
}

// idFromFilename derives a session ID from a transcript filename: the stem for
// Claude ("<uuid>.jsonl"), the part after the timestamp for pi
// ("<ts>_<uuid>.jsonl").
func idFromFilename(path string) string {
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if idx := strings.Index(stem, "_"); idx >= 0 {
		return stem[idx+1:]
	}
	return stem
}

// findByIDPrefix returns every transcript under the roots whose session ID
// starts with prefix, case-insensitively. It matches on filenames only, so it
// never parses a transcript.
func findByIDPrefix(piRoot, claudeRoot, prefix string) []string {
	prefix = strings.ToLower(prefix)
	var matches []string
	for _, f := range discoverIn(piRoot, claudeRoot, nil, nil, time.Time{}) {
		if strings.HasPrefix(strings.ToLower(idFromFilename(f.path)), prefix) {
			matches = append(matches, f.path)
		}
	}
	return matches
}

// maxCandidates caps the ambiguous-prefix listing: a one-character prefix can
// match thousands of sessions, and the caller only needs enough to lengthen it.
const maxCandidates = 10

// resolveShowTarget turns a show argument into a transcript path. A path is
// returned as given; an ID prefix must match exactly one session. On failure it
// writes the reason to stderr and returns a non-zero exit code.
func resolveShowTarget(arg, piRoot, claudeRoot string, stderr io.Writer) (string, int) {
	if looksLikePath(arg) {
		return arg, 0
	}
	matches := findByIDPrefix(piRoot, claudeRoot, arg)
	switch len(matches) {
	case 0:
		fmt.Fprintf(stderr, "no session ID starts with %q\n", arg)
		return "", 1
	case 1:
		return matches[0], 0
	default:
		fmt.Fprintf(stderr, "session ID prefix %q is ambiguous; it matches:\n", arg)
		for i, m := range matches {
			if i == maxCandidates {
				fmt.Fprintf(stderr, "  ... and %d more; use a longer prefix\n", len(matches)-maxCandidates)
				break
			}
			fmt.Fprintf(stderr, "  %s  %s\n", idFromFilename(m), m)
		}
		return "", 2
	}
}

// runShow implements `sessions show <path | id-prefix> [--messages]`,
// emitting one per-session JSON record. Returns an exit code.
func runShow(argv []string, piRoot, claudeRoot string, stdout, stderr io.Writer) int {
	var path string
	withMessages := false
	for _, arg := range argv {
		switch {
		case arg == "--messages":
			withMessages = true
		case arg == "-h" || arg == "--help":
			fmt.Fprintln(stdout, showUsage)
			return 0
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(stderr, "unrecognized argument: %s\n", arg)
			return 2
		default:
			if path != "" {
				fmt.Fprintf(stderr, "unexpected argument: %s\n", arg)
				return 2
			}
			path = arg
		}
	}
	if path == "" {
		fmt.Fprintln(stderr, showUsage)
		return 2
	}
	path, code := resolveShowTarget(path, piRoot, claudeRoot, stderr)
	if code != 0 {
		return code
	}
	if _, err := os.Stat(path); err != nil {
		fmt.Fprintf(stderr, "cannot read transcript: %v\n", err)
		return 1
	}

	s := readSessionFile(path)
	if s == nil {
		fmt.Fprintf(stderr, "no conversational content in %s\n", path)
		return 1
	}
	rec := buildRecord(s, withMessages)

	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rec); err != nil {
		fmt.Fprintf(stderr, "encode failed: %v\n", err)
		return 1
	}
	return 0
}

// formatTS formats t in the same layout Claude Code transcript timestamps
// carry (RFC3339 with milliseconds, UTC), or "" for the zero value.
func formatTS(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
