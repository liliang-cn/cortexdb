package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// runCaptureSession turns a finished session into fact-scoped memories.
//
// The brain only knew what an agent remembered to tell it: forget to call
// memory_save and the session never happened. This is the write-side loop —
// the SessionEnd hook hands over the transcript, an LLM distils the durable
// facts, and each fact becomes its own memory. One fact per memory on purpose:
// a long mixed note embeds to mush, and its one interesting fact drowns; a
// focused memory is findable by exactly the question it answers.
//
// `--capture-session [transcript.jsonl] [--dry-run]`. Without a path it reads
// the hook payload from stdin. A Claude Code transcript and a dsh session log
// (session.vN.jsonl[.zstd], see dsh_sessions.go) are both read. Requires
// CORTEXDB_LLM_* (exits quietly otherwise — capture is opt-in by
// configuration, not by flag).
func runCaptureSession(args []string) {
	codex := false
	transcriptPath := ""
	sessionID := ""
	cwd := ""
	dryRun := false
	for _, a := range args {
		switch {
		case a == "--dry-run":
			dryRun = true
		case !strings.HasPrefix(a, "-") && transcriptPath == "":
			transcriptPath = a
		}
	}
	if transcriptPath == "" {
		var payload struct {
			SessionID      string   `json:"session_id"`
			ConversationID string   `json:"conversation_id"`
			TranscriptPath string   `json:"transcript_path"`
			Cwd            string   `json:"cwd"`
			WorkspaceRoots []string `json:"workspace_roots"`
		}
		if err := json.NewDecoder(os.Stdin).Decode(&payload); err != nil {
			return // no payload, nothing to do — a hook must never fail the session
		}
		codex = codexHost()
		transcriptPath = payload.TranscriptPath
		sessionID = hookSessionID(payload.SessionID, payload.ConversationID)
		cwd = hookWorkDir(payload.Cwd, payload.WorkspaceRoots)
	}
	if transcriptPath == "" {
		return
	}

	llm := newOrganizeLLM()
	if llm == nil {
		fmt.Println("capture: no CORTEXDB_LLM_* configured, skipping")
		return
	}

	t := transcript{Kind: "claude", ID: sessionID, Path: transcriptPath}
	var digest string
	var userTurns int
	var err error
	if isDshSessionLog(transcriptPath) {
		var headerID string
		t.Kind = "dsh"
		digest, userTurns, headerID, err = digestDshSession(transcriptPath)
		t.ID = dshSessionID(firstNonEmptyStr(t.ID, headerID))
	} else {
		if t.ID == "" {
			t.ID = strings.TrimSuffix(filepath.Base(transcriptPath), filepath.Ext(transcriptPath))
		}
		if codex {
			t.Kind = "codex"
		}
		digest, userTurns, err = t.digest()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "cortexdb: capture: %v\n", err)
		os.Exit(1)
	}
	// A short exchange holds nothing worth keeping; capturing it would write
	// noise on every quick question.
	if userTurns < 3 {
		fmt.Printf("capture: only %d user turns, skipping\n", userTurns)
		return
	}

	// The brain is opened before the model runs: the extractor is shown the
	// active ontology's types, read once for the whole run.
	ctx := context.Background()
	brain, _, _, closeBrain, err := openBrainWriter()
	if err != nil {
		fmt.Fprintf(os.Stderr, "cortexdb: capture: %v\n", err)
		os.Exit(1)
	}
	defer closeBrain()

	facts, err := extractSessionFacts(ctx, llm, digest, t.recorded(cwd), time.Now(), captureVocabulary(ctx, brain))
	if err != nil {
		fmt.Fprintf(os.Stderr, "cortexdb: capture: %v\n", err)
		os.Exit(1)
	}
	activity := codexEvent{Kind: "capture", Thread: t.ID}
	factCount, preferences, queued := 0, 0, 0
	for _, f := range facts {
		switch f.Type {
		case "fact", "":
			factCount++
		case "preference":
			preferences++
		}
	}
	if len(facts) == 0 {
		if codex && !dryRun {
			reportCapture(activity, 0, 0, 0, 0, 0)
		}
		fmt.Println("capture: nothing durable in this session")
		return
	}
	now := time.Now()
	startedAt := now
	prefix := t.idPrefix()
	plan, err := reconcileFacts(ctx, llm, brain, facts, prefix, now)
	if err != nil {
		// Saving without retiring anything is what capture always did.
		fmt.Fprintf(os.Stderr, "cortexdb: capture: checking for outdated memories: %v\n", err)
	}

	metrics := captureMetrics{
		Timestamp:      now.UTC().Format(time.RFC3339),
		SessionID:      t.ID,
		Project:        situationFor(hookInput{Cwd: cwd}).Project,
		UserTurns:      userTurns,
		DryRun:         dryRun,
		FactsExtracted: len(facts),
	}
	for _, f := range facts {
		metrics.RelationsRaw += f.relStats.Raw
		metrics.RelationsKept += f.relStats.Kept
		metrics.NegativeRelationsKept += f.relStats.NegativeKept
		metrics.RelationsDroppedUngrounded += f.relStats.DroppedUngrounded
		metrics.RelationsDroppedPredicate += f.relStats.DroppedPredicate
		metrics.RelationsDroppedDuplicate += f.relStats.DroppedDuplicate
		metrics.RelationsDroppedCap += f.relStats.DroppedCap
	}

	date := now.Format("2006-01-02")
	for _, f := range facts {
		req := capturedRequest(t.ID, date, f)
		req.MemoryID = prefix + f.Slug
		if req.Content == "" {
			continue
		}
		if t.Kind != "claude" {
			req.Metadata["agent"] = t.Kind
		} else {
			req.Metadata["agent"] = "claude-code"
		}
		stampCaptureOrigin(req.Metadata, cwd)
		if ended, err := os.Stat(t.Path); err == nil {
			maps.Copy(req.Metadata, versionsOf(fileEntities(req.Entities), cwd, ended.ModTime()))
		}
		if !plan.apply(f.Slug, &req) {
			metrics.MemoriesSkippedOutdated++
			fmt.Printf("outdated %s (contradicted by %s): %s\n", req.MemoryID, plan.Outdated[f.Slug], clip(req.Content, 120))
			continue
		}
		if dup := duplicateOf(ctx, brain, req); dup != "" {
			metrics.MemoriesSkippedDup++
			fmt.Printf("already known as %s: %s\n", dup, clip(req.Content, 120))
			continue
		}
		if dryRun {
			fmt.Printf("would save %s (importance %.2f, entities %d, relations %d): %s\n", req.MemoryID, req.Importance, len(req.Entities), len(req.Relations), clip(req.Content, 160))
			for _, r := range req.Relations {
				fmt.Printf("  relation: %s -%s-> %s (valid_from=%q valid_to=%q)\n", r.From, r.Type, r.To, r.ValidFrom, r.ValidTo)
			}
			for _, id := range req.Supersedes {
				fmt.Printf("  would retire %s\n", id)
			}
			continue
		}
		saveResp, err := saveMemoryObserving(ctx, brain, req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cortexdb: capture: save %s: %v\n", req.MemoryID, err)
			os.Exit(1)
		}
		if saveResp != nil && saveResp.Queued {
			queued++
			fmt.Printf("queued %s for sync\n", req.MemoryID)
			continue
		}
		fmt.Printf("saved %s (entities %d, relations %d): %s\n", req.MemoryID, len(req.Entities), len(req.Relations), clip(req.Content, 120))
		for _, id := range req.Supersedes {
			fmt.Printf("  retired %s\n", id)
		}
		metrics.MemoriesSaved++
		activity.Memories = append(activity.Memories, req.MemoryID)
		if (req.Metadata["type"] == "rule" || req.Metadata["type"] == "preference") && req.Importance >= 0.8 {
			metrics.StandingRulesSaved++
		}
		metrics.MemoriesRetired += len(req.Supersedes)
		metrics.EntitiesSaved += len(req.Entities)
		if saveResp != nil && saveResp.GraphSync != nil {
			metrics.RelationsSaved += saveResp.GraphSync.RelationsWritten
			metrics.NegativeRelationsSaved += saveResp.GraphSync.NegativeRelationsWritten
			metrics.RelationsTimed += saveResp.GraphSync.RelationsTimed
			metrics.SupersededEdgesClosed += saveResp.GraphSync.SupersededEdgesClosed
			metrics.SupersededEdgesPreserved += saveResp.GraphSync.SupersededEdgesPreserved
			metrics.SupersedesLinksWritten += saveResp.GraphSync.SupersedesLinksWritten
		} else {
			metrics.RelationsSaved += len(req.Relations)
			for _, r := range req.Relations {
				if r.ValidFrom != "" || r.ValidTo != "" {
					metrics.RelationsTimed++
				}
				if strings.EqualFold(r.Polarity, cortexdb.RelationPolarityNegative) {
					metrics.NegativeRelationsSaved++
				} else if _, neg := captureNegativePredicates[strings.ToLower(r.Type)]; neg {
					metrics.NegativeRelationsSaved++
				}
			}
		}
	}
	metrics.DurationMS = time.Since(startedAt).Milliseconds()
	fmt.Println(metrics.summaryLine())
	if !dryRun {
		recordCaptureMetrics(metrics)
		if codex {
			reportCapture(activity, factCount, preferences, len(facts)-preferences-factCount, metrics.MemoriesRetired, queued)
		}
	}
}

