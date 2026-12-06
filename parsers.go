package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type SessionTurn struct {
	TurnID    int    `json:"turn_id"`
	Role      string `json:"role"`
	Timestamp string `json:"timestamp,omitempty"`
	Text      string `json:"text"`
	ToolName  string `json:"tool_name,omitempty"`
	RawOutput string `json:"raw_output,omitempty"`
	// Meta marks a user-role message the agent injected rather than the user
	// typed (Claude Code's isMeta: /context output, skill bodies, notices). It
	// stays in the transcript but never becomes the list's last-prompt preview.
	Meta bool `json:"meta,omitempty"`
}

type ParsedSession struct {
	Agent      string `json:"agent"`
	SessionID  string `json:"session_id"`
	Title      string `json:"title,omitempty"`
	CWD        string `json:"cwd,omitempty"`
	SourceFile string `json:"source_file"`
	// Keep the agent title and prompt count separately from the saved name and
	// truncated transcript, so native resume can recognize the saved point.
	SourceTitle     string        `json:"source_title,omitempty"`
	SourcePrompts   *int          `json:"source_prompts,omitempty"`
	ModTime         time.Time     `json:"mod_time"`
	PreCompactTurns int           `json:"pre_compact_turns"`
	CompactSummary  string        `json:"compact_summary,omitempty"`
	AllTurns        []SessionTurn `json:"all_turns"`
	PostCompact     []SessionTurn `json:"post_compact"`
	ModifiedFiles   []string      `json:"modified_files"`
	Commands        []string      `json:"commands"`
	// LastPrompt is the list preview, fixed at save time: snapshots keep only
	// the turns after the last compaction, so the earlier prompt is lost later.
	LastPrompt string `json:"last_prompt,omitempty"`
	// Format is the snapshot format (snapshotFormat); SavedBy is the baton version
	// that wrote it. A baton that meets a newer format asks to be updated.
	Format  int    `json:"format,omitempty"`
	SavedBy string `json:"saved_by,omitempty"`
	// VersionOf marks an older version of a saved session: a newer session took
	// its name and this snapshot was renamed to <name>.<date>.
	VersionOf string `json:"version_of,omitempty"`
	// SummaryEncrypted: the latest compaction's summary could not be read
	// (Codex compacting on OpenAI's servers); CompactSummary is made of what
	// was readable. A recap from the agent replaces it (`--summary`).
	SummaryEncrypted bool `json:"summary_encrypted,omitempty"`
}

type SessionCandidate struct {
	Agent   string
	Path    string
	Title   string
	CWD     string
	ModTime time.Time
	Preview string
	ID      string // agent's own session ID; derived from Path when empty
	Size    int    // active context size in bytes (0: unknown, not shown)
	// VersionOf is set on older versions of a saved session (hidden from lists).
	VersionOf string
}

// activeContextSize is the size of what `baton load` hands to the next agent:
// the latest compaction summary plus every turn after it. It is measured on
// baton's own normalized text, so sizes are comparable across agents and stay
// meaningful after the session moves between agents or machines.
func activeContextSize(summary string, turns []SessionTurn) int {
	n := len(summary)
	for _, t := range turns {
		if t.RawOutput != "" {
			n += len(t.RawOutput)
		} else {
			n += len(t.Text)
		}
	}
	return n
}

// formatSize renders a byte count with two or three significant digits:
// 63 KB, 1.4 MB, 93 MB.
func formatSize(n int) string {
	const kb, mb = 1024, 1024 * 1024
	switch {
	case n < mb:
		k := (n + kb/2) / kb
		if k < 1 {
			k = 1
		}
		if k < 1024 {
			return fmt.Sprintf("%d KB", k)
		}
		return "1.0 MB"
	case n < 10*mb:
		return fmt.Sprintf("%.1f MB", float64(n)/mb)
	default:
		return fmt.Sprintf("%d MB", (n+mb/2)/mb)
	}
}

var uuidPattern = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// pastedContentPattern matches a block of text pasted into Claude Code; the
// closing tag may be missing when the prompt was cut.
var pastedContentPattern = regexp.MustCompile(`(?s)<pasted_content[^>]*>(.*?)(?:</pasted_content[^>]*>|\z)`)

// slashCommandPattern matches a prompt that is only an agent's slash command
// ("/compact"), not a path ("/mnt/data") or a sentence.
var slashCommandPattern = regexp.MustCompile(`^/[A-Za-z][A-Za-z0-9:_-]*$`)

// cursorUserQueryPattern pulls the text the user typed out of a Cursor user turn.
var cursorUserQueryPattern = regexp.MustCompile(`(?s)<user_query>\s*(.*?)\s*</user_query>`)

// agyUserRequestPattern finds the typed prompt in an agy USER_INPUT step, which
// wraps it in <USER_REQUEST> next to <ADDITIONAL_METADATA> and setting notes.
var agyUserRequestPattern = regexp.MustCompile(`(?s)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)

// cursorTurnHeading marks one verbatim turn inside a Cursor compaction segment.
var cursorTurnHeading = regexp.MustCompile(`(?m)^### Turn (\d+) \((System|Human|Assistant|Function|Tool)\)[ \t]*\r?\n`)

// agentSessionID extracts the agent's own session ID from a raw session path:
// the OpenCode id after "::" (without its "ses_" prefix), otherwise the last UUID
// in the path (Claude/Pi/Codex file name, agy brain directory), otherwise the file name.
func agentSessionID(path string) string {
	if _, id, ok := strings.Cut(path, "::"); ok {
		return strings.TrimPrefix(id, "ses_")
	}
	if filepath.Base(path) == "messages.jsonl" && strings.HasPrefix(filepath.Base(filepath.Dir(path)), "sess_") {
		return strings.TrimPrefix(filepath.Base(filepath.Dir(path)), "sess_")
	}
	if all := uuidPattern.FindAllString(path, -1); len(all) > 0 {
		return strings.ToLower(all[len(all)-1])
	}
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	return strings.TrimPrefix(base, "ses_")
}

func (c SessionCandidate) SessionID() string {
	if c.ID != "" {
		return c.ID
	}
	return agentSessionID(c.Path)
}

// shortSessionID is the ID shown in lists: its first 8 characters.
func shortSessionID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// findCandidateByID returns the only candidate whose session ID starts with q
// (at least 4 characters, case-insensitive).
func findCandidateByID(candidates []SessionCandidate, q string) (SessionCandidate, bool) {
	q = strings.ToLower(strings.TrimSpace(q))
	if len(q) < 4 {
		return SessionCandidate{}, false
	}
	found := candidatesByIDPrefix(candidates, q)
	if len(found) != 1 {
		return SessionCandidate{}, false
	}
	return found[0], true
}

// candidatesByIDPrefix returns every candidate whose session ID starts with q.
func candidatesByIDPrefix(candidates []SessionCandidate, q string) []SessionCandidate {
	var found []SessionCandidate
	for _, c := range candidates {
		prefix := q
		if c.Agent == "kiro" {
			prefix = strings.TrimPrefix(prefix, "sess_")
			if len(prefix) < 4 {
				continue
			}
		}
		if strings.HasPrefix(strings.ToLower(c.SessionID()), prefix) {
			found = append(found, c)
		}
	}
	return found
}

// --- Cross-Platform Agent Base Directories (Linux, macOS, Windows) ---

func claudeBaseDir(home string) string {
	if env := os.Getenv("CLAUDE_CONFIG_DIR"); env != "" {
		return env
	}
	return filepath.Join(home, ".claude")
}

func codexBaseDir(home string) string {
	if env := os.Getenv("CODEX_HOME"); env != "" {
		return env
	}
	return filepath.Join(home, ".codex")
}

func piBaseDir(home string) string {
	if env := os.Getenv("PI_CODING_AGENT_DIR"); env != "" {
		return env
	}
	return filepath.Join(home, ".pi", "agent")
}

// OpenCode follows XDG paths on every OS (~/.local/share, ~/.config), macOS and Windows included.
func opencodeDBPath(home string) string {
	if env := os.Getenv("XDG_DATA_HOME"); env != "" {
		return filepath.Join(env, "opencode", "opencode.db")
	}
	return filepath.Join(home, ".local", "share", "opencode", "opencode.db")
}

func opencodeConfigDir(home string) string {
	if env := os.Getenv("XDG_CONFIG_HOME"); env != "" {
		return filepath.Join(env, "opencode")
	}
	return filepath.Join(home, ".config", "opencode")
}

// cursorBaseDir is Cursor's config root (IDE and `agent` CLI share it).
// CURSOR_HOME overrides it for tests; Cursor itself does not read that variable.
func cursorBaseDir(home string) string {
	if env := strings.TrimSpace(os.Getenv("CURSOR_HOME")); env != "" {
		return env
	}
	return filepath.Join(home, ".cursor")
}

func agyBaseDirs(home string) []string {
	dirs := []string{
		filepath.Join(home, ".gemini", "antigravity-cli"),
		filepath.Join(home, ".gemini", "antigravity"),
	}
	if runtime.GOOS == "windows" {
		for _, envName := range []string{"APPDATA", "LOCALAPPDATA"} {
			if base := os.Getenv(envName); base != "" {
				dirs = append(dirs,
					filepath.Join(base, "Gemini", "antigravity-cli"),
					filepath.Join(base, "gemini", "antigravity-cli"),
				)
			}
		}
	}
	return dirs
}

// claudeProjectSlugs returns possible Claude Code project directory names for cwd
// across Linux, macOS, and Windows (where C:\foo\bar becomes C--foo-bar or -C--foo-bar).
func claudeProjectSlugs(cwd string) []string {
	replacer := strings.NewReplacer("/", "-", "\\", "-", ":", "-")
	slug := replacer.Replace(cwd)
	slugs := []string{slug}
	if !strings.HasPrefix(slug, "-") {
		slugs = append(slugs, "-"+slug)
	}
	return slugs
}

// piSafeSessionDirName implements Pi's exact directory encoding from session-manager.ts:
// `--${cwd.replace(/^[/\\]/, "").replace(/[/\\:]/g, "-")}--`
func piSafeSessionDirName(cwd string) string {
	trimmed := strings.TrimLeft(cwd, `/\`)
	replacer := strings.NewReplacer("/", "-", "\\", "-", ":", "-")
	return "--" + replacer.Replace(trimmed) + "--"
}

func cleanupOldHandoffs() {
	base := handoffBaseDir()
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(base, e.Name()))
		}
	}
}

// --- Baton Saved Sessions Store & Session Aliases ---

func savedSessionsDir() string {
	return filepath.Join(batonConfigDir(), "saved")
}

func sanitizeSessionFileName(name string) string {
	name = strings.TrimSpace(name)
	repl := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "*", "_", "?", "_", "\"", "_", "<", "_", ">", "_", "|", "_")
	safe := repl.Replace(name)
	if safe == "" || safe == "." || safe == ".." {
		safe = fmt.Sprintf("session-%d", time.Now().Unix())
	}
	return safe
}

// savedSessionPath picks the store file for a session saved under name with a
// numeric suffix when the name holds a different session (BookTrans-2, ...).
// Only imports under an agent's own title use it; see saveSessionToBatonStore.
func savedSessionPath(dir, name, sessionID string) (string, string) {
	for n := 1; ; n++ {
		candidate := name
		if n > 1 {
			candidate = fmt.Sprintf("%s-%d", name, n)
		}
		path := filepath.Join(dir, sanitizeSessionFileName(candidate)+".baton.json")
		if id, ok := savedSnapshotSessionID(path); !ok || id == "" || id == sessionID {
			return path, candidate
		}
	}
}

// savedSnapshotSessionID returns the session_id stored in a saved snapshot;
// ok is false when the file does not exist or is not a snapshot.
func savedSnapshotSessionID(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	var existing struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(data, &existing) != nil {
		return "", false
	}
	return existing.SessionID, true
}

// saveSessionToBatonStore writes a session snapshot into Baton's saved store under
// name and returns the file path and the final name. If the name holds a
// different session, that snapshot becomes an older version (<name>.<date>) and
// the new one takes the name: the name always means the latest point of the work.
func saveSessionToBatonStore(ps *ParsedSession, name string) (string, string, error) {
	return saveSessionToBatonStoreMode(ps, name, true)
}

// saveSessionToBatonStoreMode is saveSessionToBatonStore; with replace=false a
// name held by a different session gets a numeric suffix instead (used when the
// name is only an agent's own title, which unrelated sessions often share).
func saveSessionToBatonStoreMode(ps *ParsedSession, name string, replace bool) (string, string, error) {
	if ps == nil {
		return "", "", fmt.Errorf("parsed session is nil")
	}
	dir := savedSessionsDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = strings.TrimSpace(ps.Title)
	}
	if name == "" && ps.CWD != "" {
		name = filepath.Base(ps.CWD)
	}
	if name == "" {
		name = ps.SessionID
	}

	var savePath string
	if replace {
		savePath = filepath.Join(dir, sanitizeSessionFileName(name)+".baton.json")
		if id, ok := savedSnapshotSessionID(savePath); ok && id != "" && id != ps.SessionID {
			if err := keepOlderVersion(savePath, name); err != nil {
				return "", "", err
			}
		}
	} else {
		savePath, name = savedSessionPath(dir, name, ps.SessionID)
	}

	cp := *ps
	if ps.Format == 0 && ps.SourceFile != "" {
		prompts := countTypedPrompts(ps.AllTurns)
		cp.SourcePrompts = &prompts
		cp.SourceTitle = ps.Title
	}
	cp.Title = name
	cp.VersionOf = ""
	cp.ModTime = time.Now()
	cp.Format = snapshotFormat
	cp.SavedBy = version
	if cp.CWD == "" {
		if cwd, err := os.Getwd(); err == nil && cwd != "" {
			cp.CWD = cwd
		}
	}
	cp.LastPrompt = sessionLastPrompt(ps)
	// Keep only post-compaction active context in the saved snapshot so loading is instant
	cp.AllTurns = cp.PostCompact

	data, err := json.MarshalIndent(&cp, "", "  ")
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(savePath, data, 0600); err != nil {
		return "", "", err
	}
	aliases := loadAliases()
	aliases[savePath] = name
	_ = saveAliases(aliases)
	return savePath, name, nil
}

func clearSavedSessions() (string, error) {
	var removed int
	for _, sub := range []string{"saved", "imported", "vault_cache"} {
		dir := filepath.Join(batonConfigDir(), sub)
		if entries, err := os.ReadDir(dir); err == nil {
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".baton.json") {
					removed++
				}
			}
		}
		_ = os.RemoveAll(dir)
	}
	_ = os.Remove(aliasesFilePath())
	_ = os.Remove(filepath.Join(batonConfigDir(), "links.json"))
	_ = os.RemoveAll(handoffBaseDir())
	return fmt.Sprintf("Cleared all locally saved Baton sessions (%d saved session(s) removed).", removed), nil
}

// removeSavedSession implements `baton rm <name|#>`: deletes one session from Baton's
// saved store. The number refers to `baton list`; names must match exactly (no
// substring matching, so a typo never deletes a different session).
func removeSavedSession(query string) (string, error) {
	query = strings.TrimSpace(query)
	saved := discoverSavedBatonSessions("all", "")
	if query == "" {
		return "", fmt.Errorf("usage: baton rm <name|#> (numbers as shown by `baton list`)")
	}
	var chosen *SessionCandidate
	if idx, ok := parseCandidateIndex(query, len(saved)); ok {
		chosen = &saved[idx]
	}
	// Names also reach older versions (<name>.<date>), which lists hide.
	withVersions := savedSessions("all", "", true)
	for i := range withVersions {
		if chosen == nil && strings.EqualFold(withVersions[i].Title, query) {
			chosen = &withVersions[i]
		}
	}
	if chosen == nil {
		return formatCandidateListReport("all", query, saved), nil
	}
	if err := os.Remove(chosen.Path); err != nil {
		return "", err
	}
	aliases := loadAliases()
	for path, name := range aliases {
		if path == chosen.Path || name == chosen.Title {
			delete(aliases, path)
		}
	}
	_ = saveAliases(aliases)
	msg := fmt.Sprintf("Removed saved session **%s** ([%s] `%s`). The original agent session on disk is untouched.",
		chosen.Title, chosen.Agent, filepath.Base(chosen.Path))
	if chosen.VersionOf == "" {
		if v := promoteNewestVersion(chosen.Title); v != "" {
			msg += fmt.Sprintf(" The name **%s** now holds its previous version (was **%s**).", chosen.Title, v)
		}
	}
	return msg, nil
}

// discoverSavedBatonSessions lists saved sessions newest first, without older
// versions: its numbering is the one `baton list`, `load <#>` and `rm <#>` use.
func discoverSavedBatonSessions(agent, query string) []SessionCandidate {
	return savedSessions(agent, query, false)
}

// savedSessions lists saved sessions newest first; withVersions adds the older
// versions (<name>.<date>) that a newer session replaced.
func savedSessions(agent, query string, withVersions bool) []SessionCandidate {
	agent = strings.ToLower(strings.TrimSpace(agent))
	if agent == "" || agent == "auto" {
		agent = "all"
	}
	aliases := loadAliases()
	var out []SessionCandidate
	seen := make(map[string]bool)

	for _, sub := range []string{"saved", "imported"} {
		dir := filepath.Join(batonConfigDir(), sub)
		files, err := filepath.Glob(filepath.Join(dir, "*.baton.json"))
		if err != nil {
			continue
		}
		for _, m := range files {
			if seen[m] {
				continue
			}
			info, err := os.Stat(m)
			if err != nil || info.IsDir() || info.Size() == 0 {
				continue
			}
			data, err := os.ReadFile(m)
			if err != nil {
				continue
			}
			var meta struct {
				Agent       string        `json:"agent"`
				SessionID   string        `json:"session_id"`
				Title       string        `json:"title"`
				CWD         string        `json:"cwd"`
				Summary     string        `json:"compact_summary"`
				PostCompact []SessionTurn `json:"post_compact"`
				LastPrompt  string        `json:"last_prompt"`
				VersionOf   string        `json:"version_of"`
			}
			if json.Unmarshal(data, &meta) != nil {
				continue
			}
			if meta.VersionOf != "" && !withVersions {
				continue
			}
			ag := strings.ToLower(strings.TrimSpace(meta.Agent))
			if ag == "" {
				ag = "saved"
			}
			if agent != "all" && agent != ag {
				continue
			}
			title := strings.TrimSpace(meta.Title)
			if title == "" {
				title = aliases[m]
			}
			if title == "" {
				title = strings.TrimSuffix(filepath.Base(m), ".baton.json")
			}
			preview := meta.LastPrompt
			if preview == "" {
				// Snapshots saved before baton recorded last_prompt.
				preview = lastUserPromptInTurns(meta.PostCompact)
			}
			if query != "" && !candidateMatchesQuery(m, title, preview, query) {
				continue
			}
			seen[m] = true
			out = append(out, SessionCandidate{
				Agent:   ag,
				Path:    m,
				Title:   title,
				CWD:     meta.CWD,
				ModTime: info.ModTime(),
				Preview: preview,
				ID:      agentSessionID(strings.TrimPrefix(meta.SessionID, ag+"-")),
				Size:    activeContextSize(meta.Summary, meta.PostCompact),

				VersionOf: meta.VersionOf,
			})
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].ModTime.After(out[j].ModTime)
	})
	return out
}

func aliasesFilePath() string {
	return filepath.Join(batonConfigDir(), "aliases.json")
}

func loadAliases() map[string]string {
	out := make(map[string]string)
	data, err := os.ReadFile(aliasesFilePath())
	if err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

func saveAliases(aliases map[string]string) error {
	path := aliasesFilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(aliases, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0644)
}

// detectCallerAgent identifies which CLI coding agent is currently executing baton
// by inspecting agent-specific environment variables and walking the parent process tree.
func detectCallerAgent() string {
	if os.Getenv("KIRO_SESSION_ID") != "" {
		return "kiro"
	}
	if os.Getenv("CURSOR_AGENT") != "" || os.Getenv("CURSOR_CONVERSATION_ID") != "" {
		return "cursor"
	}
	if os.Getenv("CLAUDECODE") != "" || os.Getenv("CLAUDE_CODE_ENTRYPOINT") != "" {
		return "claude"
	}
	if os.Getenv("CODEX_SANDBOX") != "" || os.Getenv("CODEX_THREAD_ID") != "" || os.Getenv("CODEX_CI") != "" {
		return "codex"
	}
	if os.Getenv("PI_CODING_AGENT_DIR") != "" || os.Getenv("PI_SESSION_ID") != "" {
		return "pi"
	}
	if os.Getenv("OPENCODE") != "" {
		return "opencode"
	}
	if os.Getenv("ANTIGRAVITY_CLI") != "" {
		return "agy"
	}
	// Kimi Code exports no marker to its shell; it is found by its process below.
	// Walk parent process tree on Linux/macOS if available
	pid := os.Getppid()
	for depth := 0; depth < 12 && pid > 1; depth++ {
		if envBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid)); err == nil && len(envBytes) > 0 {
			envStr := string(envBytes)
			switch {
			case strings.Contains(envStr, "KIRO_SESSION_ID="):
				return "kiro"
			case strings.Contains(envStr, "CURSOR_AGENT=") || strings.Contains(envStr, "CURSOR_CONVERSATION_ID="):
				return "cursor"
			case strings.Contains(envStr, "CLAUDECODE=") || strings.Contains(envStr, "CLAUDE_CODE_ENTRYPOINT="):
				return "claude"
			case strings.Contains(envStr, "CODEX_SANDBOX=") || strings.Contains(envStr, "CODEX_THREAD_ID="):
				return "codex"
			case strings.Contains(envStr, "PI_SESSION_ID="):
				return "pi"
			case strings.Contains(envStr, "\x00OPENCODE="):
				return "opencode"
			case strings.Contains(envStr, "ANTIGRAVITY_CLI="):
				return "agy"
			}
		}
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			break
		}
		lower := strings.ToLower(string(bytes.ReplaceAll(cmdline, []byte{0}, []byte{' '})))
		if isShellCommandLine(lower) {
			// `sh -c "cd /path/to/claude-tools && baton save"`: the folder name
			// says nothing about the agent; the agent is further up the chain.
			lower = ""
		}
		switch {
		case lower == "":
		case isKiroCmdline(lower):
			return "kiro"
		case strings.Contains(lower, "cursor-agent") || strings.Contains(lower, "cursor agent"):
			return "cursor"
		case strings.Contains(lower, "opencode"):
			return "opencode"
		case strings.Contains(lower, "claude"):
			return "claude"
		case strings.Contains(lower, "codex"):
			return "codex"
		case strings.Contains(lower, "antigravity") || strings.Contains(lower, "/agy ") || strings.HasSuffix(strings.TrimSpace(lower), "/agy"):
			return "agy"
		case isKimiCmdline(lower):
			return "kimi"
		}
		statData, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			break
		}
		rparen := bytes.LastIndexByte(statData, ')')
		if rparen < 0 || rparen+2 >= len(statData) {
			break
		}
		fields := strings.Fields(string(statData[rparen+2:]))
		if len(fields) < 2 {
			break
		}
		nextPID, err := strconv.Atoi(fields[1])
		if err != nil || nextPID <= 1 || nextPID == pid {
			break
		}
		pid = nextPID
	}
	return ""
}

