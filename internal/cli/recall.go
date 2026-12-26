package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	cortexdb "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// hookInput is the subset of the UserPromptSubmit hook payload we read from stdin.
type hookInput struct {
	Prompt         string `json:"prompt"`
	Cwd            string `json:"cwd"`
	TranscriptPath string `json:"transcript_path"`
	// SessionID names the session, so a hit it was already given is not
	// injected again (recall_seen.go).
	SessionID string `json:"session_id"`
}

type hookSpecificOutput struct {
	HookEventName     string `json:"hookEventName"`
	AdditionalContext string `json:"additionalContext"`
}

type hookOutput struct {
	SystemMessage string `json:"systemMessage,omitempty"`
	// AdditionalContext is the field Cursor reads (sessionStart, postToolUse).
	// Claude Code and Codex read HookSpecificOutput and ignore this one.
	AdditionalContext  string             `json:"additional_context,omitempty"`
	HookSpecificOutput hookSpecificOutput `json:"hookSpecificOutput"`
}

// runRecall reads a UserPromptSubmit hook payload from stdin, searches durable
// knowledge for the prompt, and prints matched memories as additionalContext for
// Claude Code to inject.
//
// It is deliberately silent on every failure path: a missing DB, an empty
// prompt, an open error, or failed searches all exit 0 with no output, so the
// user's prompt is never blocked or delayed by an error message.
func runRecall() {
	started := time.Now()
	var in hookInput
	if err := json.NewDecoder(os.Stdin).Decode(&in); err != nil {
		return
	}
	// What the person typed, without the machinery Claude Code injects: a
	// background task's <task-notification> is a turn of its own, and was
	// recalled for as if it were a question. A turn that is all machinery is
	// not recalled for, as capture drops it (stripTranscriptNoise).
	prompt := stripTranscriptNoise(in.Prompt)
	if prompt == "" {
		return
	}
	in.Prompt = prompt

	topK := envInt("CORTEXDB_RECALL_TOPK", 3)
	fetchK := recallFetchTopK(topK)
	situation := situationFor(in)
	// A prompt with a picture is not recalled for: the hook cannot see the
	// picture, so whatever it found for the words beside it would come from
	// the turn before (#142).
	if situation.Image {
		return
	}

	// Shared-brain mode: answer from the one central database, not this
	// machine's local file. Without this branch --recall returns from main
	// before the CORTEXDB_REMOTE check ever runs, and a machine on a shared
	// brain keeps injecting memories from a file nothing writes to any more.
	if remote := strings.TrimSpace(os.Getenv("CORTEXDB_REMOTE")); remote != "" {
		hits := runRecallRemote(remote, os.Getenv("CORTEXDB_GRPC_TOKEN"), prompt, situation, fetchK)
		if hits != nil {
			finishRecall(in, hits, topK, started)
		}
		return
	}

	dbPath := os.Getenv("CORTEXDB_PATH")
	if dbPath == "" {
		dbPath = cortexdb.DefaultDBPath()
	}
	// Never create a database just to recall from it: if it isn't already
	// there, this project simply has no CortexDB memory yet.
	if info, err := os.Stat(dbPath); err != nil || info.IsDir() {
		return
	}

	db, err := openBrainDB(dbPath)
	if err != nil {
		return
	}
	defer func() { _ = db.Close() }()

	// Same question the shared-brain path asks: memory AND knowledge, not
	// knowledge alone. A local brain that only surfaced knowledge documents hid
	// every memory_save behind a tool call the agent had to think to make.
	resp, err := db.KnowledgeMemory().Recall(context.Background(), cortexdb.KnowledgeMemoryRecallRequest{
		Query:         situation.query(prompt),
		Project:       situation.Project,
		Keywords:      situation.keywords(prompt),
		EntityNames:   situation.entities(),
		RetrievalMode: cortexdb.RetrievalModeAuto,
		GraphLight:    true,
		TopKMemories:  fetchK,
		TopKKnowledge: fetchK,
	})
	if err != nil || resp == nil {
		return
	}

	finishRecall(in, hitsFromRecall(resp), topK, started)
}

// recallFetchTopK widens the candidate pool fetched before session dedup so
// dropping already-injected top hits reveals the next unseen relevant hits
// instead of leaving only a single tail item.
func recallFetchTopK(topK int) int {
	if topK <= 0 {
		topK = 3
	}
	fetch := max(topK*3, topK+6)
	if fetch > 15 && topK <= 5 {
		return 15
	}
	return fetch
}

func finishRecall(in hookInput, hits []recallHit, topK int, started time.Time) {
	hits = noteChangedFiles(unseenHitsPerKind(in.SessionID, hits, topK), in.Cwd)
	body, shown := formattedRecall(hits)
	if !codexFeedback() {
		emitRecall(body)
		return
	}
	a := codexEvent{Kind: "recall", Thread: in.SessionID}
	for _, h := range shown {
		if h.Kind == "memory" {
			a.Memories = append(a.Memories, h.KnowledgeID)
		} else {
			a.Knowledge = append(a.Knowledge, h.KnowledgeID)
		}
	}
	a.Message = fmt.Sprintf("🧠 CortexDB · 召回 %d 条记忆 · %d 条知识 · %dms", len(a.Memories), len(a.Knowledge), time.Since(started).Milliseconds())
	recordCodexEvent(a)
	emitHookMessage("UserPromptSubmit", body, a.Message)
}

// emitRecall prints the additionalContext block, or nothing at all when there
// is nothing worth injecting.
func emitRecall(context string) {
	emitHook("UserPromptSubmit", context)
}

// emitHook prints one context block in both shapes a host accepts. Claude Code
// and Codex read hookSpecificOutput.additionalContext. Cursor reads the
// top-level additional_context on sessionStart and postToolUse.
func emitHook(event, context string) {
	emitHookMessage(event, context, "")
}

func emitHookMessage(event, context, message string) {
	context = strings.TrimRight(context, "\n")
	if context == "" && message == "" {
		return
	}
	_ = json.NewEncoder(os.Stdout).Encode(hookOutput{
		SystemMessage:     message,
		AdditionalContext: context,
		HookSpecificOutput: hookSpecificOutput{
			HookEventName:     event,
			AdditionalContext: context,
		},
	})
}

// hookWorkDir is the session's directory. Claude Code and Codex send cwd.
// Cursor sends workspace_roots and often leaves cwd empty.
func hookWorkDir(cwd string, roots []string) string {
	if cwd != "" {
		return cwd
	}
	for _, root := range roots {
		if root != "" {
			return root
		}
	}
	return ""
}

// hookSessionID is the id shared by the hooks of one conversation. Cursor's
// sessionStart and sessionEnd send session_id; other events send
// conversation_id for the same conversation.
func hookSessionID(sessionID, conversationID string) string {
	if sessionID != "" {
		return sessionID
	}
	return conversationID
}

// envInt reads a positive integer from an env var, falling back to def.
func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// keywordsFromPrompt splits a natural-language prompt into deduped lexical
// terms. CJK runs stay as single tokens, matching the FTS5 unicode61 tokenizer.
func keywordsFromPrompt(prompt string) []string {
	fields := strings.FieldsFunc(prompt, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	seen := make(map[string]bool, len(fields))
	kw := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.ToLower(f)
		if len([]rune(f)) < 2 || seen[f] {
			continue
		}
		seen[f] = true
		kw = append(kw, f)
	}
	return kw
}