// stampCaptureOrigin records the machine and the project a captured memory
// came from, so a recall can show it. The cortexdb-live mod records the same
// keys.
func stampCaptureOrigin(meta map[string]any, cwd string) {
	if host, err := os.Hostname(); err == nil && host != "" {
		meta["host"], _, _ = strings.Cut(host, ".")
	}
	if project := situationFor(hookInput{Cwd: cwd}).Project; project != "" {
		meta["project"] = project
	}
}

// capturedRequest is the memory one captured fact becomes. Every capture path —
// the SessionEnd hook, the cortexdb-live mod, an import of past sessions —
// writes this same record, so a fact reads the same whichever wrote it.
func capturedRequest(sessionID, date string, f capturedFact) cortexdb.MemorySaveRequest {
	req := cortexdb.MemorySaveRequest{
		// Stable per session+slug, so re-capturing a session overwrites its
		// own memories instead of stacking duplicates.
		MemoryID: capturedIDPrefix(sessionID) + f.Slug,
		Scope:    "global",
		// The model saw a scrubbed transcript; this catches a credential it
		// reconstructed or a fact carried in from somewhere else.
		Content:    scrubForCapture(strings.TrimSpace(f.Content)),
		Importance: clamp01(f.Importance),
		Metadata: map[string]any{
			"source":  "auto-capture",
			"session": sessionID,
			"date":    date,
			"type":    firstNonEmptyStr(f.Type, "fact"),
		},
	}
	req.Grade, req.GradeWhy = capturedGrade(f)
	for _, e := range f.Entities {
		if strings.TrimSpace(e.Name) == "" {
			continue
		}
		req.Entities = append(req.Entities, cortexdb.ToolEntityInput{Name: e.Name, Type: e.Type})
	}
	for _, r := range f.Relations {
		if strings.TrimSpace(r.From) == "" || strings.TrimSpace(r.To) == "" || strings.TrimSpace(r.Type) == "" {
			continue
		}
		vf := strings.TrimSpace(r.ValidFrom)
		vt := strings.TrimSpace(r.ValidTo)
		// Anchor undated captured relations to the session date so temporal
		// timelines and supersession closing intervals stay grounded in time.
		if vf == "" && vt == "" && strings.TrimSpace(date) != "" {
			vf = strings.TrimSpace(date)
		}
		req.Relations = append(req.Relations, cortexdb.ToolRelationInput{
			From:      r.From,
			Type:      r.Type,
			To:        r.To,
			ValidFrom: vf,
			ValidTo:   vt,
			Polarity:  r.Polarity,
		})
	}
	return req
}