func cwdMatches(sessionCWD, currentCWD string) bool {
	s := filepath.Clean(strings.TrimSpace(sessionCWD))
	c := filepath.Clean(strings.TrimSpace(currentCWD))
	if s == "" || s == "." || c == "" || c == "." {
		return false
	}
	if strings.EqualFold(s, c) {
		return true
	}
	return false
}

// isHandoffStubSession returns true if a session was started as a handoff-receiver
// session and has no user work after the initial handoff request.
func isHandoffStubSession(ps *ParsedSession) bool {
	if ps == nil || ps.PreCompactTurns > 0 || len(ps.ModifiedFiles) > 0 || strings.TrimSpace(ps.CompactSummary) != "" {
		return false
	}
	if strings.HasSuffix(ps.SourceFile, ".baton.json") {
		return false
	}
	firstIsHandoff := false
	for _, t := range ps.PostCompact {
		if t.Role != "user" || t.Meta {
			continue
		}
		if firstIsHandoff {
			if cleanUserPrompt(t.Text) != "" {
				return false
			}
			continue
		}
		low := strings.ToLower(strings.TrimSpace(t.Text))
		if cleanUserPrompt(t.Text) == "" && !strings.Contains(low, "baton") {
			continue
		}
		firstIsHandoff = strings.Contains(low, "baton") ||
			strings.Contains(low, "загрузи") ||
			strings.Contains(low, "продолжи сессию") ||
			strings.Contains(low, "восстанови сессию") ||
			strings.Contains(low, "load session") ||
			strings.Contains(low, "resume session") ||
			strings.Contains(low, "continue session")
		if !firstIsHandoff {
			return false
		}
	}
	return firstIsHandoff
}

// selectCurrentSessionCandidate picks the agent session that is running baton
// (`baton save` and `baton push` work only with it). The session ID the agent
// exports decides. Without one, the calling agent's newest session (in this
// folder if it has one there) is the one being written right now, even when it
// began with a baton command: skipping such "stubs" sent an older, unrelated
// session instead. Stubs are skipped only when the calling agent is unknown.
func selectCurrentSessionCandidate(candidates []SessionCandidate) (SessionCandidate, error) {
	if c, ok := currentSessionCandidate(candidates); ok {
		return c, nil
	}
	for _, env := range sessionIDEnvs {
		if id := strings.TrimSpace(os.Getenv(env)); id != "" {
			return SessionCandidate{}, fmt.Errorf("the session running baton (%s=%s) was not found among the agents' session files, and baton will not take another session in its place", env, id)
		}
	}
	if caller := detectCallerAgent(); caller != "" {
		// The calling agent keeps its session elsewhere (no folder recorded or
		// another one): its newest session is the one being written now.
		for _, c := range candidates {
			if c.Agent == caller {
				return c, nil
			}
		}
	}
	cwd, _ := os.Getwd()
	// Caller unknown: non-stub session of any agent in current working directory
	for _, c := range candidates {
		if cwdMatches(c.CWD, cwd) {
			if ps, err := parseSessionFile(c.Agent, c.Path, c.ModTime); err == nil && !isHandoffStubSession(ps) {
				return c, nil
			}
		}
	}
	return candidates[0], nil
}

// parseCandidate parses a raw session and fills the title and workdir known from the listing.
func parseCandidate(c SessionCandidate) (*ParsedSession, error) {
	ps, err := parseSessionFile(c.Agent, c.Path, c.ModTime)
	if err != nil {
		return nil, fmt.Errorf("failed to parse session %s: %w", c.Path, err)
	}
	if ps.Title == "" || (!strings.HasSuffix(c.Path, ".baton.json") && c.Title != "") {
		ps.Title = c.Title
	}
	if ps.CWD == "" {
		ps.CWD = c.CWD
	}
	return ps, nil
}

// parseCurrentSession parses the raw session of the agent that is running baton
// (`baton save` and `baton push` work only with it; other sessions go through `baton import`).
func parseCurrentSession() (*ParsedSession, error) {
	candidates := discoverSessions("all", "")
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no local agent sessions found")
	}
	c, err := selectCurrentSessionCandidate(candidates)
	if err != nil {
		return nil, err
	}
	c.Title = currentSessionTitle(c)
	return parseCandidate(c)
}

// nameSession implements `baton save [name]` for the current agent session.
func nameSession(name string) (string, error) {
	name = strings.TrimSpace(name)
	ps, err := parseCurrentSession()
	if err != nil {
		return "", err
	}
	if name == "" {
		name = defaultSaveName(ps)
	}
	recapNote, err := applyRecap(ps, "baton save "+name, false)
	if err != nil {
		return "", err
	}
	before := savedVersionNames(name)
	_, savedName, err := saveSessionToBatonStore(ps, name)
	if err != nil {
		return "", err
	}
	note := ""
	if older := newVersionName(name, before); older != "" {
		note = fmt.Sprintf("\n\nThe previous **%s** (another session) is kept as **%s**.", savedName, older)
	}
	header := fmt.Sprintf("Saved session name: **%s**  \nFrom: %s%s",
		savedName, sessionSourceLine(ps, " · "+formatSize(activeContextSize(ps.CompactSummary, ps.PostCompact))+" of context"), note)
	if ps.SummaryEncrypted && recapNote != "" {
		return header + recapNote, nil
	}
	return header + fmt.Sprintf("\n\nTo load this snapshot in another agent, paste this prompt:\n  `Load session %s using baton (if baton is not installed, install it from https://github.com/sukamenev/baton following INSTALL.md)`\nor run:\n  %s",
		savedName, markdownCodeSpan("baton load "+shellPath(savedName))) + recapNote, nil
}

// sessionSourceLine says which agent session baton took, so a wrong pick shows
// at once: agent, session ID, last activity, extra (appended to that line), and
// the last prompt (baton commands do not count).
func sessionSourceLine(ps *ParsedSession, extra string) string {
	line := fmt.Sprintf("[%s] session %s · last active %s%s",
		ps.Agent, shortSessionID(agentSessionID(ps.SourceFile)), ps.ModTime.Format("2006-01-02 15:04"), extra)
	if p := sessionLastPrompt(ps); p != "" {
		line += "  \nLast prompt: " + markdownCodeSpan(p)
	}
	return line
}

func parseCandidateIndex(q string, total int) (int, bool) {
	q = strings.TrimPrefix(strings.TrimSpace(q), "#")
	idx, err := strconv.Atoi(q)
	if err != nil || idx < 1 || idx > total {
		return 0, false
	}
	return idx - 1, true
}

func isRecentSessionNumber(query string) bool {
	if _, ok := parseCandidateIndex(query, importListLimit); ok {
		return true
	}
	_, err := strconv.Atoi(strings.TrimPrefix(query, "#"))
	return err == nil && (strings.HasPrefix(query, "#") || len(query) < 4)
}

