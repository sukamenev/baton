package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain keeps tests from renaming the real agent session that runs them.
// Fixtures use folders like /tmp, so the folder check is off unless a test
// turns it on.
func TestMain(m *testing.M) {
	os.Setenv("BATON_NO_ATTACH", "1")
	allowOtherFolder = true
	os.Exit(m.Run())
}

func chdirTemp(t *testing.T, dir string) {
	t.Helper()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
}

func TestLoadRefusesAnotherFolder(t *testing.T) {
	tmp := isolateAgents(t)
	allowOtherFolder = false
	t.Cleanup(func() { allowOtherFolder = true })
	proj := filepath.Join(tmp, "my proj")
	other := filepath.Join(tmp, "other")
	link := filepath.Join(tmp, "link")
	for _, d := range []string{proj, other} {
		_ = os.MkdirAll(d, 0755)
	}
	if err := os.Symlink(proj, link); err != nil {
		t.Fatal(err)
	}
	ps := &ParsedSession{Agent: "claude", SessionID: "claude-p", CWD: proj, PostCompact: []SessionTurn{{Role: "user", Text: "Fix it"}}}
	if _, _, err := saveSessionToBatonStore(ps, "proj"); err != nil {
		t.Fatal(err)
	}

	chdirTemp(t, other)
	_, err := loadSessionContext("", "proj")
	if err == nil || !strings.Contains(err.Error(), "cd '"+proj+"' && ") || !strings.Contains(err.Error(), "baton load proj --force") {
		t.Fatalf("expected a refusal with cd and --force, got %v", err)
	}
	if report, err := resumeSession([]string{"proj"}); err != nil ||
		!strings.Contains(report, "`baton load proj`") || strings.Contains(report, "BATON SESSION HANDOFF") {
		t.Fatalf("resume must only suggest the snapshot: %v\n%s", err, report)
	}

	// The same folder through a symlink is the same folder.
	chdirTemp(t, link)
	if r, err := loadSessionContext("", "proj"); err != nil || !strings.Contains(r, "Fix it") {
		t.Fatalf("a symlink to the folder must load: %v %s", err, r)
	}

	// A folder that does not exist here (another computer) does not stop loading.
	chdirTemp(t, other)
	ps2 := &ParsedSession{Agent: "claude", SessionID: "claude-q", CWD: filepath.Join(tmp, "gone"), PostCompact: []SessionTurn{{Role: "user", Text: "Remote"}}}
	if _, _, err := saveSessionToBatonStore(ps2, "remote"); err != nil {
		t.Fatal(err)
	}
	if r, err := loadSessionContext("", "remote"); err != nil || !strings.Contains(r, "Remote") {
		t.Fatalf("a missing folder must not stop loading: %v", err)
	}

	// --force loads here anyway.
	allowOtherFolder = true
	if r, err := loadSessionContext("", "proj"); err != nil || !strings.Contains(r, "Fix it") {
		t.Fatalf("--force must load: %v", err)
	}

	// The native resume hint starts the agent in the session's folder.
	if h := nativeResumeHint(SessionCandidate{Agent: "claude", Path: "/x/aaaaaaaa-1111-4111-8111-111111111111.jsonl", CWD: proj}); strings.Contains(h, "/resume ") || !strings.Contains(h, "cd '"+proj+"' && claude --resume aaaaaaaa-1111-4111-8111-111111111111") {
		t.Fatalf("hint must cd into the folder: %s", h)
	}
}

// isolateAgents points every agent store and baton's own dirs into tmp and
// clears the variables that identify the calling agent session.
func isolateAgents(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("BATON_CONFIG_DIR", filepath.Join(tmp, "baton-cfg"))
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(tmp, "claude"))
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(tmp, "pi"))
	t.Setenv("KIMI_CODE_HOME", filepath.Join(tmp, "kimi"))
	t.Setenv("KIRO_HOME", filepath.Join(tmp, "kiro"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "xdg-cache"))
	t.Setenv("CURSOR_HOME", filepath.Join(tmp, "cursor-home"))
	t.Setenv("TMPDIR", filepath.Join(tmp, "tmp"))
	for _, v := range []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID",
		"CODEX_SANDBOX", "CODEX_CI", "PI_SESSION_ID", "CURSOR_AGENT", "CURSOR_CONVERSATION_ID", "KIRO_SESSION_ID"} {
		t.Setenv(v, "")
	}
	_ = os.MkdirAll(filepath.Join(tmp, "tmp"), 0700)
	return tmp
}