// capturedGrade is the grade a captured fact is saved with. The model may say
// verified without naming the check, which the store refuses; such a fact is
// saved as asserted rather than lost, since a claim of verification nobody can
// point to is what asserted means. Anything but verified or asserted — and
// any grade on a preference or a decision — is left untagged.
func capturedGrade(f capturedFact) (string, string) {
	switch strings.ToLower(strings.TrimSpace(f.Type)) {
	case "preference", "decision", "rule":
		return "", ""
	}
	why := scrubForCapture(strings.TrimSpace(f.GradeWhy))
	switch strings.ToLower(strings.TrimSpace(f.Grade)) {
	case cortexdb.GradeVerified:
		if why == "" {
			return cortexdb.GradeAsserted, ""
		}
		return cortexdb.GradeVerified, why
	case cortexdb.GradeAsserted:
		return cortexdb.GradeAsserted, why
	}
	return "", ""
}

// capturedIDPrefix is what every memory captured from one session starts with.
func capturedIDPrefix(sessionID string) string {
	short := sessionID
	if len(short) > 8 {
		short = short[:8]
	}
	return "auto:" + short + ":"
}

// codexIDPrefix is capturedIDPrefix for a Codex session. Codex ids are UUIDv7:
// their first eight characters are a clock that sessions a minute apart share,
// so the tail tells them apart.
func codexIDPrefix(sessionID string) string {
	return "auto:codex-" + sessionID[max(0, len(sessionID)-8):] + ":"
}