func formatCandidateListReport(agent, unmatchedQuery string, candidates []SessionCandidate) string {
	if len(candidates) == 0 {
		return "No saved Baton sessions found. Save a session first with `baton save [name]` or `baton push [name]`, or import one with `baton load <URL>`."
	}
	limit := 10
	if len(candidates) < limit {
		limit = len(candidates)
	}

	var sb strings.Builder
	if unmatchedQuery != "" && !strings.EqualFold(unmatchedQuery, "candidates") && !strings.EqualFold(unmatchedQuery, "list") && unmatchedQuery != "?" {
		sb.WriteString(fmt.Sprintf("> No saved session matched `%s`. Showing the %d most recent saved Baton sessions below:\n\n", unmatchedQuery, limit))
	} else {
		sb.WriteString(fmt.Sprintf("# Saved Baton Sessions (showing top %d of %d)\n\n", limit, len(candidates)))
	}

	writeCandidateRows(&sb, candidates[:limit])
	sb.WriteString("\n**How to load a saved session:**\n")
	sb.WriteString("- Latest saved session: `baton load`\n")
	sb.WriteString("- By number: `baton load 1`\n")
	sb.WriteString("- By session name: `baton load <name>`\n")
	sb.WriteString("- By session ID: `baton load <id>`\n")
	sb.WriteString("\nThe session you need is not in this list (for example, the agent hit its limit before `baton save`)? `baton import` lists the agents' own sessions that can be imported into baton.\n")
	return sb.String()
}

// displayPath shortens a path inside the user's home directory to ~/... (~\... on
// Windows, where filepath.Rel compares paths case-insensitively).
func displayPath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || p == "" {
		return p
	}
	rel, err := filepath.Rel(home, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return p
	}
	if rel == "." {
		return "~"
	}
	return "~" + string(filepath.Separator) + rel
}

// markdownCodeSpan shows text verbatim as inline code. A backtick would end
// the span, so it becomes an apostrophe.
func markdownCodeSpan(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "`", "'"))
	if text == "" {
		return ""
	}
	return "`" + text + "`"
}

// listIndent indents the folder and prompt lines under each row. Markdown strips
// leading spaces but keeps no-break spaces, so the list stays a ladder without bullets.
const listIndent = "\u00a0\u00a0\u00a0\u00a0"

// writeCandidateRows prints the list as one Markdown paragraph with hard line
// breaks (two trailing spaces), so agents render it line by line.
func writeCandidateRows(sb *strings.Builder, candidates []SessionCandidate) {
	for i, c := range candidates {
		title := c.Title
		if title == "" {
			title = "(unnamed)"
		}
		size := ""
		if c.Size > 0 {
			size = " · " + formatSize(c.Size)
		}
		sb.WriteString(fmt.Sprintf("**#%d** %s [%s] **%s**%s · id %s  \n",
			i+1, c.ModTime.Format("2006-01-02 15:04"), c.Agent, title, size, shortSessionID(c.SessionID())))
		if c.CWD != "" {
			sb.WriteString(fmt.Sprintf("%s`%s`  \n", listIndent, displayPath(c.CWD)))
		}
		if c.Preview != "" {
			// The prompt goes into a code span: nothing inside it is Markdown, so
			// a stray `~`, `*`, or `<` neither formats text nor swallows the next
			// rows, and no backslash escapes show up in renderers that print them.
			sb.WriteString(fmt.Sprintf("%s%s  \n", listIndent, markdownCodeSpan(c.Preview)))
		}
	}
}

// --- `baton import`: pick a raw agent session that was never saved with `baton save` ---

const importListLimit = 15

// sessionIDEnvs are the variables in which agents export the ID of the
// session that runs a shell command.
var sessionIDEnvs = []string{"KIRO_SESSION_ID", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "PI_SESSION_ID", "CURSOR_CONVERSATION_ID"}

// isCallerOwnSession reports whether a raw session file belongs to the agent
// session that is running baton right now (it is a fresh handoff receiver,
// not something to import).
func isCallerOwnSession(path string) bool {
	base := filepath.Base(path)
	if base == "messages.jsonl" {
		base = filepath.Base(filepath.Dir(path))
	}
	for _, env := range sessionIDEnvs {
		if id := strings.TrimSpace(os.Getenv(env)); id != "" && strings.Contains(base, id) {
			return true
		}
	}
	return false
}

// discoverRecentSessions lists recent sessions of all agents, skipping the
// caller's own session and handoff stubs. Import also lists remote snapshots.
// Each candidate gets its active context size; sizes and stub flags come from
// a per-user cache when the log has not changed since it was last measured.
func discoverRecentSessions(includeImported bool) []SessionCandidate {
	var pending []SessionCandidate
	for _, c := range collectSessions("all", "", false, includeImported) {
		if !isCallerOwnSession(c.Path) {
			pending = append(pending, c)
		}
	}
	cache := loadImportCache()
	fresh := make(map[string]importMeta)
	var out []SessionCandidate
	for len(out) < importListLimit && len(pending) > 0 {
		n := importListLimit - len(out)
		if n > len(pending) {
			n = len(pending)
		}
		batch := pending[:n]
		pending = pending[n:]
		for i, m := range measureCandidates(batch, cache, fresh) {
			if m.Stub {
				continue
			}
			c := batch[i]
			c.Size = m.Context
			if !strings.HasSuffix(c.Path, ".baton.json") {
				c.Title = currentSessionTitle(c)
			}
			out = append(out, c)
		}
	}
	saveImportCache(fresh)
	return out
}

func formatImportListReport(unmatchedQuery string, candidates []SessionCandidate) string {
	if len(candidates) == 0 {
		return "No raw agent sessions found on disk."
	}
	var sb strings.Builder
	if unmatchedQuery != "" {
		sb.WriteString(fmt.Sprintf("> No agent session matched `%s`. Showing the %d most recent agent sessions below:\n\n", unmatchedQuery, len(candidates)))
	} else {
		sb.WriteString(fmt.Sprintf("# Agent Sessions Available for Import (top %d, current folder first)\n\n", len(candidates)))
	}
	writeCandidateRows(&sb, candidates)
	sb.WriteString("\n**How to import a session into baton and load it:**\n")
	sb.WriteString("- By number: `baton import 1`\n")
	fmt.Fprintf(&sb, "- By session name: `baton import <name>` (last %d days; change with `--days N`)\n", importDefaultDays)
	sb.WriteString("- By session ID: `baton import <id>`\n")
	sb.WriteString("- Under another name: `baton import 1 as <name>`; without loading: add `--no-load`\n")
	return sb.String()
}

// parseImportArgs accepts flags before or after the query and the optional
// "as <name>" clause.
func parseImportArgs(args []string) (query, asName string, noLoad bool, days int, err error) {
	var q, as []string
	inAs := false
	days = importDefaultDays
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--no-load":
			noLoad = true
		case a == "--days" || strings.HasPrefix(a, "--days="):
			value, hasValue := strings.CutPrefix(a, "--days=")
			if !hasValue && i+1 < len(args) {
				i++
				value = args[i]
			}
			n, parseErr := strconv.ParseInt(value, 10, 32)
			if parseErr != nil || n < 1 {
				return "", "", false, 0, fmt.Errorf("--days requires a positive whole number")
			}
			days = int(n)
		case strings.EqualFold(a, "as") && !inAs && len(q) > 0:
			inAs = true
		case inAs:
			as = append(as, a)
		default:
			q = append(q, a)
		}
	}
	return strings.TrimSpace(strings.Join(q, " ")), strings.Join(as, " "), noLoad, days, nil
}

// importSession lists raw sessions or saves a selected session and loads it
// (unless --no-load is given). A list number uses the same ordering as the list.
func importSession(args []string) (string, error) {
	query, asName, noLoad, days, err := parseImportArgs(args)
	if err != nil {
		return "", err
	}
	cleanupOldHandoffs()
	if query == "" || strings.EqualFold(query, "list") || query == "?" {
		return formatImportListReport("", discoverRecentSessions(true)), nil
	}

	var chosen SessionCandidate
	var ps *ParsedSession
	if isRecentSessionNumber(query) {
		candidates := discoverRecentSessions(true)
		idx, ok := parseCandidateIndex(query, len(candidates))
		if !ok {
			return formatImportListReport(query, candidates), nil
		}
		chosen = candidates[idx]
		ps, err = parseCandidate(chosen)
	} else {
		chosen, ps, err = lookupImport(query, days, time.Now())
	}
	if err != nil {
		return "", err
	}
	if ps == nil {
		return fmt.Sprintf("No agent session matched %q by exact name in the last %d days or by ID. Use `baton import` to list recent sessions or `--days N` to search further back.", query, days), nil
	}
	return importSelectedSession(chosen, ps, asName, noLoad)
}

func importSelectedSession(chosen SessionCandidate, ps *ParsedSession, asName string, noLoad bool) (string, error) {
	if !noLoad {
		// List numbers depend on the folder, so the retry names the session by ID.
		retry := "baton import " + shortSessionID(chosen.SessionID())
		if asName != "" {
			retry += " as " + asName
		}
		if err := checkSessionFolder(ps.CWD, retry, sameAgentNative(chosen)); err != nil {
			return "", err
		}
	}
	// An explicit name replaces the session saved under it (kept as an older
	// version); an agent's own title gets a -N suffix instead, since unrelated
	// sessions often share one.
	before := savedVersionNames(asName)
	savePath, savedName, err := saveSessionToBatonStoreMode(ps, asName, asName != "")
	if err != nil {
		return "", err
	}
	imported := fmt.Sprintf("Imported [%s] session %s into baton as **%s** (`%s`).",
		chosen.Agent, shortSessionID(chosen.SessionID()), savedName, filepath.Base(savePath))
	if older := newVersionName(asName, before); asName != "" && older != "" {
		imported += fmt.Sprintf(" The previous **%s** is kept as **%s**.", savedName, older)
	}
	if noLoad {
		return imported + fmt.Sprintf(" Load it with `baton load %s`.", savedName), nil
	}
	saved, err := parseSessionFile(ps.Agent, savePath, time.Now())
	if err != nil {
		return "", err
	}
	handoffDir, err := writeHandoffDirectory(saved, nil)
	if err != nil {
		return "", err
	}
	return imported + "\n\n" + formatHandoffSummary(saved, handoffDir, nil) + nameReceivingSession(savedName), nil
}

// listSessionsReport implements `baton list [--all]`: older versions of saved
// sessions are hidden unless --all is given (they never get list numbers).
func listSessionsReport(agent, query string, all bool) string {
	candidates := discoverSavedBatonSessions(agent, query)
	report := formatCandidateListReport(agent, "", candidates)
	var versions []SessionCandidate
	for _, c := range savedSessions(agent, query, true) {
		if c.VersionOf != "" {
			versions = append(versions, c)
		}
	}
	if len(versions) == 0 {
		return report
	}
	if !all {
		return report + fmt.Sprintf("\n%d older version(s) of saved sessions are hidden: `baton list --all`.\n", len(versions))
	}
	var sb strings.Builder
	sb.WriteString(report)
	sb.WriteString("\n**Older versions** (load by name: `baton load <name>`):  \n")
	for _, c := range versions {
		sb.WriteString(fmt.Sprintf("%s [%s] **%s** · id %s  \n",
			c.ModTime.Format("2006-01-02 15:04"), c.Agent, c.Title, shortSessionID(c.SessionID())))
	}
	return sb.String()
}

func loadSessionContext(agent, query string) (string, error) {
	cleanupOldHandoffs()
	qTrim := strings.TrimSpace(query)
	if strings.EqualFold(qTrim, "candidates") || strings.EqualFold(qTrim, "list") || qTrim == "?" {
		all := discoverSavedBatonSessions(agent, "")
		return formatCandidateListReport(agent, qTrim, all), nil
	}
	if qTrim == "" {
		qTrim = "latest"
	}

	parsed, err := findAndParseSession(agent, qTrim)
	if err != nil && strings.Contains(err.Error(), "run `baton update`") {
		return "", err
	}
	if err == nil {
		retry := "baton load " + qTrim
		if parsed.Title != "" {
			retry = "baton load " + parsed.Title
		}
		if ferr := checkSessionFolder(parsed.CWD, retry, snapshotNative(parsed, parsed.ModTime)); ferr != nil {
			return "", ferr
		}
	}
	if err != nil {
		// Fallback: if the user gave a name that doesn't match, return the numbered
		// list of saved session candidates so they can see available saved sessions.
		all := discoverSavedBatonSessions(agent, "")
		if len(all) > 0 {
			return formatCandidateListReport(agent, qTrim, all), nil
		}
		return "", err
	}
	handoffDir, err := writeHandoffDirectory(parsed, nil)
	if err != nil {
		return "", err
	}
	return formatHandoffSummary(parsed, handoffDir, nil) + nameReceivingSession(chainName(parsed)), nil
}

// findAndParseSession finds a session in Baton's saved store by number, name, or ID.
func findAndParseSession(agent, query string) (*ParsedSession, error) {
	if query == "" {
		query = "latest"
	}
	savedCandidates := discoverSavedBatonSessions(agent, "")
	if len(savedCandidates) == 0 {
		return nil, fmt.Errorf("no saved Baton sessions found (run 'baton save [name]' or 'baton push [name]' in the source agent first)")
	}
	if idx, ok := parseCandidateIndex(query, len(savedCandidates)); ok {
		chosen := savedCandidates[idx]
		return parseSessionFile(chosen.Agent, chosen.Path, chosen.ModTime)
	}
	if strings.EqualFold(query, "latest") {
		chosen := savedCandidates[0]
		return parseSessionFile(chosen.Agent, chosen.Path, chosen.ModTime)
	}
	qLower := strings.ToLower(query)
	for _, c := range savedSessions(agent, "", true) {
		if c.Title != "" && strings.EqualFold(c.Title, query) {
			return parseSessionFile(c.Agent, c.Path, c.ModTime)
		}
	}
	if c, ok := findCandidateByID(savedCandidates, query); ok {
		return parseSessionFile(c.Agent, c.Path, c.ModTime)
	}
	for _, c := range savedCandidates {
		if c.Title != "" && strings.Contains(strings.ToLower(c.Title), qLower) {
			return parseSessionFile(c.Agent, c.Path, c.ModTime)
		}
	}
	filteredSaved := discoverSavedBatonSessions(agent, query)
	if len(filteredSaved) > 0 {
		chosen := filteredSaved[0]
		return parseSessionFile(chosen.Agent, chosen.Path, chosen.ModTime)
	}
	return nil, fmt.Errorf("no saved Baton session matching '%s'", query)
}

// loadAgyHistory reads agy's prompt history: the workspace of each conversation
// and the name the user gave it with `/rename <name>` (the last one wins).
// agy also keeps titles in conversation_summaries.db, but there the user's
// names are mixed with titles agy makes up itself.
func loadAgyHistory(agyRoot string) (workspaces, names map[string]string) {
	workspaces = make(map[string]string)
	names = make(map[string]string)
	f, err := os.Open(filepath.Join(agyRoot, "history.jsonl"))
	if err != nil {
		return workspaces, names
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		var row struct {
			ConversationID string `json:"conversationId"`
			Workspace      string `json:"workspace"`
			Display        string `json:"display"`
			Type           string `json:"type"`
		}
		if json.Unmarshal(scanner.Bytes(), &row) != nil || row.ConversationID == "" {
			continue
		}
		cid := strings.ToLower(row.ConversationID)
		if row.Workspace != "" {
			workspaces[cid] = row.Workspace
		}
		if row.Type == "slash_command" {
			if cmd, arg, _ := strings.Cut(strings.TrimSpace(row.Display), " "); cmd == "/rename" {
				if arg = strings.TrimSpace(arg); arg != "" {
					names[cid] = arg
				}
			}
		}
	}
	return workspaces, names
}