func writeLines(t *testing.T, path string, mtime time.Time, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func appendLines(t *testing.T, path string, mtime time.Time, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(strings.Join(lines, "\n") + "\n")
	f.Close()
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func claudeUser(text string) string {
	return `{"type":"user","cwd":"/work/proj","message":{"role":"user","content":"` + text + `"}}`
}

func TestSaveKeepsOlderVersions(t *testing.T) {
	isolateAgents(t)
	mk := func(id, text string) *ParsedSession {
		return &ParsedSession{Agent: "claude", SessionID: "claude-" + id, PostCompact: []SessionTurn{{Role: "user", Text: text}}}
	}
	p1, n1, err := saveSessionToBatonStore(mk("aaa", "First"), "BookTrans")
	if err != nil || n1 != "BookTrans" {
		t.Fatalf("first save: %q %v", n1, err)
	}
	old := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(p1, old, old)

	// Another session under the same name takes it; the first becomes BookTrans.<date>.
	p2, n2, err := saveSessionToBatonStore(mk("bbb", "Second"), "BookTrans")
	if err != nil || n2 != "BookTrans" || p2 != p1 {
		t.Fatalf("second save must take the name: %q %q %v", n2, p2, err)
	}
	versions := savedVersionNames("BookTrans")
	want := "BookTrans." + old.Format("2006-01-02_15-04")
	if len(versions) != 1 || !versions[want] {
		t.Fatalf("expected older version %s, got %v", want, versions)
	}
	if list := discoverSavedBatonSessions("all", ""); len(list) != 1 || list[0].Title != "BookTrans" {
		t.Fatalf("older versions must not be numbered in the list: %+v", list)
	}
	if r := listSessionsReport("", "", false); !strings.Contains(r, "1 older version(s)") || strings.Contains(r, want) {
		t.Fatalf("list must only mention hidden versions: %s", r)
	}
	if r := listSessionsReport("", "", true); !strings.Contains(r, want) {
		t.Fatalf("list --all must show versions: %s", r)
	}
	if r, err := loadSessionContext("", "BookTrans"); err != nil || !strings.Contains(r, "Second") {
		t.Fatalf("the name must load the latest session: %v %s", err, r)
	}
	if r, err := loadSessionContext("", want); err != nil || !strings.Contains(r, "First") {
		t.Fatalf("a version loads by its name: %v %s", err, r)
	}

	// Re-saving the same session updates it in place.
	if _, _, err := saveSessionToBatonStore(mk("bbb", "Second again"), "BookTrans"); err != nil || len(savedVersionNames("BookTrans")) != 1 {
		t.Fatalf("re-save must not add a version: %v %v", err, savedVersionNames("BookTrans"))
	}
	// Only keepVersions older versions survive.
	for i, id := range []string{"c1", "c2", "c3", "c4"} {
		at := time.Now().Add(-time.Duration(60-i*10) * time.Minute)
		path := filepath.Join(savedSessionsDir(), "BookTrans.baton.json")
		_ = os.Chtimes(path, at, at)
		if _, _, err := saveSessionToBatonStore(mk(id, "Next "+id), "BookTrans"); err != nil {
			t.Fatal(err)
		}
	}
	if v := savedVersionNames("BookTrans"); len(v) != keepVersions {
		t.Fatalf("expected %d versions, got %v", keepVersions, v)
	}
	// rm reaches versions by name.
	for v := range savedVersionNames("BookTrans") {
		if r, err := removeSavedSession(v); err != nil || !strings.Contains(r, "Removed") {
			t.Fatalf("rm %s: %v %s", v, err, r)
		}
		break
	}

	// Imports under an agent's own title keep the numeric suffix.
	if _, n, err := saveSessionToBatonStoreMode(mk("zzz", "Other"), "BookTrans", false); err != nil || n != "BookTrans-2" {
		t.Fatalf("import mode must use a suffix: %q %v", n, err)
	}
}

func TestSnapshotFromNewerBaton(t *testing.T) {
	isolateAgents(t)
	dir := savedSessionsDir()
	_ = os.MkdirAll(dir, 0700)
	data := `{"agent":"claude","session_id":"claude-x","title":"future","format":99,"saved_by":"9.9.9","post_compact":[{"role":"user","text":"hi"}]}`
	if err := os.WriteFile(filepath.Join(dir, "future.baton.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSessionContext("", "future"); err == nil || !strings.Contains(err.Error(), "baton update") {
		t.Fatalf("expected a request to update baton, got %v", err)
	}
	ps := &ParsedSession{Agent: "claude", SessionID: "claude-y", PostCompact: []SessionTurn{{Role: "user", Text: "x"}}}
	path, _, err := saveSessionToBatonStore(ps, "now")
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseSessionFile("claude", path, time.Now())
	if err != nil || got.Format != snapshotFormat || got.SavedBy != version {
		t.Fatalf("saved snapshot must record its format and baton version: %+v %v", got, err)
	}
}

func TestResumeChoosesNativeSessionBeforeSnapshot(t *testing.T) {
	tmp := isolateAgents(t)
	t.Setenv("CLAUDECODE", "1")
	project := filepath.Join(tmp, "work proj")
	if err := os.Mkdir(project, 0755); err != nil {
		t.Fatal(err)
	}
	const idClaude = "aaaaaaaa-1111-4111-8111-111111111111"
	const idCodex = "bbbbbbbb-2222-4222-8222-222222222222"
	const idImported = "cccccccc-3333-4333-8333-333333333333"
	now := time.Now()
	writeLines(t, filepath.Join(tmp, "claude", "projects", "-work-proj", idClaude+".jsonl"), now.AddDate(0, 0, -80),
		claudeUser("Fix the parser"), `{"type":"custom-title","customTitle":"proj"}`)
	writeLines(t, filepath.Join(tmp, "codex", "sessions", "rollout-fixture-"+idCodex+".jsonl"), now.AddDate(0, 0, -75),
		codexRow("session_meta", map[string]any{"cwd": project}),
		codexRow("response_item", codexMessage("user", "Add tests")))
	writeLines(t, filepath.Join(tmp, "codex", "session_index.jsonl"), now,
		`{"id":"`+idCodex+`","thread_name":"proj"}`)
	snap := &ParsedSession{Agent: "codex", SessionID: "codex-" + idImported, CWD: project,
		CompactSummary: "Prepared Codex recap"}
	path, _, err := saveSessionToBatonStore(snap, "proj")
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeLines(t, filepath.Join(batonConfigDir(), "imported", "codex-"+idImported+".baton.json"), now,
		`{"agent":"codex","session_id":"codex-`+idImported+`","title":"Imported snapshot","compact_summary":"Remote recap"}`)

	for _, query := range []string{"PROJ", idCodex[:8], "1"} {
		report, err := resumeSession([]string{query})
		if err != nil || !strings.Contains(report, "cd "+shellPath(project)+" && codex resume "+idCodex) ||
			strings.Contains(report, "Prepared Codex recap") || strings.Contains(report, "BATON SESSION HANDOFF") {
			t.Fatalf("resume %q must show only the native command: %v\n%s", query, err, report)
		}
	}
	if report, err := resumeSession(nil); err != nil || !strings.Contains(report, shortSessionID(idCodex)) ||
		strings.Contains(report, shortSessionID(idImported)) || strings.Contains(report, "Imported snapshot") {
		t.Fatalf("resume list must contain agent sessions: %v\n%s", err, report)
	}
	if report, err := resumeSession([]string{idImported[:8]}); err != nil ||
		!strings.Contains(report, "No local agent session matched") || strings.Contains(report, "baton load") {
		t.Fatalf("resume must exclude snapshot IDs: %v\n%s", err, report)
	}
	if _, err := resumeSession([]string{"proj", "--load"}); err == nil || !strings.Contains(err.Error(), "baton load <name>") {
		t.Fatalf("legacy load flag should explain the replacement: %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(original) || len(savedVersionNames("proj")) != 0 {
		t.Fatalf("resume changed the saved snapshot: %v", err)
	}
	if report, err := loadSessionContext("", "proj"); err != nil || !strings.Contains(report, "Prepared Codex recap") {
		t.Fatalf("load must read the saved snapshot: %v\n%s", err, report)
	}
}

func TestRenameKeepsUserSetClaudeName(t *testing.T) {
	tmp := isolateAgents(t)
	path := filepath.Join(tmp, "claude", "projects", "-w", "eeeeeeee-5555-4555-8555-555555555555.jsonl")
	writeLines(t, path, time.Now(), claudeUser("hi"), `{"type":"custom-title","customTitle":"my name","sessionId":"eeeeeeee-5555-4555-8555-555555555555"}`)
	c := SessionCandidate{Agent: "claude", Path: path}
	if note, _ := renameAgentSession(c, "proj"); note != "" {
		t.Fatalf("a name the user set must stay, got %q", note)
	}
	if got := userSessionName("claude", path); got != "my name" {
		t.Fatalf("expected the original custom title, got %q", got)
	}
}

func TestRenamedSessionIgnoresLegacyNames(t *testing.T) {
	tmp := isolateAgents(t)
	now := time.Now()
	workspace := filepath.Join(tmp, "proj")
	const oldName = "CUDA_mega_ship"
	const newName = "lottery"
	const id = "01a1ef75-55ae-7163-8cf9-01e04bce91e4"
	path := filepath.Join(tmp, "codex", "sessions", "rollout-fixture-"+id+".jsonl")
	writeLines(t, path, now,
		codexRow("response_item", codexMessage("user", "baton load CUDA_mega_ship")),
		codexRow("response_item", codexMessage("user", "Work on the lottery")))
	writeLines(t, filepath.Join(tmp, "codex", "session_index.jsonl"), now,
		`{"id":"`+id+`","thread_name":"`+oldName+`"}`,
		`{"id":"`+id+`","thread_name":"`+newName+`"}`)
	snapshot := &ParsedSession{
		Agent: "claude", SessionID: "claude-original", CWD: workspace,
		PostCompact: []SessionTurn{{Role: "user", Text: "Original CUDA task"}},
	}
	savedPath, _, err := saveSessionToBatonStore(snapshot, oldName)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(savedPath, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	legacyLink := `{"` + sessionIDForPath("codex", path) + `":{"name":"` + oldName + `","prompts":0}}`
	writeLines(t, filepath.Join(batonConfigDir(), "links.json"), now, legacyLink)
	if err := saveAliases(map[string]string{path: oldName}); err != nil {
		t.Fatal(err)
	}

	if _, ps, err := lookupImport(oldName, 60, now); err != nil || ps != nil {
		t.Fatalf("stale import name matched: %+v, %v", ps, err)
	}
	if c, ps, err := lookupImport(newName, 60, now); err != nil || c.Path != path || ps.Title != newName {
		t.Fatalf("current import name did not match: %+v, %v", c, err)
	}
	if report, err := resumeSession([]string{oldName}); err != nil ||
		!strings.Contains(report, "`baton load CUDA_mega_ship`") || strings.Contains(report, "Original CUDA task") || strings.Contains(report, id) {
		t.Fatalf("old name must only suggest its snapshot: %v\n%s", err, report)
	}
	t.Setenv("CODEX_THREAD_ID", id)
	if report, err := nameSession(""); err != nil || !strings.Contains(report, "**lottery**") {
		t.Fatalf("save must use the current Codex title: %v\n%s", err, report)
	}
}

func TestRenameSessionHints(t *testing.T) {
	for agent, want := range map[string]string{
		"agy": "`/rename My Session`", "cursor": "`/rename My Session`",
		"pi": "`/name My Session`", "kimi": "`/title My Session`",
		"opencode": `Rename session, and enter "My Session"`,
	} {
		if hint := renameSessionHint(agent, "My Session"); !strings.Contains(hint, want) {
			t.Errorf("%s: got %q, want %q", agent, hint, want)
		}
	}
}

func TestNativeResumeCommands(t *testing.T) {
	cases := map[string]SessionCandidate{
		"codex resume 01a1c062-9389-71f3-b121-7d1c794a4409":           {Agent: "codex", Path: "/c/rollout-2026-11-09T12-57-58-01a1c062-9389-71f3-b121-7d1c794a4409.jsonl"},
		"agy --conversation 07471015-e864-4918-a08e-f0dd32413ba8":     {Agent: "agy", Path: "/a/brain/07471015-e864-4918-a08e-f0dd32413ba8/.system_generated/logs/transcript.jsonl"},
		"kimi --session session_3033d0e7-97e8-491f-a47d-225799dfe637": {Agent: "kimi", Path: "/k/sessions/wd/session_3033d0e7-97e8-491f-a47d-225799dfe637/agents/main/wire.jsonl"},
		"opencode --session ses_abc123":                               {Agent: "opencode", Path: "/o/opencode.db::ses_abc123"},
		"agent --resume 11111111-2222-4333-8444-555555555555":         {Agent: "cursor", Path: "/cu/11111111-2222-4333-8444-555555555555.jsonl"},
	}
	for want, c := range cases {
		if got := nativeResumeCommand(c); got != want {
			t.Errorf("%s: got %q, want %q", c.Agent, got, want)
		}
	}
	pi := SessionCandidate{Agent: "pi", Path: "/p/--work--/2026-10-30T12-00-00-000Z_0b4c9d2e-1f3a-4b5c-8d6e-7f8a9b0c1d2e.jsonl"}
	if got := nativeResumeCommand(pi); got != "pi --session 0b4c9d2e-1f3a-4b5c-8d6e-7f8a9b0c1d2e" {
		t.Errorf("pi: got %q", got)
	}
	t.Setenv("HOME", "/home/u")
	if got := shellShortPath("/home/u/My Docs/proj"); got != "~/'My Docs/proj'" {
		t.Errorf("home paths keep an unquoted ~: got %q", got)
	}
}

func TestRefusalOffersNativeResume(t *testing.T) {
	tmp := isolateAgents(t)
	allowOtherFolder = false
	t.Cleanup(func() { allowOtherFolder = true })
	t.Setenv("CLAUDECODE", "1")
	proj := filepath.Join(tmp, "proj")
	other := filepath.Join(tmp, "other")
	_ = os.MkdirAll(proj, 0755)
	_ = os.MkdirAll(other, 0755)
	const id = "ffffffff-6666-4666-8666-666666666666"
	path := filepath.Join(tmp, "claude", "projects", "-proj", id+".jsonl")
	writeLines(t, path, time.Now().Add(-time.Hour), `{"type":"user","cwd":"`+proj+`","message":{"role":"user","content":"Fix it"}}`)
	ps, err := parseSessionFile("claude", path, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := saveSessionToBatonStore(ps, "proj"); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, other)
	want := "cd " + proj + " && claude --resume " + id
	if _, err := loadSessionContext("", "proj"); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("load refusal must offer %q, got %v", want, err)
	}
	if _, err := importSession([]string{id[:8]}); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("import refusal must offer %q, got %v", want, err)
	}
	// Typed on after the save: the snapshot is another point, so no native offer.
	appendLines(t, path, time.Now(), `{"type":"user","cwd":"`+proj+`","message":{"role":"user","content":"More"}}`)
	if _, err := loadSessionContext("", "proj"); err == nil || strings.Contains(err.Error(), "--resume") || !strings.Contains(err.Error(), "baton load proj") {
		t.Fatalf("load refusal must fall back to baton load, got %v", err)
	}
}