// digestTranscript reduces a session transcript to the conversation itself:
// what the user typed and what the assistant said, without the tool noise that
// outweighs it twenty to one.
func digestTranscript(path string) (string, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	var b strings.Builder
	var files touchedFiles
	userTurns := 0
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 4*1024*1024), 4*1024*1024)
	for scanner.Scan() {
		var entry struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Cwd     string `json:"cwd"`
			Message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		// Claude Code and Codex name the speaker in type. Cursor's transcript
		// leaves type empty and puts the speaker in role. Pi wraps the same
		// turn as type "message" and puts the speaker on message.role.
		kind := entry.Type
		if kind == "" {
			kind = entry.Role
		}
		if kind == "message" {
			kind = entry.Message.Role
		}
		switch kind {
		case "user":
			text := textFromContent(entry.Message.Content)
			text = stripTranscriptNoise(text)
			if text == "" {
				continue
			}
			userTurns++
			fmt.Fprintf(&b, "USER: %s\n", clip(text, 2000))
		case "assistant":
			noteFilesFromContent(entry.Message.Content, entry.Cwd, &files)
			text := scrubForCapture(textFromContent(entry.Message.Content))
			if strings.TrimSpace(text) == "" {
				continue
			}
			fmt.Fprintf(&b, "ASSISTANT: %s\n", clip(text, 1200))
		}
	}
	if err := scanner.Err(); err != nil {
		return "", 0, err
	}
	// The files go first, outside the trimmed body: they are what the model
	// links each memory to, and a long session must not trim them away.
	return files.section() + budgetDigest(b.String()), userTurns, nil
}

// budgetDigest keeps a digest within what one extraction call is given. Long
// sessions conclude late: keep the head for context and spend the budget on
// the tail, where decisions and outcomes live. The cut lands on a rune
// boundary, so a session in Chinese is never handed over mid-character.
func budgetDigest(digest string) string {
	const headBudget, tailBudget = 6000, 22000
	if len(digest) <= headBudget+tailBudget {
		return digest
	}
	head, tail := headBudget, len(digest)-tailBudget
	for head > 0 && !utf8.RuneStart(digest[head]) {
		head--
	}
	for tail < len(digest) && !utf8.RuneStart(digest[tail]) {
		tail++
	}
	return digest[:head] + "\n[...trimmed...]\n" + digest[tail:]
}