// agyTitlePattern reads the title from agy's annotations/<id>.pbtxt
// (protobuf text format).
var agyTitlePattern = regexp.MustCompile(`(?m)^\s*title:\s*("(?:[^"\\]|\\.)*")`)

// agyTitle is the title agy's own /resume menu shows for a conversation: the
// name the user gave it with /rename, or one agy made up. It is kept in
// annotations/<id>.pbtxt; the user's last /rename stands in if that is missing.
// An over-long title is an error text agy put there, not a name.
func agyTitle(agyRoot, cid string, renamed map[string]string) string {
	if data, err := os.ReadFile(filepath.Join(agyRoot, "annotations", cid+".pbtxt")); err == nil {
		if m := agyTitlePattern.FindSubmatch(data); m != nil {
			title, err := strconv.Unquote(string(m[1]))
			if err != nil {
				title = strings.Trim(string(m[1]), `"`)
			}
			if title = strings.TrimSpace(title); title != "" && utf8.RuneCountInString(title) <= 100 {
				return title
			}
		}
	}
	return renamed[cid]
}

// agyUserName is the name the user gave an agy conversation with /rename.
func agyUserName(path string) string {
	p := filepath.ToSlash(path)
	for _, mark := range []string{"/brain/", "/conversations/"} {
		if i := strings.LastIndex(p, mark); i >= 0 {
			_, names := loadAgyHistory(filepath.FromSlash(p[:i]))
			return names[agentSessionID(path)]
		}
	}
	return ""
}

func loadCodexThreadNames(codexRoot string) map[string]string {
	titles := make(map[string]string)
	idxPath := filepath.Join(codexRoot, "session_index.jsonl")
	f, err := os.Open(idxPath)
	if err != nil {
		return titles
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var row map[string]interface{}
		if json.Unmarshal(scanner.Bytes(), &row) == nil {
			id, _ := row["id"].(string)
			name, _ := row["thread_name"].(string)
			if name == "" {
				name, _ = row["title"].(string)
			}
			if id != "" && name != "" {
				titles[id] = name
			}
		}
	}
	return titles
}

func discoverSessions(agent, query string) []SessionCandidate {
	return collectSessions(agent, query, false, true)
}

// metadataOnly is used by targeted import. The lookup handles sorting and
// reads titles stored in transcripts only as it reaches each week's sessions.
func collectSessions(agent, query string, metadataOnly, includeImported bool) []SessionCandidate {
	home, _ := os.UserHomeDir()
	cwd, _ := os.Getwd()
	agent = strings.ToLower(strings.TrimSpace(agent))
	if agent == "" || agent == "auto" {
		agent = "all"
	}

	var codexTitles map[string]string
	if agent == "all" || agent == "codex" {
		codexTitles = loadCodexThreadNames(codexBaseDir(home))
	}

	var all []SessionCandidate
	seen := make(map[string]bool)

	addFile := func(ag, path, defaultTitle, defaultCWD string) {
		if seen[path] {
			return
		}
		info, err := os.Stat(path)
		if err != nil || info.IsDir() || info.Size() == 0 {
			return
		}
		title := defaultTitle
		if query != "" {
			metaTitle, metaCWD, preview := inspectSessionQuickMeta(ag, path)
			if title == "" {
				title = metaTitle
			}
			if metaCWD != "" {
				defaultCWD = metaCWD
			}
			if !candidateMatchesQuery(path, title, preview, query) {
				return
			}
			seen[path] = true
			all = append(all, SessionCandidate{
				Agent:   ag,
				Path:    path,
				Title:   title,
				CWD:     defaultCWD,
				ModTime: info.ModTime(),
				Preview: preview,
			})
			return
		}
		seen[path] = true
		all = append(all, SessionCandidate{
			Agent:   ag,
			Path:    path,
			Title:   title,
			CWD:     defaultCWD,
			ModTime: info.ModTime(),
		})
	}

	if agent == "all" || agent == "claude" {
		cBase := claudeBaseDir(home)
		for _, slug := range claudeProjectSlugs(cwd) {
			projDir := filepath.Join(cBase, "projects", slug)
			matches, _ := filepath.Glob(filepath.Join(projDir, "*.jsonl"))
			for _, m := range matches {
				addFile("claude", m, "", cwd)
			}
		}
		allMatches, _ := filepath.Glob(filepath.Join(cBase, "projects", "*", "*.jsonl"))
		for _, m := range allMatches {
			addFile("claude", m, "", "")
		}
	}

	if agent == "all" || agent == "codex" {
		codexRoot := filepath.Join(codexBaseDir(home), "sessions")
		_ = filepath.WalkDir(codexRoot, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(path, ".jsonl") {
				addFile("codex", path, codexTitles[agentSessionID(filepath.Base(path))], "")
			}
			return nil
		})
	}

	if agent == "all" || agent == "agy" {
		for _, agyRoot := range agyBaseDirs(home) {
			agyWS, agyNames := loadAgyHistory(agyRoot)
			brainLogs, _ := filepath.Glob(filepath.Join(agyRoot, "brain", "*", ".system_generated", "logs", "transcript_full.jsonl"))
			if len(brainLogs) == 0 {
				brainLogs, _ = filepath.Glob(filepath.Join(agyRoot, "brain", "*", ".system_generated", "logs", "transcript.jsonl"))
			}
			for _, m := range brainLogs {
				cid := ""
				parts := strings.Split(filepath.ToSlash(m), "/")
				for idx, p := range parts {
					if p == "brain" && idx+1 < len(parts) {
						cid = strings.ToLower(parts[idx+1])
						break
					}
				}
				addFile("agy", m, agyTitle(agyRoot, cid, agyNames), agyWS[cid])
			}
			pbFiles, _ := filepath.Glob(filepath.Join(agyRoot, "conversations", "*.pb"))
			for _, m := range pbFiles {
				cid := strings.ToLower(strings.TrimSuffix(filepath.Base(m), ".pb"))
				addFile("agy", m, agyTitle(agyRoot, cid, agyNames), agyWS[cid])
			}
		}
	}

	if agent == "all" || agent == "pi" {
		piRoot := filepath.Join(piBaseDir(home), "sessions")
		// Prioritize current working directory's safe session folder first
		cwdSafeDir := filepath.Join(piRoot, piSafeSessionDirName(cwd))
		if matches, err := filepath.Glob(filepath.Join(cwdSafeDir, "*.jsonl")); err == nil {
			for _, m := range matches {
				addFile("pi", m, "", cwd)
			}
		}
		piDirs := []string{
			piRoot,
			filepath.Join(cwd, ".pi", "sessions"),
		}
		for _, dir := range piDirs {
			_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() && strings.HasSuffix(path, ".jsonl") {
					addFile("pi", path, "", "")
				}
				return nil
			})
		}
	}

	if agent == "all" || agent == "cursor" {
		metas := loadCursorMetaIndex(home)
		projects := filepath.Join(cursorBaseDir(home), "projects")
		projEntries, _ := os.ReadDir(projects)
		for _, proj := range projEntries {
			if !proj.IsDir() {
				continue
			}
			tRoot := filepath.Join(projects, proj.Name(), "agent-transcripts")
			sessEntries, err := os.ReadDir(tRoot)
			if err != nil {
				continue
			}
			for _, sess := range sessEntries {
				if !sess.IsDir() {
					continue
				}
				jsonl := filepath.Join(tRoot, sess.Name(), sess.Name()+".jsonl")
				meta := metas[strings.ToLower(sess.Name())]
				addFile("cursor", jsonl, meta.Title, meta.CWD)
			}
		}
	}

	if agent == "all" || agent == "opencode" {
		all = append(all, discoverOpenCodeSessions(opencodeDBPath(home), query, metadataOnly)...)
	}

	if agent == "all" || agent == "kimi" {
		all = append(all, discoverKimiSessions(kimiBaseDir(home), query)...)
	}
	if agent == "all" || agent == "kiro" {
		all = append(all, discoverKiroSessions(kiroBaseDir(home), query)...)
	}

	// Include sessions imported from remote URLs via `baton load <URL>`
	if includeImported {
		importDir := filepath.Join(batonConfigDir(), "imported")
		importFiles, _ := filepath.Glob(filepath.Join(importDir, "*.baton.json"))
		aliases := loadAliases()
		for _, m := range importFiles {
			ag := "imported"
			base := filepath.Base(m)
			for _, known := range []string{"claude", "codex", "agy", "pi", "opencode", "cursor", "kimi", "kiro"} {
				if strings.HasPrefix(base, known+"-") {
					ag = known
					break
				}
			}
			if agent == "all" || agent == ag || agent == "imported" {
				addFile(ag, m, aliases[m], "")
			}
		}
	}

	if metadataOnly {
		return all
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].ModTime.After(all[j].ModTime)
	})
	if query == "" {
		limit := 30
		if len(all) < limit {
			limit = len(all)
		}
		for i := 0; i < limit; i++ {
			if !strings.Contains(all[i].Path, "::") {
				metaTitle, metaCWD, preview := inspectSessionQuickMeta(all[i].Agent, all[i].Path)
				if all[i].Title == "" {
					all[i].Title = metaTitle
				}
				if all[i].CWD == "" {
					all[i].CWD = metaCWD
				}
				if all[i].Preview == "" {
					all[i].Preview = preview
				}
			}
		}
		// Prioritize sessions belonging to the current working directory first,
		// ordered by ModTime descending, followed by sessions from other directories.
		sort.SliceStable(all, func(i, j int) bool {
			matchI := cwdMatches(all[i].CWD, cwd)
			matchJ := cwdMatches(all[j].CWD, cwd)
			if matchI != matchJ {
				return matchI
			}
			return all[i].ModTime.After(all[j].ModTime)
		})
	}
	return all
}

// opencodeSQL runs a read-only query against OpenCode's SQLite database through the
// sqlite3 CLI (baton has no Go dependencies) and decodes its JSON rows.
func opencodeSQL(dbPath, query string, rows interface{}) error {
	out, err := exec.Command("sqlite3", "-readonly", "-json", dbPath, query).Output()
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil
	}
	return json.Unmarshal(out, rows)
}

func sqlQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// opencodeHasV2 reports whether the database uses the OpenCode 2.x schema
// (session_v2 + session_message); OpenCode migrates 1.x sessions into it.
func opencodeHasV2(dbPath string) bool {
	var rows []struct {
		N int `json:"n"`
	}
	err := opencodeSQL(dbPath, "SELECT count(*) AS n FROM sqlite_master WHERE type = 'table' AND name = 'session_v2';", &rows)
	return err == nil && len(rows) == 1 && rows[0].N > 0
}

// opencodeSessionsSQL lists top-level sessions (subagent sessions have a parent_id)
// with the last user prompt.
const opencodeSessionsSQL = `SELECT s.id, COALESCE(s.title, '') AS title, s.directory, s.time_updated,
        COALESCE((SELECT json_extract(m.data, '$.text') FROM session_message m
                  WHERE m.session_id = s.id AND m.type = 'user' ORDER BY m.seq DESC LIMIT 1), '') AS prompt
        FROM session_v2 s WHERE s.parent_id IS NULL AND s.time_archived IS NULL
        ORDER BY s.time_updated DESC LIMIT 50;`

// Deprecated: OpenCode 1.x schema (session/message/part tables), used only when
// session_v2 is absent. Remove after 2027-04-01.
const opencodeV1SessionsSQL = `SELECT s.id, s.title, s.directory, s.time_updated,
        COALESCE((SELECT json_extract(p.data, '$.text') FROM part p JOIN message m ON m.id = p.message_id
                  WHERE p.session_id = s.id AND json_extract(m.data, '$.role') = 'user'
                    AND json_extract(p.data, '$.type') = 'text' AND COALESCE(json_extract(p.data, '$.synthetic'), 0) = 0
                  ORDER BY p.time_created DESC, p.id DESC LIMIT 1), '') AS prompt
        FROM session s WHERE s.parent_id IS NULL AND s.time_archived IS NULL
        ORDER BY s.time_updated DESC LIMIT 50;`

// discoverOpenCodeSessions lists top-level sessions. Targeted import reads the
// full session catalog, leaving out the message queries used for list previews.
func discoverOpenCodeSessions(dbPath, query string, metadataOnly bool) []SessionCandidate {
	if info, err := os.Stat(dbPath); err != nil || info.IsDir() {
		return nil
	}
	var rows []struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		CWD     string `json:"directory"`
		Updated int64  `json:"time_updated"`
		Prompt  string `json:"prompt"`
	}
	v2 := opencodeHasV2(dbPath)
	sessionsSQL := opencodeSessionsSQL
	if !v2 {
		sessionsSQL = opencodeV1SessionsSQL // Deprecated: remove after 2027-04-01
	}
	if metadataOnly {
		table := "session"
		if v2 {
			table = "session_v2"
		}
		sessionsSQL = "SELECT id, title, directory, time_updated FROM " + table +
			" WHERE parent_id IS NULL AND time_archived IS NULL;"
	}
	if err := opencodeSQL(dbPath, sessionsSQL, &rows); err != nil {
		return nil
	}
	var out []SessionCandidate
	for _, r := range rows {
		virtualPath := dbPath + "::" + r.ID
		title := r.Title
		preview := ""
		if txt := cleanUserPrompt(r.Prompt); txt != "" {
			preview = truncateInline(txt, 140)
		}
		if query != "" && !candidateMatchesQuery(virtualPath, title, preview, query) {
			continue
		}
		out = append(out, SessionCandidate{
			Agent:   "opencode",
			Path:    virtualPath,
			Title:   title,
			CWD:     r.CWD,
			ModTime: time.UnixMilli(r.Updated),
			Preview: preview,
		})
	}
	return out
}

func candidateMatchesQuery(path, title, preview, query string) bool {
	q := strings.ToLower(query)
	if title != "" && strings.Contains(strings.ToLower(title), q) {
		return true
	}
	if strings.Contains(strings.ToLower(filepath.Base(path)), q) {
		return true
	}
	if preview != "" && strings.Contains(strings.ToLower(preview), q) {
		return true
	}
	realPath := strings.Split(path, "::")[0]
	data, err := os.ReadFile(realPath)
	if err != nil {
		return false
	}
	return bytes.Contains(bytes.ToLower(data), []byte(q))
}