// noteFilesFromContent records files named by tool blocks in one assistant
// message. Claude Code uses tool_use and input.file_path. Pi uses toolCall
// and arguments.path.
func noteFilesFromContent(raw json.RawMessage, cwd string, files *touchedFiles) {
	var blocks []struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Input struct {
			FilePath     string `json:"file_path"`
			Path         string `json:"path"`
			NotebookPath string `json:"notebook_path"`
		} `json:"input"`
		Arguments struct {
			FilePath     string `json:"file_path"`
			Path         string `json:"path"`
			NotebookPath string `json:"notebook_path"`
		} `json:"arguments"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return
	}
	for _, blk := range blocks {
		if blk.Type != "tool_use" && blk.Type != "toolCall" && blk.Type != "tool_call" {
			continue
		}
		path := firstNonEmptyStr(firstNonEmptyStr(blk.Input.FilePath, blk.Input.Path), blk.Input.NotebookPath)
		path = firstNonEmptyStr(path, firstNonEmptyStr(firstNonEmptyStr(blk.Arguments.FilePath, blk.Arguments.Path), blk.Arguments.NotebookPath))
		files.add(blk.Name, path, cwd)
	}
}

// textFromContent extracts the text of a message whose content is either a
// plain string or a block list; tool blocks are skipped.
func textFromContent(raw json.RawMessage) string {
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return asString
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	var parts []string
	for _, blk := range blocks {
		if blk.Type == "text" && strings.TrimSpace(blk.Text) != "" {
			parts = append(parts, blk.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// Go's RE2 has no backreferences, so the open and close tags are matched by
// the same alternation rather than by name equality — fine for noise, which is
// never nested.
var transcriptNoisePattern = regexp.MustCompile(`(?s)<(?:system-reminder|local-command-caveat|command-name|command-message|command-args|local-command-stdout|task-notification)>.*?</(?:system-reminder|local-command-caveat|command-name|command-message|command-args|local-command-stdout|task-notification)>|\[SYSTEM NOTIFICATION[^\]]*\].*`)

// stripTranscriptNoise removes injected machinery from a user turn — hook
// context, slash-command wrappers, task notifications — leaving what the person
// actually typed, scrubbed of <private> blocks and credentials (scrub.go). A
// turn that was all machinery, or all private, becomes empty and is dropped.
func stripTranscriptNoise(text string) string {
	return strings.TrimSpace(scrubForCapture(transcriptNoisePattern.ReplaceAllString(text, "")))
}

// capturedFact is one durable thing a session established.
type capturedFact struct {
	Slug       string  `json:"slug"`
	Content    string  `json:"content"`
	Importance float64 `json:"importance"`
	Type       string  `json:"type"`
	// Grade is how a fact or lesson is known — verified when the transcript
	// shows the check, asserted when it is a guess — and GradeWhy the check.
	Grade    string `json:"grade"`
	GradeWhy string `json:"grade_why"`
	Entities []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"entities"`
	Relations []capturedRelation    `json:"relations,omitempty"`
	relStats  relationSanitizeStats `json:"-"`
}

// The capture prompt is built from pieces so that declared object/link types
// from an active ontology steer extraction without breaking brains that have
// no ontology.
const (
	capturePromptHead = `You distil a coding-session transcript into durable memories for a long-term store shared across future sessions.

Extract ONLY things worth knowing weeks later: decisions made and why, facts established (deployments, topology, versions, credentials locations — not values), user preferences expressed, outcomes and their root causes, lessons that changed how something is done.

Rules:
- One self-contained fact per memory. Never bundle; a reader sees one memory alone.
- Each content must make sense with zero session context: name the project and subject explicitly, use absolute dates.
- Write each memory in the language the conversation used for that topic.
- Skip: transient debugging steps, anything superseded within the session, tool chatter, politeness, plans that were replaced.
- 0 to 8 memories. An uneventful session yields zero — that is a good answer.
- slug: short kebab-case ascii. importance: 0.3 routine fact, 0.6 useful decision, 0.85+ hard-won lesson, prohibition/constraint, user correction, or standing preference.
- Prohibitions, negative constraints (e.g. "never use port 8080"), and user corrections reminding of a prior preference/rule ("didn't I already tell you this?") MUST be extracted as type "rule" (or "preference") with importance >= 0.85, stating the concrete subject and exact constraint without unresolved pronouns.
`
	captureEntitiesRule = `- entities: the concrete named things (projects, hosts, services, people) each memory is about.
`
	captureRelationsRule = `- relations: optional 0 to 3 directed relationships explicitly stated in this memory between entities already listed in its entities array. Omit weak filler like "related_to". Use clear snake_case verbs (e.g. depends_on, uses, runs_on, deployed_on, owns, part_of, fixes, caused_by, supersedes, renamed_to, configured_with, forbids, avoids). NEVER encode a prohibition or negation as a positive relation: use a negative verb (forbids, avoids) or set "polarity":"negative"; when something stopped using X, omit the old positive edge so supersession closes it. Optional valid_from / valid_to (YYYY-MM-DD or RFC 3339) ONLY when the transcript explicitly states when the relationship began or ended; otherwise omit them.
`
	captureTypedRelationsRule = `- relations: optional 0 to 3 directed relationships explicitly stated in this memory between entities already listed in its entities array. Each relation's type MUST be the exact api name of a LINK TYPE listed below; if none fits, omit the relation. Never invent a link type. NEVER encode a prohibition or negation as a positive relation: set "polarity":"negative" when negating a declared link type, or use a negative link type if declared. Optional valid_from / valid_to (YYYY-MM-DD or RFC 3339) ONLY when the transcript explicitly states when the relationship began or ended; otherwise omit them.
`
	capturePromptRules = `- When a memory is about specific files listed under FILES, add each of those files as an entity of type "file", named exactly as listed. Leave out files a memory is not about; a memory about none has no file entities.
- ALREADY RECORDED, when the prompt has it, is the project's file memory: notes loaded into every future session of this project, more detailed than a memory here. Extract nothing they already say, in whatever words. Extract only what they lack: a fact about another project or machine, or something the session established that no note records. A fact that changes what a note says is still extracted, and its content says which note it replaces ("replaces the note <name>").
- grade, for a fact or a lesson: "verified" only when the transcript shows it was checked — a command's output, a test that passed or failed, a bug reproduced, a measurement — and grade_why then names that check in a few words; "asserted" when it was not checked: a suspected root cause, a fix nobody tested, a guess about how something works. Write an asserted memory so its content says it is unverified ("probably", "suspected", "not tested"). A guess the session later confirmed is one verified memory, not a guess beside a fact. Leave grade empty for a preference, rule, or decision: it records what someone said or chose, and there is nothing to check.
`
	capturePromptJSON = `Respond with JSON only: {"memories":[{"slug":"...","content":"...","importance":0.6,"type":"fact|decision|preference|rule|lesson","grade":"verified|asserted|","grade_why":"...","entities":[{"name":"...","type":"..."}],"relations":[{"from":"...","type":"...","to":"...","valid_from":"...","valid_to":"...","polarity":"negative"}]}]}`
)

const captureSystemPrompt = capturePromptHead + captureEntitiesRule + captureRelationsRule + capturePromptRules + "\n" + capturePromptJSON

// captureFileEntityType is the type the FILES rule asks for. It is kept on a
// captured entity whether or not the ontology declares it, since the prompt
// itself asked for it.
const captureFileEntityType = "file"

// captureTypedEntitiesRule replaces the entities rule when the brain has an
// active ontology: the model picks a declared type or none.
const captureTypedEntitiesRule = `- entities: the concrete named things (projects, hosts, services, people) each memory is about. An entity's type is the api name of the OBJECT TYPE below that it is an instance of, written exactly as listed, or "file" for a file under FILES; when no listed type fits, leave type empty (""). Never invent a type.
`

// captureSystemPromptFor is the capture prompt for a brain with this
// vocabulary. An empty vocabulary (no object or link types) gives
// captureSystemPrompt unchanged.
func captureSystemPromptFor(vocab cortexdb.ExtractorTypeVocabulary) string {
	if vocab.Empty() && !vocab.HasLinks() {
		return captureSystemPrompt
	}
	var b strings.Builder
	b.WriteString(capturePromptHead)
	if vocab.Empty() {
		b.WriteString(captureEntitiesRule)
	} else {
		b.WriteString(captureTypedEntitiesRule)
	}
	if vocab.HasLinks() {
		b.WriteString(captureTypedRelationsRule)
	} else {
		b.WriteString(captureRelationsRule)
	}
	b.WriteString(capturePromptRules)
	if !vocab.Empty() {
		b.WriteString("\nOBJECT TYPES (the brain's active ontology):\n")
		b.WriteString(vocab.PromptList())
	}
	if vocab.HasLinks() {
		b.WriteString("\nLINK TYPES (the brain's active ontology):\n")
		b.WriteString(vocab.LinkPromptList())
	}
	b.WriteString("\n")
	b.WriteString(capturePromptJSON)
	return b.String()
}