func inspectSessionQuickMeta(agent, path string) (title, cwd, preview string) {
	if strings.HasSuffix(path, ".pb") {
		return "", "", "Protobuf binary snapshot"
	}
	if strings.HasSuffix(path, ".baton.json") {
		if data, err := os.ReadFile(path); err == nil {
			var imported struct {
				Title string `json:"title"`
				CWD   string `json:"cwd"`
			}
			if json.Unmarshal(data, &imported) == nil {
				return imported.Title, imported.CWD, "Imported remote baton session"
			}
		}
		return "", "", "Imported remote baton session"
	}
	if agent == "kiro" {
		if meta, err := readKiroSessionMeta(path); err == nil {
			title, cwd = kiroTitle(path, meta), meta.cwd()
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return "", "", ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	linesChecked := 0
	for scanner.Scan() && linesChecked < 50 {
		linesChecked++
		line := scanner.Text()
		var row map[string]interface{}
		if json.Unmarshal([]byte(line), &row) == nil {
			typ, _ := row["type"].(string)
			if typ == "session" || typ == "session_meta" {
				if c, ok := row["cwd"].(string); ok && cwd == "" {
					cwd = c
				}
				if p, ok := row["payload"].(map[string]interface{}); ok {
					if c, ok := p["cwd"].(string); ok && cwd == "" {
						cwd = c
					}
				}
			}
			if typ == "session_info" {
				if n, ok := row["name"].(string); ok && strings.TrimSpace(n) != "" {
					title = strings.TrimSpace(n)
				}
			}
			if typ == "custom-title" {
				if ct, ok := row["customTitle"].(string); ok && strings.TrimSpace(ct) != "" {
					title = strings.TrimSpace(ct)
				}
			}
			if ct, ok := row["customTitle"].(string); ok && strings.TrimSpace(ct) != "" && title == "" {
				title = strings.TrimSpace(ct)
			}
			if c, ok := row["cwd"].(string); ok && cwd == "" {
				cwd = c
			}
			if preview == "" {
				preview = userPromptFromRow(row)
			}
		}
	}
	// Prefer the last user prompt (where the session stopped) over the first one.
	if last := lastUserPromptInTail(f, 256*1024); last != "" {
		preview = last
	}
	return title, cwd, truncateInline(preview, 140)
}

// lastUserPromptInTail scans the last tailBytes of a JSONL session file and
// returns the most recent user prompt found there.
func lastUserPromptInTail(f *os.File, tailBytes int64) string {
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	offset := info.Size() - tailBytes
	if offset < 0 {
		offset = 0
	}
	if _, err := f.Seek(offset, 0); err != nil {
		return ""
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	if offset > 0 {
		scanner.Scan() // skip the partial first line
	}
	last := ""
	for scanner.Scan() {
		var row map[string]interface{}
		if json.Unmarshal(scanner.Bytes(), &row) == nil {
			if p := userPromptFromRow(row); p != "" {
				last = p
			}
		}
	}
	return last
}

// userPromptFromRow extracts the text typed by the user from one JSONL row of any
// supported agent, skipping tool results and injected meta/system messages.
// claudeQueuedPrompt returns what the user typed while Claude Code was working:
// an attachment of type queued_command in prompt mode from a human (task
// notifications and messages from other agents are not the user's).
func claudeQueuedPrompt(row map[string]interface{}) string {
	att, _ := row["attachment"].(map[string]interface{})
	if att == nil {
		return ""
	}
	if t, _ := att["type"].(string); t != "queued_command" {
		return ""
	}
	if mode, _ := att["commandMode"].(string); mode != "prompt" {
		return ""
	}
	if origin, _ := att["origin"].(map[string]interface{}); origin != nil {
		if kind, _ := origin["kind"].(string); kind != "human" {
			return ""
		}
	}
	p, _ := att["prompt"].(string)
	return strings.TrimSpace(p)
}

func userPromptFromRow(row map[string]interface{}) string {
	if payload, ok := row["payload"].(map[string]interface{}); ok && row["id"] != nil {
		// Kiro V3 messages use payload.type, not message.role.
		if typ, _ := payload["type"].(string); typ == "user" {
			text, _ := payload["content"].(string)
			return cleanUserPrompt(text)
		}
	}
	if isMeta, _ := row["isMeta"].(bool); isMeta {
		return ""
	}
	// Claude Code's "This session is being continued…" summary after /compact.
	if summary, _ := row["isCompactSummary"].(bool); summary {
		return ""
	}
	typ, _ := row["type"].(string)
	switch typ {
	case "api-request-blob":
		// Claude Code's copy of a request sent to the model, not a turn.
		return ""
	case "attachment":
		return cleanUserPrompt(claudeQueuedPrompt(row))
	}
	if typ == "context.append_message" || typ == "context.append_loop_event" {
		return ""
	}
	if typ == "USER_INPUT" {
		s, _ := row["content"].(string)
		if i := strings.Index(s, "<USER_REQUEST>"); i >= 0 {
			s = s[i+len("<USER_REQUEST>"):]
			if j := strings.Index(s, "</USER_REQUEST>"); j >= 0 {
				s = s[:j]
			}
		}
		return cleanUserPrompt(s)
	}
	msg, _ := row["message"].(map[string]interface{})
	if typ == "agent.message.appended" && msg != nil {
		// Kimi Code history entry: {"message": {...}, "meta": {"origin": ...}}.
		entry := msg
		if msg, _ = entry["message"].(map[string]interface{}); msg == nil {
			return ""
		}
		if kind := kimiOriginKind(entry, msg); kind != "" && kind != "user" {
			return ""
		}
		if parts, ok := msg["content"].([]interface{}); ok {
			var typed []interface{}
			for _, item := range parts {
				if part, _ := item.(map[string]interface{}); part != nil && !kimiInjectedPart(part) {
					typed = append(typed, part)
				}
			}
			msg = map[string]interface{}{"role": msg["role"], "content": typed}
		}
	}
	if msg == nil {
		msg, _ = row["payload"].(map[string]interface{})
	}
	if msg == nil {
		return ""
	}
	role, _ := msg["role"].(string)
	if role == "" {
		// Cursor stores role on the row, not inside message.
		role, _ = row["role"].(string)
	}
	if role != "user" {
		return ""
	}
	switch content := msg["content"].(type) {
	case string:
		return cleanUserPrompt(content)
	case []interface{}:
		for _, part := range content {
			p, _ := part.(map[string]interface{})
			if t, _ := p["type"].(string); t == "text" || t == "input_text" {
				text, _ := p["text"].(string)
				if s := cleanUserPrompt(text); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

// isShellCommandLine reports a shell running a command string (`sh -c ...`,
// `bash -lc ...`), as agents launch tool commands.
func isShellCommandLine(lower string) bool {
	fields := strings.Fields(lower)
	if len(fields) < 2 || !strings.HasPrefix(fields[1], "-") || strings.HasPrefix(fields[1], "--") || !strings.Contains(fields[1], "c") {
		return false
	}
	switch filepath.Base(fields[0]) {
	case "sh", "bash", "zsh", "dash", "fish", "ksh":
		return true
	}
	return false
}

// isKimiCmdline recognizes the Kimi Code CLI in a lowercased, space-joined
// command line: its `kimi` launcher (often run as `node .../bin/kimi`) or the
// package's dist/main.mjs entry point.
func isKimiCmdline(lower string) bool {
	if strings.Contains(lower, "kimi-code/dist/") || strings.Contains(lower, `kimi-code\dist\`) {
		return true
	}
	fields := strings.Fields(lower)
	if len(fields) == 0 {
		return false
	}
	isKimi := func(f string) bool {
		base := filepath.Base(filepath.ToSlash(f))
		return base == "kimi" || base == "kimi.exe"
	}
	if isKimi(fields[0]) {
		return true
	}
	// The launcher is a script, so the process is often `node .../bin/kimi`.
	switch strings.TrimSuffix(filepath.Base(filepath.ToSlash(fields[0])), ".exe") {
	case "node", "bun", "deno":
		return len(fields) > 1 && isKimi(fields[1])
	}
	return false
}

// lastUserPromptInTurns returns the most recent prompt the user typed, skipping
// agent-injected messages and bare baton commands; "" when there is none.
func lastUserPromptInTurns(turns []SessionTurn) string {
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Role != "user" || turns[i].Meta {
			continue
		}
		if txt := cleanUserPrompt(turns[i].Text); txt != "" {
			return truncateInline(txt, 140)
		}
	}
	return ""
}

// sessionLastPrompt is the prompt shown in the saved list: the last one after
// the latest compaction or, if only commands followed it, the last one before.
func sessionLastPrompt(ps *ParsedSession) string {
	if p := lastUserPromptInTurns(ps.PostCompact); p != "" {
		return p
	}
	if n := ps.PreCompactTurns; n > 0 && n <= len(ps.AllTurns) {
		if p := lastUserPromptInTurns(ps.AllTurns[:n]); p != "" {
			return p
		}
	}
	// A re-saved snapshot no longer has the earlier turns; keep its preview.
	return ps.LastPrompt
}

func cleanUserPrompt(s string) string {
	s = strings.TrimSpace(s)
	// Cursor wraps the typed prompt in <user_query> after a <timestamp> block.
	if m := cursorUserQueryPattern.FindStringSubmatch(s); len(m) == 2 {
		s = strings.TrimSpace(m[1])
	}
	if m := agyUserRequestPattern.FindStringSubmatch(s); len(m) == 2 {
		s = strings.TrimSpace(m[1])
	}
	// Text pasted into Claude Code is wrapped in <pasted_content>: show the
	// user's own words and mark the paste; a prompt that is only a paste
	// shows the paste's beginning.
	if strings.Contains(s, "<pasted_content") {
		own := strings.TrimSpace(pastedContentPattern.ReplaceAllString(s, " "))
		if own != "" {
			s = own + " [+ pasted text]"
		} else if m := pastedContentPattern.FindStringSubmatch(s); len(m) == 2 && strings.TrimSpace(m[1]) != "" {
			s = "[pasted] " + strings.TrimSpace(m[1])
		}
	}
	// Agent-injected context: <environment_context>, <command-name>, <system-reminder>,
	// <local-command-caveat>, AGENTS.md instructions, etc.
	if s == "" || strings.HasPrefix(s, "<") || strings.HasPrefix(s, "# AGENTS.md instructions") ||
		strings.HasPrefix(s, "Base directory for this skill:") ||
		(strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") && !strings.Contains(s, "\n")) {
		return ""
	}
	// Neither do bare slash commands (/compact, /context, /exit).
	if slashCommandPattern.MatchString(s) {
		return ""
	}
	// Bare baton commands say nothing about what the session was about.
	low := strings.ToLower(s)
	if low == "baton" || strings.HasPrefix(low, "baton ") || strings.HasPrefix(low, "/baton") {
		return ""
	}
	// One line for the list: blank lines and indentation become single spaces.
	return strings.Join(strings.Fields(s), " ")
}

// sessionIDForPath is the session_id baton gives a raw session ("<agent>-<id>").
func sessionIDForPath(agent, path string) string {
	realPath, explicitSessionID, _ := strings.Cut(path, "::")
	base := strings.TrimSuffix(filepath.Base(realPath), filepath.Ext(realPath))
	if agent == "kimi" {
		base = strings.TrimPrefix(filepath.Base(kimiSessionDir(realPath)), "session_")
	}
	if agent == "kiro" && filepath.Base(realPath) == "messages.jsonl" {
		base = strings.TrimPrefix(filepath.Base(filepath.Dir(realPath)), "sess_")
	}
	if explicitSessionID != "" {
		base = explicitSessionID
	} else if base == "transcript_full" || base == "transcript" {
		parts := strings.Split(filepath.ToSlash(realPath), "/")
		for i, p := range parts {
			if p == "brain" && i+1 < len(parts) {
				base = parts[i+1]
				break
			}
		}
	}
	return fmt.Sprintf("%s-%s", agent, base)
}

func parseSessionFile(agent, path string, modTime time.Time) (*ParsedSession, error) {
	realPath := path
	explicitSessionID := ""
	if parts := strings.SplitN(path, "::", 2); len(parts) == 2 {
		realPath = parts[0]
		explicitSessionID = parts[1]
	}

	ps := &ParsedSession{
		Agent:      agent,
		SessionID:  sessionIDForPath(agent, path),
		SourceFile: realPath,
		ModTime:    modTime,
	}

	if strings.HasSuffix(realPath, ".baton.json") {
		data, err := os.ReadFile(realPath)
		if err != nil {
			return nil, err
		}
		var imported ParsedSession
		if err := json.Unmarshal(data, &imported); err != nil {
			return nil, err
		}
		if err := checkSnapshotFormat(&imported); err != nil {
			return nil, err
		}
		imported.ModTime = modTime
		return &imported, nil
	}

	if strings.HasSuffix(realPath, ".pb") {
		if err := parseProtobufSession(realPath, ps); err != nil {
			return nil, err
		}
		return ps, nil
	}

	if strings.HasSuffix(realPath, ".db") {
		if err := parseOpenCodeSession(realPath, explicitSessionID, ps); err != nil {
			return nil, err
		}
		return ps, nil
	}

	switch agent {
	case "claude":
		err := parseClaudeJSONL(realPath, ps)
		return ps, err
	case "cursor":
		err := parseCursorSession(realPath, ps)
		return ps, err
	case "kimi":
		err := parseKimiSession(realPath, ps)
		return ps, err
	case "kiro":
		err := parseKiroSession(realPath, ps)
		return ps, err
	case "agy":
		err := parseAgyTranscriptJSONL(realPath, ps)
		return ps, err
	case "pi":
		err := parsePiJSONL(realPath, ps)
		return ps, err
	default:
		err := parseCodexOrGenericJSONL(realPath, ps)
		return ps, err
	}
}

type cursorMeta struct {
	Title string
	CWD   string
}

// loadCursorMetaIndex maps a conversation UUID to the title and folder stored in
// ~/.cursor/chats/<workspace>/<uuid>/meta.json. Those fields are not in the jsonl.
func loadCursorMetaIndex(home string) map[string]cursorMeta {
	out := make(map[string]cursorMeta)
	root := filepath.Join(cursorBaseDir(home), "chats")
	workspaces, err := os.ReadDir(root)
	if err != nil {
		return out
	}
	for _, workspace := range workspaces {
		if !workspace.IsDir() {
			continue
		}
		sessions, err := os.ReadDir(filepath.Join(root, workspace.Name()))
		if err != nil {
			continue
		}
		for _, sess := range sessions {
			if !sess.IsDir() {
				continue
			}
			data, err := os.ReadFile(filepath.Join(root, workspace.Name(), sess.Name(), "meta.json"))
			if err != nil {
				continue
			}
			var raw struct {
				Title string `json:"title"`
				CWD   string `json:"cwd"`
			}
			if json.Unmarshal(data, &raw) != nil {
				continue
			}
			out[strings.ToLower(sess.Name())] = cursorMeta{
				Title: strings.TrimSpace(raw.Title),
				CWD:   strings.TrimSpace(raw.CWD),
			}
		}
	}
	return out
}

func cursorMetaFor(path string) cursorMeta {
	home, _ := os.UserHomeDir()
	return loadCursorMetaIndex(home)[strings.ToLower(agentSessionID(path))]
}

// cursorCuratedSummary returns the compaction step's summary, not the verbatim record.
func cursorCuratedSummary(text string) string {
	const start = "## Summary (curated by compaction step)"
	i := strings.Index(text, start)
	if i < 0 {
		return ""
	}
	rest := strings.TrimSpace(text[i+len(start):])
	if j := strings.Index(rest, "\n## Verbatim turns"); j >= 0 {
		rest = rest[:j]
	}
	return strings.TrimSpace(rest)
}

func cursorCompactionRole(label string) string {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "human", "user":
		return "user"
	case "assistant":
		return "assistant"
	case "function", "tool":
		return "tool_result"
	case "system":
		return "system"
	default:
		return strings.ToLower(strings.TrimSpace(label))
	}
}

// parseCursorCompaction loads compaction/segment_*.md beside a Cursor transcript.
// The curated summary becomes the compact checkpoint. Verbatim turns stay in the
// full history. The jsonl file is only the post-compaction tail.
func parseCursorCompaction(jsonlPath string, ps *ParsedSession, addTurn func(SessionTurn)) error {
	dir := filepath.Join(filepath.Dir(jsonlPath), "compaction")
	segments, err := filepath.Glob(filepath.Join(dir, "segment_*.md"))
	if err != nil {
		return err
	}
	sort.Strings(segments)
	for _, seg := range segments {
		data, err := os.ReadFile(seg)
		if err != nil {
			return fmt.Errorf("read Cursor compaction segment %s: %w", seg, err)
		}
		if len(bytes.TrimSpace(data)) == 0 {
			continue
		}
		text := string(data)
		summary := cursorCuratedSummary(text)
		verbatim := text
		if i := strings.Index(text, "## Verbatim turns"); i >= 0 {
			verbatim = text[i:]
		}
		idxs := cursorTurnHeading.FindAllStringSubmatchIndex(verbatim, -1)
		if len(idxs) == 0 {
			addTurn(SessionTurn{Role: "compaction", Text: strings.TrimSpace(text)})
		}
		for i, loc := range idxs {
			role := cursorCompactionRole(verbatim[loc[4]:loc[5]])
			start := loc[1]
			end := len(verbatim)
			if i+1 < len(idxs) {
				end = idxs[i+1][0]
			}
			body := strings.TrimSpace(verbatim[start:end])
			if body == "" {
				continue
			}
			addTurn(SessionTurn{Role: role, Text: body})
		}
		if summary != "" {
			ps.CompactSummary = summary
			ps.PreCompactTurns = len(ps.AllTurns)
			ps.PostCompact = nil
		}
	}
	return nil
}

// parseCursorSession reads a Cursor agent transcript.
// Layout: ~/.cursor/projects/<slug>/agent-transcripts/<uuid>/<uuid>.jsonl
// plus optional compaction/segment_*.md and a title in ~/.cursor/chats/.../meta.json.
func parseCursorSession(path string, ps *ParsedSession) error {
	meta := cursorMetaFor(path)
	if ps.Title == "" {
		ps.Title = meta.Title
	}
	if ps.CWD == "" {
		ps.CWD = meta.CWD
	}

	modSet := make(map[string]bool)
	turnID := 0
	addTurn := func(t SessionTurn) {
		turnID++
		t.TurnID = turnID
		ps.AllTurns = append(ps.AllTurns, t)
		ps.PostCompact = append(ps.PostCompact, t)
	}

	if err := parseCursorCompaction(path, ps, addTurn); err != nil {
		return err
	}

	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for scanner.Scan() {
		var row map[string]interface{}
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			continue
		}
		if typ, _ := row["type"].(string); typ == "turn_ended" {
			continue
		}
		role, _ := row["role"].(string)
		msg, _ := row["message"].(map[string]interface{})
		if msg == nil {
			continue
		}
		contents, ok := msg["content"].([]interface{})
		if !ok {
			if str, ok := msg["content"].(string); ok && strings.TrimSpace(str) != "" {
				addTurn(SessionTurn{Role: role, Text: str})
			}
			continue
		}
		for _, item := range contents {
			block, _ := item.(map[string]interface{})
			bType, _ := block["type"].(string)
			switch bType {
			case "text":
				txt, _ := block["text"].(string)
				if strings.TrimSpace(txt) == "" {
					continue
				}
				turnRole := role
				if turnRole == "" {
					turnRole = "assistant"
				}
				addTurn(SessionTurn{Role: turnRole, Text: txt})
			case "tool_use":
				name, _ := block["name"].(string)
				input, _ := block["input"].(map[string]interface{})
				recordToolSideEffects(name, input, modSet, &ps.Commands)
				argBytes, _ := json.Marshal(input)
				addTurn(SessionTurn{
					Role:      "tool_use",
					ToolName:  name,
					Text:      fmt.Sprintf("Call `%s`: %s", name, truncateInline(string(argBytes), 300)),
					RawOutput: fmt.Sprintf("Call `%s`: %s", name, string(argBytes)),
				})
			case "tool_result":
				raw := extractContentText(block["content"])
				addTurn(SessionTurn{
					Role:      "tool_result",
					Text:      summarizeToolOutput(raw),
					RawOutput: raw,
				})
			}
		}
	}

	ps.ModifiedFiles = sortedKeys(modSet)
	return scanner.Err()
}

func parseClaudeJSONL(path string, ps *ParsedSession) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	modSet := make(map[string]bool)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	turnID := 0

	addTurn := func(t SessionTurn) {
		turnID++
		t.TurnID = turnID
		ps.AllTurns = append(ps.AllTurns, t)
		ps.PostCompact = append(ps.PostCompact, t)
	}

	markCompact := func(summary string) {
		ps.PreCompactTurns = turnID
		ps.CompactSummary = strings.TrimSpace(summary)
		ps.PostCompact = nil
		if len(ps.Commands) > 50 {
			ps.Commands = ps.Commands[len(ps.Commands)-50:]
		}
	}

	lastQueued := ""
	for scanner.Scan() {
		var row map[string]interface{}
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			continue
		}
		typ, _ := row["type"].(string)
		if ct, _ := row["customTitle"].(string); strings.TrimSpace(ct) != "" {
			ps.Title = strings.TrimSpace(ct)
		}
		if c, _ := row["cwd"].(string); c != "" && ps.CWD == "" {
			ps.CWD = c
		}

		if typ == "summary" {
			if sumText, ok := row["summary"].(string); ok && strings.TrimSpace(sumText) != "" {
				markCompact(sumText)
				continue
			}
		}

		if isCompact, ok := row["isCompactSummary"].(bool); ok && isCompact {
			if msg, ok := row["message"].(map[string]interface{}); ok {
				if c, ok := msg["content"].(string); ok && strings.TrimSpace(c) != "" {
					markCompact(c)
					continue
				}
			}
		}

		// A message the user sent while the agent was working is logged only
		// as a queued_command attachment, not as a user row.
		if typ == "attachment" {
			if p := claudeQueuedPrompt(row); p != "" {
				addTurn(SessionTurn{Role: "user", Text: p})
				lastQueued = p
			}
			continue
		}

		msg, _ := row["message"].(map[string]interface{})
		if msg == nil {
			continue
		}

		switch typ {
		case "user":
			isMeta, _ := row["isMeta"].(bool)
			switch content := msg["content"].(type) {
			case string:
				if strings.HasPrefix(strings.TrimSpace(content), "<compact_summary>") {
					markCompact(content)
					continue
				}
				if lastQueued != "" && strings.TrimSpace(content) == lastQueued {
					lastQueued = "" // the queued message was also logged as a turn
					continue
				}
				if strings.TrimSpace(content) != "" {
					addTurn(SessionTurn{Role: "user", Text: content, Meta: isMeta})
				}
			case []interface{}:
				for _, item := range content {
					block, _ := item.(map[string]interface{})
					bType, _ := block["type"].(string)
					switch bType {
					case "text":
						txt, _ := block["text"].(string)
						if strings.TrimSpace(txt) != "" {
							addTurn(SessionTurn{Role: "user", Text: txt, Meta: isMeta})
						}
					case "tool_result":
						raw := extractContentText(block["content"])
						preview := summarizeToolOutput(raw)
						addTurn(SessionTurn{
							Role:      "tool_result",
							Text:      preview,
							RawOutput: raw,
						})
					}
				}
			}

		case "assistant":
			contents, ok := msg["content"].([]interface{})
			if !ok {
				if str, ok := msg["content"].(string); ok && strings.TrimSpace(str) != "" {
					addTurn(SessionTurn{Role: "assistant", Text: str})
				}
				continue
			}
			for _, item := range contents {
				block, _ := item.(map[string]interface{})
				bType, _ := block["type"].(string)
				switch bType {
				case "thinking":
					think, _ := block["thinking"].(string)
					if strings.TrimSpace(think) != "" {
						addTurn(SessionTurn{Role: "assistant_thinking", Text: think})
					}
				case "text":
					txt, _ := block["text"].(string)
					if strings.TrimSpace(txt) != "" {
						addTurn(SessionTurn{Role: "assistant", Text: txt})
					}
				case "tool_use":
					name, _ := block["name"].(string)
					input, _ := block["input"].(map[string]interface{})
					recordToolSideEffects(name, input, modSet, &ps.Commands)
					argBytes, _ := json.Marshal(input)
					addTurn(SessionTurn{
						Role:      "tool_use",
						ToolName:  name,
						Text:      fmt.Sprintf("Call `%s`: %s", name, truncateInline(string(argBytes), 300)),
						RawOutput: fmt.Sprintf("Call `%s`: %s", name, string(argBytes)),
					})
				}
			}
		}
	}

	ps.ModifiedFiles = sortedKeys(modSet)
	return nil
}

// parsePiJSONL implements exact parsing for Pi coding agent's tree-based JSONL
// format (version 3, badlogic/pi-mono/packages/coding-agent/src/core/session-manager.ts).
func parsePiJSONL(path string, ps *ParsedSession) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	type piEntry struct {
		id       string
		parentID string
		typ      string
		raw      map[string]interface{}
	}

	var entries []piEntry
	byID := make(map[string]piEntry)
	var leafID string

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)

	for scanner.Scan() {
		var row map[string]interface{}
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			continue
		}
		typ, _ := row["type"].(string)
		if typ == "session" {
			if c, _ := row["cwd"].(string); c != "" {
				ps.CWD = c
			}
			continue
		}
		if typ == "session_info" {
			if n, _ := row["name"].(string); strings.TrimSpace(n) != "" {
				ps.Title = strings.TrimSpace(n)
			}
		}
		id, _ := row["id"].(string)
		parentID, _ := row["parentId"].(string)
		e := piEntry{id: id, parentID: parentID, typ: typ, raw: row}
		entries = append(entries, e)
		if id != "" {
			byID[id] = e
			leafID = id
		}
	}

	// Reconstruct active tree path from leafId to root if IDs and parentIds are used
	activePath := entries
	if leafID != "" && len(byID) > 0 {
		var reversed []piEntry
		seen := make(map[string]bool)
		currID := leafID
		for currID != "" && !seen[currID] {
			seen[currID] = true
			e, ok := byID[currID]
			if !ok {
				break
			}
			reversed = append(reversed, e)
			currID = e.parentID
		}
		// Only use parentId walk if it linked all the way or if entries explicitly form a tree
		if len(reversed) > 1 || len(entries) == 1 {
			activePath = make([]piEntry, len(reversed))
			for i := range reversed {
				activePath[i] = reversed[len(reversed)-1-i]
			}
		}
	}

	modSet := make(map[string]bool)
	turnID := 0
	entryFirstTurn := make(map[string]int)
	var latestFirstKeptID string

	addTurn := func(entryID string, t SessionTurn) {
		turnID++
		t.TurnID = turnID
		if entryID != "" && entryFirstTurn[entryID] == 0 {
			entryFirstTurn[entryID] = turnID
		}
		ps.AllTurns = append(ps.AllTurns, t)
		ps.PostCompact = append(ps.PostCompact, t)
	}

	for _, e := range activePath {
		row := e.raw
		switch e.typ {
		case "compaction":
			summary, _ := row["summary"].(string)
			firstKept, _ := row["firstKeptEntryId"].(string)
			if details, ok := row["details"].(map[string]interface{}); ok {
				if mFiles, ok := details["modifiedFiles"].([]interface{}); ok {
					for _, mf := range mFiles {
						if s, ok := mf.(string); ok && s != "" {
							modSet[s] = true
						}
					}
				}
			}
			ps.PreCompactTurns = turnID
			ps.CompactSummary = strings.TrimSpace(summary)
			latestFirstKeptID = firstKept
			ps.PostCompact = nil

		case "message":
			msgObj, _ := row["message"].(map[string]interface{})
			if msgObj == nil {
				continue
			}
			mRole, _ := msgObj["role"].(string)
			switch mRole {
			case "user":
				txt := extractContentText(msgObj["content"])
				if strings.TrimSpace(txt) != "" {
					addTurn(e.id, SessionTurn{Role: "user", Text: txt})
				}
			case "assistant":
				if blocks, ok := msgObj["content"].([]interface{}); ok {
					for _, item := range blocks {
						b, _ := item.(map[string]interface{})
						bType, _ := b["type"].(string)
						switch bType {
						case "thinking":
							th, _ := b["thinking"].(string)
							if strings.TrimSpace(th) != "" {
								addTurn(e.id, SessionTurn{Role: "assistant_thinking", Text: th})
							}
						case "text":
							tx, _ := b["text"].(string)
							if strings.TrimSpace(tx) != "" {
								addTurn(e.id, SessionTurn{Role: "assistant", Text: tx})
							}
						case "toolCall", "tool_use":
							name, _ := b["name"].(string)
							args, _ := b["arguments"].(map[string]interface{})
							if args == nil {
								args, _ = b["input"].(map[string]interface{})
							}
							recordToolSideEffects(name, args, modSet, &ps.Commands)
							rawArgs, _ := json.Marshal(args)
							addTurn(e.id, SessionTurn{
								Role:      "tool_use",
								ToolName:  name,
								Text:      fmt.Sprintf("Call `%s`: %s", name, truncateInline(string(rawArgs), 300)),
								RawOutput: fmt.Sprintf("Call `%s`: %s", name, string(rawArgs)),
							})
						}
					}
				} else if txt := extractContentText(msgObj["content"]); strings.TrimSpace(txt) != "" {
					addTurn(e.id, SessionTurn{Role: "assistant", Text: txt})
				}
			case "toolResult", "tool":
				raw := extractContentText(msgObj["content"])
				toolName, _ := msgObj["toolName"].(string)
				if strings.TrimSpace(raw) != "" {
					addTurn(e.id, SessionTurn{
						Role:      "tool_result",
						ToolName:  toolName,
						Text:      summarizeToolOutput(raw),
						RawOutput: raw,
					})
				}
			case "bashExecution":
				cmd, _ := msgObj["command"].(string)
				out, _ := msgObj["output"].(string)
				if strings.TrimSpace(cmd) != "" {
					ps.Commands = append(ps.Commands, strings.TrimSpace(cmd))
					addTurn(e.id, SessionTurn{
						Role:      "tool_result",
						ToolName:  "bash",
						Text:      fmt.Sprintf("$ %s\n%s", cmd, summarizeToolOutput(out)),
						RawOutput: out,
					})
				}
			}
		}
	}

	// If Pi's compaction entry specified a firstKeptEntryId that precedes the compaction entry,
	// include kept turns starting from that entry in PostCompact.
	if latestFirstKeptID != "" {
		if firstTurnIdx := entryFirstTurn[latestFirstKeptID]; firstTurnIdx > 0 && firstTurnIdx-1 < len(ps.AllTurns) {
			ps.PreCompactTurns = firstTurnIdx - 1
			ps.PostCompact = append([]SessionTurn(nil), ps.AllTurns[firstTurnIdx-1:]...)
		}
	}

	ps.ModifiedFiles = sortedKeys(modSet)
	return nil
}

func parseAgyTranscriptJSONL(path string, ps *ParsedSession) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	modSet := make(map[string]bool)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	turnID := 0

	addTurn := func(t SessionTurn) {
		turnID++
		t.TurnID = turnID
		ps.AllTurns = append(ps.AllTurns, t)
		ps.PostCompact = append(ps.PostCompact, t)
	}

	for scanner.Scan() {
		var row map[string]interface{}
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			continue
		}
		stepType, _ := row["type"].(string)
		content, _ := row["content"].(string)
		thinking, _ := row["thinking"].(string)

		if stepType == "CHECKPOINT" || stepType == "COMPACTION" {
			ps.PreCompactTurns = turnID
			ps.CompactSummary = content
			ps.PostCompact = nil
			continue
		}

		switch stepType {
		case "USER_INPUT":
			if strings.TrimSpace(content) != "" {
				addTurn(SessionTurn{Role: "user", Text: content})
			}
		case "PLANNER_RESPONSE":
			if strings.TrimSpace(thinking) != "" {
				addTurn(SessionTurn{Role: "assistant_thinking", Text: thinking})
			}
			if strings.TrimSpace(content) != "" {
				addTurn(SessionTurn{Role: "assistant", Text: content})
			}
			if tcs, ok := row["tool_calls"].([]interface{}); ok {
				for _, tc := range tcs {
					tcMap, _ := tc.(map[string]interface{})
					name, _ := tcMap["name"].(string)
					args, _ := tcMap["args"].(map[string]interface{})
					if args == nil {
						args, _ = tcMap["arguments"].(map[string]interface{})
					}
					recordToolSideEffects(name, args, modSet, &ps.Commands)
					rawArgs, _ := json.Marshal(args)
					addTurn(SessionTurn{
						Role:      "tool_use",
						ToolName:  name,
						Text:      fmt.Sprintf("Call `%s`: %s", name, truncateInline(string(rawArgs), 300)),
						RawOutput: fmt.Sprintf("Call `%s`: %s", name, string(rawArgs)),
					})
				}
			}
		default:
			if strings.TrimSpace(content) != "" && (stepType == "GENERIC" || strings.Contains(stepType, "TOOL") || strings.Contains(stepType, "OBSERVATION")) {
				addTurn(SessionTurn{
					Role:      "tool_result",
					Text:      summarizeToolOutput(content),
					RawOutput: content,
				})
			}
		}
	}

	ps.ModifiedFiles = sortedKeys(modSet)
	return nil
}

// codexCompactionSummary is the summary of a Codex `compacted` row. Codex
// compacting locally writes it to `message`; compacting on OpenAI's servers (the
// usual case) leaves `message` empty and keeps the summary only as an encrypted
// `compaction` item in `replacement_history`, which no one but OpenAI's model can
// read. Then the summary is made of what Codex kept readable: the user's
// messages in `replacement_history`, plus the conversation just before the
// compaction (from before, the window that ends here).
func codexCompactionSummary(payload map[string]interface{}, before []SessionTurn) string {
	if msg := strings.TrimSpace(extractContentText(payload["message"])); msg != "" {
		return msg
	}
	var sb strings.Builder
	sb.WriteString("[Codex compacted the conversation on OpenAI's servers: its summary is encrypted and cannot be read. Below are the user's messages Codex kept and the conversation just before the compaction.]\n")
	n := 0
	items, _ := payload["replacement_history"].([]interface{})
	for _, it := range items {
		m, _ := it.(map[string]interface{})
		if m == nil || m["type"] != "message" || m["role"] != "user" {
			continue
		}
		text := strings.TrimSpace(extractContentText(m["content"]))
		if cleanUserPrompt(text) == "" {
			continue // instructions and environment notes Codex injects
		}
		if n == 0 {
			sb.WriteString("\n## User messages kept by Codex\n")
		}
		n++
		sb.WriteString(fmt.Sprintf("\n%d. %s\n", n, text))
	}
	sb.WriteString(compactionTail(before, codexTailBudget))
	return sb.String()
}

// codexTailBudget bounds the conversation before an unreadable compaction that
// stands in for its summary: about 12k tokens.
const codexTailBudget = 50 << 10

// compactionTail renders the last turns before a compaction, newest first
// until budget bytes are used, then prints them in order. The user's and the
// assistant's words go in full; a tool call takes one line, a tool output its
// first line (the full output is one `baton hist` away). The last assistant
// reply is always kept, shortened if it alone exceeds the budget.
func compactionTail(before []SessionTurn, budget int) string {
	var parts []string
	used := 0
	keptReply := false
	first := 0
	for i := len(before) - 1; i >= 0; i-- {
		t := before[i]
		var part string
		switch t.Role {
		case "user", "assistant":
			text := strings.TrimSpace(t.Text)
			if text == "" || (t.Role == "user" && cleanUserPrompt(text) == "") {
				continue
			}
			if t.Role == "assistant" && !keptReply && len(text) > budget-used {
				text = shortenMiddle(text, budget-used-200, t.TurnID)
			}
			part = fmt.Sprintf("\n### [Turn #%d] %s\n%s\n", t.TurnID, t.Role, text)
		case "tool_use":
			part = fmt.Sprintf("- [Turn #%d] %s\n", t.TurnID, truncateInline(t.Text, 200))
		case "tool_result":
			out := t.RawOutput
			if out == "" {
				out = t.Text
			}
			line := firstOutputLine(out)
			part = fmt.Sprintf("- [Turn #%d] output: %s\n", t.TurnID, truncateInline(line, 160))
		default:
			continue
		}
		if used+len(part) > budget && keptReply {
			break
		}
		if t.Role == "assistant" {
			keptReply = true
		}
		parts = append(parts, part)
		used += len(part)
		first = t.TurnID
	}
	if len(parts) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("\n## The conversation before the compaction (from turn #%d; tool output shortened, full turns via `baton hist`)\n", first))
	for i := len(parts) - 1; i >= 0; i-- {
		sb.WriteString(parts[i])
	}
	return sb.String()
}

// outputBoilerplate matches the lines agents wrap tool output in: Codex's
// "Script completed" / "Wall time" / "Output:" header and similar.
var outputBoilerplate = regexp.MustCompile(`^(Script (completed|running|failed|timed out).*|Wall time .*|Output:|Exit code: 0|Process exited with code 0|Chunk ID: .*|Original token count: .*|Total output lines: .*|-{3,}|\.\.\. \[collapsed .*)$`)

// firstOutputLine is the first line of a tool output that says something,
// marked with " …" if more follows.
func firstOutputLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || outputBoilerplate.MatchString(l) {
			continue
		}
		// Codex's exec_command answers with JSON whose "output" holds the text.
		if strings.HasPrefix(l, "{") {
			var wrapped struct {
				Output *string `json:"output"`
			}
			if json.Unmarshal([]byte(l), &wrapped) == nil && wrapped.Output != nil {
				return firstOutputLine(*wrapped.Output)
			}
		}
		if i < len(lines)-1 {
			l += " …"
		}
		return l
	}
	return "(no output)"
}

// shortenMiddle keeps the beginning and the end of text within max bytes.
func shortenMiddle(text string, max, turnID int) string {
	if max < 400 {
		max = 400
	}
	if len(text) <= max {
		return text
	}
	head, tail := max*2/3, max/3
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	start := len(text) - tail
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return text[:head] + fmt.Sprintf("\n... [shortened %d bytes; the whole turn: baton hist <session_id> %d] ...\n", start-head, turnID) + text[start:]
}

func parseCodexOrGenericJSONL(path string, ps *ParsedSession) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	modSet := make(map[string]bool)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	turnID := 0

	addTurn := func(t SessionTurn) {
		turnID++
		t.TurnID = turnID
		ps.AllTurns = append(ps.AllTurns, t)
		ps.PostCompact = append(ps.PostCompact, t)
	}

	for scanner.Scan() {
		var row map[string]interface{}
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			continue
		}

		typ, _ := row["type"].(string)
		role, _ := row["role"].(string)
		content := extractContentText(row["content"])

		if typ == "session_meta" {
			if p, ok := row["payload"].(map[string]interface{}); ok {
				if c, _ := p["cwd"].(string); c != "" && ps.CWD == "" {
					ps.CWD = c
				}
			}
		}

		if typ == "compacted" {
			p, _ := row["payload"].(map[string]interface{})
			ps.CompactSummary = codexCompactionSummary(p, ps.PostCompact)
			ps.SummaryEncrypted = strings.TrimSpace(extractContentText(p["message"])) == ""
			ps.PreCompactTurns = turnID
			ps.PostCompact = nil
			continue
		}
		if typ == "compaction" || typ == "context_compacted" || (role != "tool" && (strings.HasPrefix(strings.TrimSpace(content), "[Context Compacted]") || strings.HasPrefix(strings.TrimSpace(content), "<context_summary>"))) {
			summary := content
			if summary == "" {
				summary = extractContentText(row["summary"])
			}
			ps.PreCompactTurns = turnID
			ps.CompactSummary = summary
			ps.SummaryEncrypted = false
			ps.PostCompact = nil
			continue
		}

		if payload, ok := row["payload"].(map[string]interface{}); ok {
			pType, _ := payload["type"].(string)
			pRole, _ := payload["role"].(string)
			pContent := extractContentText(payload["content"])
			if pType == "message" && pContent != "" {
				if pRole == "developer" || pRole == "system" {
					continue
				}
				trimmed := strings.TrimSpace(pContent)
				if pRole == "user" && (strings.HasPrefix(trimmed, "<environment_context>") || strings.HasPrefix(trimmed, "<permissions instructions>") || strings.HasPrefix(trimmed, "<collaboration_mode>")) {
					continue
				}
				if pRole == "" {
					pRole = "assistant"
				}
				addTurn(SessionTurn{Role: pRole, Text: pContent})
				continue
			}
			if pType == "function_call" || pType == "local_shell_call" || pType == "custom_tool_call" {
				name, _ := payload["name"].(string)
				if name == "" {
					name = pType
				}
				argsStr, _ := payload["arguments"].(string)
				if argsStr == "" {
					argsStr, _ = payload["input"].(string)
				}
				var argsMap map[string]interface{}
				_ = json.Unmarshal([]byte(argsStr), &argsMap)
				recordToolSideEffects(name, argsMap, modSet, &ps.Commands)
				addTurn(SessionTurn{
					Role:      "tool_use",
					ToolName:  name,
					Text:      fmt.Sprintf("Call `%s`: %s", name, truncateInline(argsStr, 300)),
					RawOutput: fmt.Sprintf("Call `%s`: %s", name, argsStr),
				})
				continue
			}
			if pType == "function_call_output" || pType == "custom_tool_call_output" {
				raw := extractContentText(payload["output"])
				if strings.TrimSpace(raw) != "" {
					addTurn(SessionTurn{
						Role:      "tool_result",
						Text:      summarizeToolOutput(raw),
						RawOutput: raw,
					})
				}
				continue
			}
		}

		if role != "" && strings.TrimSpace(content) != "" {
			if role == "tool" {
				addTurn(SessionTurn{
					Role:      "tool_result",
					Text:      summarizeToolOutput(content),
					RawOutput: content,
				})
			} else {
				addTurn(SessionTurn{Role: role, Text: content})
			}
			continue
		}

		if msgObj, ok := row["message"].(map[string]interface{}); ok {
			mRole, _ := msgObj["role"].(string)
			mContent := extractContentText(msgObj["content"])
			if mRole != "" && strings.TrimSpace(mContent) != "" {
				addTurn(SessionTurn{Role: mRole, Text: mContent})
			}
		}
	}

	ps.ModifiedFiles = sortedKeys(modSet)
	return nil
}

// parseOpenCodeSession reads one OpenCode session from the 2.x schema: session_message
// rows ordered by seq, typed user / assistant / compaction (plus internal system and
// idle rows). Assistant content holds text, reasoning, and tool calls; a completed
// compaction row (manual /compact or automatic) carries the summary.
func parseOpenCodeSession(dbPath, sessionID string, ps *ParsedSession) error {
	if sessionID == "" {
		return fmt.Errorf("OpenCode session ID is missing in %s", dbPath)
	}
	if !opencodeHasV2(dbPath) {
		return parseOpenCodeV1Session(dbPath, sessionID, ps) // Deprecated: remove after 2027-04-01
	}
	var meta []struct {
		Title string `json:"title"`
		CWD   string `json:"directory"`
	}
	if err := opencodeSQL(dbPath, "SELECT COALESCE(title, '') AS title, directory FROM session_v2 WHERE id = "+sqlQuote(sessionID)+";", &meta); err != nil {
		return fmt.Errorf("failed to read OpenCode database %s (is sqlite3 installed?): %w", dbPath, err)
	}
	if len(meta) == 0 {
		return fmt.Errorf("OpenCode session %s not found in %s", sessionID, dbPath)
	}
	ps.Title = meta[0].Title
	ps.CWD = meta[0].CWD

	var rows []struct {
		Type string `json:"type"`
		Data string `json:"data"`
	}
	if err := opencodeSQL(dbPath, "SELECT type, data FROM session_message WHERE session_id = "+sqlQuote(sessionID)+" ORDER BY seq;", &rows); err != nil {
		return err
	}

	modSet := make(map[string]bool)
	turnID := 0
	addTurn := func(t SessionTurn) {
		turnID++
		t.TurnID = turnID
		ps.AllTurns = append(ps.AllTurns, t)
		ps.PostCompact = append(ps.PostCompact, t)
	}
	for _, r := range rows {
		var msg struct {
			Text    string `json:"text"`
			Status  string `json:"status"`
			Summary string `json:"summary"`
			Content []struct {
				Type  string `json:"type"`
				Text  string `json:"text"`
				Name  string `json:"name"`
				State struct {
					Status  string                 `json:"status"`
					Input   map[string]interface{} `json:"input"`
					Error   string                 `json:"error"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"state"`
			} `json:"content"`
		}
		if json.Unmarshal([]byte(r.Data), &msg) != nil {
			continue
		}
		switch r.Type {
		case "user":
			if strings.TrimSpace(msg.Text) != "" {
				addTurn(SessionTurn{Role: "user", Text: msg.Text})
			}
		case "compaction":
			if msg.Status == "completed" && strings.TrimSpace(msg.Summary) != "" {
				ps.PreCompactTurns = turnID
				ps.CompactSummary = strings.TrimSpace(msg.Summary)
				ps.PostCompact = nil
			}
		case "assistant":
			for _, c := range msg.Content {
				switch c.Type {
				case "text":
					if strings.TrimSpace(c.Text) != "" {
						addTurn(SessionTurn{Role: "assistant", Text: c.Text})
					}
				case "reasoning":
					if strings.TrimSpace(c.Text) != "" {
						addTurn(SessionTurn{Role: "assistant_thinking", Text: c.Text})
					}
				case "tool":
					args, _ := json.Marshal(c.State.Input)
					recordToolSideEffects(c.Name, c.State.Input, modSet, &ps.Commands)
					addTurn(SessionTurn{
						Role:      "tool_use",
						ToolName:  c.Name,
						Text:      fmt.Sprintf("Call `%s`: %s", c.Name, truncateInline(string(args), 300)),
						RawOutput: fmt.Sprintf("Call `%s`: %s", c.Name, args),
					})
					var out []string
					for _, oc := range c.State.Content {
						out = append(out, oc.Text)
					}
					output := strings.Join(out, "\n")
					if c.State.Status == "error" && c.State.Error != "" {
						output = "Error: " + c.State.Error
					}
					if strings.TrimSpace(output) != "" {
						addTurn(SessionTurn{
							Role:      "tool_result",
							ToolName:  c.Name,
							Text:      summarizeToolOutput(output),
							RawOutput: output,
						})
					}
				}
			}
		}
	}
	ps.ModifiedFiles = sortedKeys(modSet)
	return nil
}

// Deprecated: parseOpenCodeV1Session reads the OpenCode 1.x schema and is used only
// when session_v2 is absent. Remove after 2027-04-01.
//
// In 1.x, messages hold the role and parts hold text, reasoning, and tool calls.
// Compaction is a user message with a "compaction" part followed by an assistant
// message with "summary": true whose text is the summary.
func parseOpenCodeV1Session(dbPath, sessionID string, ps *ParsedSession) error {
	var meta []struct {
		Title string `json:"title"`
		CWD   string `json:"directory"`
	}
	if err := opencodeSQL(dbPath, "SELECT title, directory FROM session WHERE id = "+sqlQuote(sessionID)+";", &meta); err != nil {
		return fmt.Errorf("failed to read OpenCode database %s (is sqlite3 installed?): %w", dbPath, err)
	}
	if len(meta) == 0 {
		return fmt.Errorf("OpenCode session %s not found in %s", sessionID, dbPath)
	}
	ps.Title = meta[0].Title
	ps.CWD = meta[0].CWD

	var rows []struct {
		Message string `json:"mdata"`
		Part    string `json:"pdata"`
	}
	err := opencodeSQL(dbPath, `SELECT m.data AS mdata, COALESCE(p.data, '') AS pdata
	        FROM message m LEFT JOIN part p ON p.message_id = m.id
	        WHERE m.session_id = `+sqlQuote(sessionID)+`
	        ORDER BY m.time_created, m.id, p.time_created, p.id;`, &rows)
	if err != nil {
		return err
	}

	modSet := make(map[string]bool)
	turnID := 0
	addTurn := func(t SessionTurn) {
		turnID++
		t.TurnID = turnID
		ps.AllTurns = append(ps.AllTurns, t)
		ps.PostCompact = append(ps.PostCompact, t)
	}
	for _, r := range rows {
		// "summary" is true on the compaction summary message but an object
		// ({"diffs":[...]}) on user messages, so it is checked as raw JSON.
		var msg struct {
			Role    string          `json:"role"`
			Summary json.RawMessage `json:"summary"`
		}
		var part struct {
			Type      string   `json:"type"`
			Text      string   `json:"text"`
			Synthetic bool     `json:"synthetic"`
			Tool      string   `json:"tool"`
			Files     []string `json:"files"`
			State     struct {
				Status string                 `json:"status"`
				Input  map[string]interface{} `json:"input"`
				Output string                 `json:"output"`
				Error  string                 `json:"error"`
			} `json:"state"`
		}
		if json.Unmarshal([]byte(r.Message), &msg) != nil || json.Unmarshal([]byte(r.Part), &part) != nil {
			continue
		}
		if string(msg.Summary) == "true" {
			if part.Type == "text" && strings.TrimSpace(part.Text) != "" {
				ps.PreCompactTurns = turnID
				ps.CompactSummary = strings.TrimSpace(part.Text)
				ps.PostCompact = nil
			}
			continue
		}
		switch part.Type {
		case "text":
			if strings.TrimSpace(part.Text) != "" && !part.Synthetic {
				addTurn(SessionTurn{Role: msg.Role, Text: part.Text})
			}
		case "reasoning":
			if strings.TrimSpace(part.Text) != "" {
				addTurn(SessionTurn{Role: "assistant_thinking", Text: part.Text})
			}
		case "tool":
			args, _ := json.Marshal(part.State.Input)
			recordToolSideEffects(part.Tool, part.State.Input, modSet, &ps.Commands)
			addTurn(SessionTurn{
				Role:      "tool_use",
				ToolName:  part.Tool,
				Text:      fmt.Sprintf("Call `%s`: %s", part.Tool, truncateInline(string(args), 300)),
				RawOutput: fmt.Sprintf("Call `%s`: %s", part.Tool, args),
			})
			output := part.State.Output
			if part.State.Status == "error" && part.State.Error != "" {
				output = "Error: " + part.State.Error
			}
			if strings.TrimSpace(output) != "" {
				addTurn(SessionTurn{
					Role:      "tool_result",
					ToolName:  part.Tool,
					Text:      summarizeToolOutput(output),
					RawOutput: output,
				})
			}
		case "patch":
			for _, f := range part.Files {
				modSet[f] = true
			}
		}
	}
	ps.ModifiedFiles = sortedKeys(modSet)
	return nil
}

func parseProtobufSession(path string, ps *ParsedSession) error {
	buf, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	chunks := extractUTF8StringsFromPB(buf)
	turnID := 0
	for _, s := range chunks {
		if strings.Contains(s, "## Summary") || strings.Contains(s, "### Current State") || strings.Contains(s, "<compact_summary>") {
			ps.PreCompactTurns = turnID
			ps.CompactSummary = s
			ps.PostCompact = nil
			continue
		}
		turnID++
		t := SessionTurn{
			TurnID: turnID,
			Role:   "extracted",
			Text:   s,
		}
		ps.AllTurns = append(ps.AllTurns, t)
		ps.PostCompact = append(ps.PostCompact, t)
	}
	return nil
}

func extractUTF8StringsFromPB(buf []byte) []string {
	var texts []string
	idx := 0
	for idx < len(buf) {
		tag, n := binary.Uvarint(buf[idx:])
		if n <= 0 {
			break
		}
		idx += n

		wireType := tag & 0x7
		switch wireType {
		case 0:
			_, vn := binary.Uvarint(buf[idx:])
			if vn <= 0 {
				return texts
			}
			idx += vn
		case 2:
			length, ln := binary.Uvarint(buf[idx:])
			if ln <= 0 || idx+ln+int(length) > len(buf) || int(length) < 0 {
				return texts
			}
			idx += ln
			chunk := buf[idx : idx+int(length)]
			idx += int(length)

			if utf8.Valid(chunk) && len(chunk) > 15 && bytes.ContainsAny(chunk, " \n\t") {
				str := strings.TrimSpace(string(chunk))
				if !strings.HasPrefix(str, "{\"type\":") && !strings.Contains(str, "base64,") {
					texts = append(texts, str)
				}
			}
		case 1:
			idx += 8
		case 5:
			idx += 4
		default:
			return texts
		}
	}
	return texts
}

func recordToolSideEffects(name string, input map[string]interface{}, modSet map[string]bool, commands *[]string) {
	if input == nil {
		return
	}
	lower := strings.ToLower(name)
	if lower == "bash" || lower == "execute_bash" || lower == "run_command" || lower == "execute_command" || lower == "shell" || lower == "local_shell_call" || lower == "terminal" {
		for _, k := range []string{"command", "CommandLine", "cmd"} {
			if cmd, ok := input[k].(string); ok && strings.TrimSpace(cmd) != "" {
				*commands = append(*commands, strings.TrimSpace(cmd))
			}
		}
	}
	for _, k := range []string{"file_path", "filePath", "path", "Path", "target_file", "TargetFile"} {
		if p, ok := input[k].(string); ok && strings.TrimSpace(p) != "" {
			if strings.Contains(lower, "edit") || strings.Contains(lower, "write") || strings.Contains(lower, "replace") || strings.Contains(lower, "create") || strings.Contains(lower, "patch") || strings.Contains(lower, "delete") {
				modSet[p] = true
			}
		}
	}
}

func extractContentText(v interface{}) string {
	switch val := v.(type) {
	case string:
		return val
	case []interface{}:
		var parts []string
		for _, item := range val {
			if m, ok := item.(map[string]interface{}); ok {
				if t, ok := m["text"].(string); ok && t != "" {
					parts = append(parts, t)
				} else if c, ok := m["content"].(string); ok && c != "" {
					parts = append(parts, c)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func summarizeToolOutput(raw string) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(raw) <= 600 && len(lines) <= 12 {
		return raw
	}
	headCount := 5
	if len(lines) < headCount {
		headCount = len(lines)
	}
	tailCount := 5
	if len(lines)-headCount < tailCount {
		tailCount = len(lines) - headCount
	}
	var sb strings.Builder
	sb.WriteString(strings.Join(lines[:headCount], "\n"))
	sb.WriteString(fmt.Sprintf("\n... [collapsed %d bytes / %d lines; full output: baton hist <session_id> <turn>] ...\n", len(raw), len(lines)))
	if tailCount > 0 {
		sb.WriteString(strings.Join(lines[len(lines)-tailCount:], "\n"))
	}
	return sb.String()
}

func truncateInline(s string, max int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func writeHandoffDirectory(ps *ParsedSession, globalRules map[string]string) (string, error) {
	name := filepath.Base(ps.SessionID)
	if name == "." || name == ".." || name == string(filepath.Separator) {
		return "", fmt.Errorf("session ID is missing")
	}
	handoffDir := filepath.Join(handoffBaseDir(), name)
	// Start clean: part files of an earlier, larger load must not linger.
	_ = os.RemoveAll(handoffDir)
	if err := os.MkdirAll(handoffDir, 0700); err != nil {
		return "", err
	}

	if len(globalRules) > 0 {
		rulesDir := filepath.Join(handoffDir, "global_rules")
		_ = os.MkdirAll(rulesDir, 0700)
		for name, content := range globalRules {
			_ = os.WriteFile(filepath.Join(rulesDir, filepath.Base(name)), []byte(content), 0600)
		}
	}

	_ = formatHandoffSummary(ps, handoffDir, globalRules)
	return handoffDir, nil
}

func formatHandoffSummary(ps *ParsedSession, handoffDir string, globalRules map[string]string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# BATON SESSION HANDOFF: source [%s]\n\n", strings.ToUpper(ps.Agent)))
	sb.WriteString(fmt.Sprintf("- **Session ID**: `%s`\n", ps.SessionID))
	if ps.Title != "" {
		sb.WriteString(fmt.Sprintf("- **Session Name**: **%s**\n", ps.Title))
	}
	if ps.CWD != "" {
		sb.WriteString(fmt.Sprintf("- **Working Directory**: `%s`\n", ps.CWD))
	}
	sb.WriteString(fmt.Sprintf("- **Source log**: `%s`\n", ps.SourceFile))
	activeContextPath := filepath.Join(handoffDir, "active_context.md")
	sb.WriteString(fmt.Sprintf("- **Active context file**: `%s`\n", activeContextPath))
	sb.WriteString(fmt.Sprintf("- **Earlier turns and full tool outputs**: `baton hist %s` lists the user's prompts by turn number; `baton hist %s <N>` prints turn N in full\n\n", ps.SessionID, ps.SessionID))

	if ps.CompactSummary != "" {
		sb.WriteString(fmt.Sprintf("## Latest Compaction Checkpoint (after %d turns):\n%s\n\n", ps.PreCompactTurns, ps.CompactSummary))
	}

	sb.WriteString("## Post-Compaction Dialogue (Active Context Turns):\n\n")
	turns := ps.PostCompact
	for _, t := range turns {
		sb.WriteString(fmt.Sprintf("### [Turn #%d] %s", t.TurnID, t.Role))
		if t.ToolName != "" {
			sb.WriteString(fmt.Sprintf(" (`%s`)", t.ToolName))
		}
		body := t.Text
		if t.RawOutput != "" {
			body = t.RawOutput
		}
		sb.WriteString("\n" + body + "\n\n")
	}

	if vcsStatus := detectVCSStatus(); vcsStatus != "" {
		sb.WriteString("## Current Workspace Status:\n```\n")
		sb.WriteString(vcsStatus)
		sb.WriteString("```\n\n")
	}

	if len(ps.ModifiedFiles) > 0 {
		sb.WriteString("## Files Modified During Session:\n")
		for _, f := range ps.ModifiedFiles {
			sb.WriteString(fmt.Sprintf("- `%s`\n", f))
		}
		sb.WriteString("\n")
	}

	if len(ps.Commands) > 0 {
		sb.WriteString("## Executed Commands:\n```bash\n")
		start := 0
		if len(ps.Commands) > 25 {
			start = len(ps.Commands) - 25
		}
		for _, c := range ps.Commands[start:] {
			sb.WriteString(c + "\n")
		}
		sb.WriteString("```\n\n")
	}

	if len(globalRules) > 0 {
		sb.WriteString("## Imported Global Rules from Source Machine:\n")
		for name := range globalRules {
			sb.WriteString(fmt.Sprintf("- `%s`\n", filepath.Join(handoffDir, "global_rules", filepath.Base(name))))
		}
		sb.WriteString("\n")
	}

	fullActive := sb.String()
	_ = os.WriteFile(activeContextPath, []byte(fullActive), 0600)

	const maxStdoutBytes = 7000
	if len(fullActive) <= maxStdoutBytes {
		return fullActive + fmt.Sprintf("---\nHandoff Status: COMPLETE (%d/%d post-compaction turns loaded)\n", len(turns), len(turns))
	}

	lines := strings.Split(fullActive, "\n")
	totalLines := len(lines)
	var out strings.Builder
	shownLines := 0
	for i, line := range lines {
		if out.Len()+len(line)+1 > maxStdoutBytes && shownLines > 0 {
			break
		}
		out.WriteString(line)
		out.WriteByte('\n')
		shownLines = i + 1
	}

	// Split remaining lines into self-contained part files (<= 550 lines and <= 28,000 bytes each)
	// so every agent (including Codex CLI's ~10k-token per-command buffer and AGY's 45KB read_file)
	// can read each part file in full via a separate tool call without any truncation.
	const maxPartLines = 550
	const maxPartBytes = 28000
	var partFiles []string
	remLines := lines[shownLines:]
	partIdx := 1
	for len(remLines) > 0 {
		var partBuf strings.Builder
		taken := 0
		for i, line := range remLines {
			if taken > 0 && (taken >= maxPartLines || partBuf.Len()+len(line)+1 > maxPartBytes) {
				break
			}
			partBuf.WriteString(line)
			partBuf.WriteByte('\n')
			taken = i + 1
		}
		partPath := filepath.Join(handoffDir, fmt.Sprintf("active_context_part%d.md", partIdx))
		_ = os.WriteFile(partPath, []byte(partBuf.String()), 0600)
		partFiles = append(partFiles, partPath)
		remLines = remLines[taken:]
		partIdx++
	}

	out.WriteString(fmt.Sprintf("---\nHandoff Status: PARTIAL (lines 1-%d of %d shown above; %d remaining part files)\nRemaining Active Context Files:\n",
		shownLines, totalLines, len(partFiles)))
	for _, pf := range partFiles {
		out.WriteString(fmt.Sprintf("- %s\n", pf))
	}
	return out.String()
}

func detectVCSStatus() string {
	if _, err := os.Stat(".git"); err == nil {
		if out, err := exec.Command("git", "status", "--short").Output(); err == nil && len(out) > 0 {
			return string(out)
		}
	}
	if _, err := os.Stat(".fslckout"); err == nil {
		if out, err := exec.Command("fossil", "changes").Output(); err == nil && len(out) > 0 {
			return string(out)
		}
	}
	if _, err := os.Stat(".svn"); err == nil {
		if out, err := exec.Command("svn", "status").Output(); err == nil && len(out) > 0 {
			return string(out)
		}
	}
	return ""
}