// extractSessionFacts distils one digest. vocab is the brain's active
// ontology (zero when it has none); the model is shown its types, and an
// entity type the schema does not declare is dropped rather than saved as a
// new spelling.
func extractSessionFacts(ctx context.Context, llm interface {
	GenerateJSON(ctx context.Context, systemPrompt, userPrompt string) ([]byte, error)
}, digest, recorded string, asOf time.Time, vocab cortexdb.ExtractorTypeVocabulary) ([]capturedFact, error) {
	// asOf is the day the session happened, not the day it is read: a session
	// imported months later must not have its "today" dated to the import.
	userPrompt := fmt.Sprintf("Today is %s.\n\n", asOf.Format("2006-01-02"))
	if recorded != "" {
		userPrompt += "ALREADY RECORDED (the project's file memory; do not extract what it says):\n" + recorded + "\n\n"
	}
	userPrompt += "Transcript digest:\n" + digest
	raw, err := llm.GenerateJSON(ctx, captureSystemPromptFor(vocab), userPrompt)
	if err != nil {
		return nil, fmt.Errorf("llm: %w", err)
	}
	var out struct {
		Memories []capturedFact `json:"memories"`
	}
	if err := json.Unmarshal(repairJSON(raw), &out); err != nil {
		return nil, fmt.Errorf("decode llm output: %w (raw: %s)", err, clip(string(raw), 200))
	}
	facts := make([]capturedFact, 0, len(out.Memories))
	for _, f := range out.Memories {
		f.Slug = slugify(firstNonEmptyStr(f.Slug, f.Content))
		if f.Slug == "" || strings.TrimSpace(f.Content) == "" {
			continue
		}
		for i := range f.Entities {
			f.Entities[i].Type = capturedEntityType(f.Entities[i].Type, vocab)
		}
		f.relStats = sanitizeCapturedFactRelations(&f, vocab)
		facts = append(facts, f)
	}
	return facts, nil
}

// capturedEntityType is the type an extracted entity is saved with. With no
// active ontology it is what the model said, trimmed. With one, a declared api
// name or alias becomes the api name as declared, "file" (which the FILES rule
// asks for) is kept, and anything else becomes empty — the store's generic
// entity type — instead of yet another invented spelling.
func capturedEntityType(typeName string, vocab cortexdb.ExtractorTypeVocabulary) string {
	typeName = strings.TrimSpace(typeName)
	if typeName == "" || vocab.Empty() {
		return typeName
	}
	if apiName, ok := vocab.Canonical(typeName); ok {
		return apiName
	}
	if strings.EqualFold(typeName, captureFileEntityType) {
		return captureFileEntityType
	}
	return ""
}

// captureVocabulary is the brain's active ontology as the extractor is shown
// it, read once per capture run. A brain that cannot say — an older server, a
// network error, a local brain without the table — gives the empty
// vocabulary, which is the prompt capture always used: knowing the types
// improves a capture, and not knowing them must never fail one.
func captureVocabulary(ctx context.Context, w brainClient) cortexdb.ExtractorTypeVocabulary {
	lister, ok := w.(activeOntologyLister)
	if !ok {
		return cortexdb.ExtractorTypeVocabulary{}
	}
	schemas, err := lister.ActiveOntologies(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cortexdb: capture: reading the active ontology: %v (extracting without its types)\n", err)
		return cortexdb.ExtractorTypeVocabulary{}
	}
	return cortexdb.ExtractorVocabularyFromSchemas(schemas)
}

// repairJSON balances trailing braces and brackets. One deployed proxy returns
// otherwise-valid JSON missing its final closer; retrying does not help, so the
// adapter repairs rather than insists.
func repairJSON(raw []byte) []byte {
	s := strings.TrimSpace(string(raw))
	// Models fence JSON in markdown on a whim — the same model answers bare one
	// run and fenced the next.
	if strings.HasPrefix(s, "```") {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
		s = strings.TrimSpace(s)
	}
	if json.Valid([]byte(s)) {
		return []byte(s)
	}
	var stack []byte
	inString, escaped := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			stack = append(stack, '}')
		case '[':
			stack = append(stack, ']')
		case '}', ']':
			if len(stack) > 0 && stack[len(stack)-1] == c {
				stack = stack[:len(stack)-1]
			}
		}
	}
	if inString {
		s += `"`
	}
	for i := len(stack) - 1; i >= 0; i-- {
		s += string(stack[i])
	}
	return []byte(s)
}

func clamp01(f float64) float64 {
	if f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}
