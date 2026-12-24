package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"pigo/config"
	"pigo/llm"
	"pigo/session"
	"pigo/tools"
	"strings"
	"time"

	"golang.org/x/term"
)

type Agent struct {
	cfg            *config.Config
	provider       *Provider
	baseURL        string // resolved Anthropic endpoint (provider default or env override)
	dsBaseURL      string // resolved OpenAI-compatible endpoint
	client         *llm.Client
	deepseekClient *llm.DeepSeekClient // native API for CoT/reasoner
	registry       *tools.Registry
	messages       []llm.Message
	mode           Mode
	thinking       ThinkingLevel
	session        *session.Session
	sessionMan     *session.Manager
	noSession      bool     // ephemeral mode — don't save
	autoRepair     bool     // auto-trigger repair on error
	gitContext     string   // cached git project context
	messageIDs     []string // parallel IDs for messages ↔ session entries
	// Tool filtering (--tools / --exclude-tools / --no-tools).
	noTools     bool            // all tools disabled
	toolInclude map[string]bool // --tools allowlist (nil = all)
	toolExclude map[string]bool // --exclude-tools denylist
	// selfScope is the self-iterate editable surface (nil = defaultSelfScope).
	selfScope []string
	// Responses-API server-side conversation state (store +
	// previous_response_id). Only engaged after the server confirms it
	// stored a response (respStoreOK); a provider that ignores `store`
	// (DeepSeek) leaves this off, so behavior stays "send full history".
	respStoreOK bool   // server confirmed it persisted a response
	respLastID  string // id of the last stored response (chain head)
	respSentLen int    // len(a.messages) already covered by the stored chain
}

// respStoreEnabled reports whether Responses-API server-side state may be
// used at all. On by default; set PIGO_RESP_STORE=0 to always send the full
// history. Even when enabled, chaining only starts once the server echoes
// response.store == true.
func (a *Agent) respStoreEnabled() bool {
	return os.Getenv("PIGO_RESP_STORE") != "0"
}

// resetResponsesChain drops any server-side conversation state so the next
// Responses-API request re-sends the full history. Call it after anything
// that rewrites a.messages (compaction, provider/model switch) or after a
// failed chained request (the stored id may have expired).
func (a *Agent) resetResponsesChain() {
	a.respStoreOK = false
	a.respLastID = ""
	a.respSentLen = 0
}

func New(cfg *config.Config) *Agent {
	provider := ProviderByID(cfg.ProviderID)
	if provider == nil {
		provider = ProviderByID("deepseek")
		cfg.ProviderID = provider.ID // keep cfg consistent with the active provider
	}
	// Endpoint URLs: env overrides win, otherwise the provider defaults.
	// cfg.BaseURL holds the USER's explicit value (env or empty); the
	// resolved endpoint lives in the Agent so later rebuilds (SwitchModel /
	// SetAPIKey / SwitchProvider) never confuse a resolved URL with a user
	// override.
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = provider.BaseURL
	}
	dsBaseURL := cfg.DSBaseURL
	if dsBaseURL == "" {
		dsBaseURL = provider.DSBaseURL
	}
	// Model: must exist on the active provider, otherwise the provider default.
	model := provider.Resolve(cfg.Model)
	if model != cfg.Model {
		// Never fail hard on a stale/unknown model id — but surface it so a
		// typo'd or expired PIGO_MODEL (e.g. an old preview id like
		// deepseek-v4.1-expire-on-0910) can't silently run the wrong model.
		fmt.Fprintf(os.Stderr, "%s⚠ model %q not found on %s — falling back to default %q%s\n",
			ANSIYellow, cfg.Model, provider.ID, model, ANSIReset)
		cfg.Model = model
	}
	client := llm.New(cfg.APIKey, baseURL, model)
	dsClient := llm.NewDeepSeekClient(cfg.APIKey, dsBaseURL)
	reg := tools.NewRegistry()
	reg.Register(&tools.ReadTool{})
	reg.Register(&tools.WriteTool{})
	reg.Register(&tools.EditTool{})
	reg.Register(&tools.BashTool{})
	reg.Register(&tools.LsTool{})
	reg.Register(&tools.GrepTool{})
	reg.Register(&tools.FindTool{})
	// Session manager rooted at ~/.pigo/sessions, overridable via
	// PIGO_SESSION_DIR env var or the --session-dir CLI flag.
	home, _ := os.UserHomeDir()
	sessDir := filepath.Join(home, ".pigo", "sessions")
	if d := os.Getenv("PIGO_SESSION_DIR"); d != "" {
		sessDir = d
	}
	if cfg.SessionDir != "" {
		sessDir = cfg.SessionDir
	}
	sm := session.NewManager(sessDir)

	a := &Agent{
		cfg:            cfg,
		provider:       provider,
		baseURL:        baseURL,
		dsBaseURL:      dsBaseURL,
		client:         client,
		deepseekClient: dsClient,
		registry:       reg,
		messages:       []llm.Message{},
		mode:           ModeNormal,
		thinking:       ThinkMedium,
		sessionMan:     sm,
		noSession:      cfg.NoSession,
		autoRepair:     cfg.AutoRepair,
		messageIDs:     []string{},
		selfScope:      cfg.SelfScope,
	}
	a.SetThinking(ThinkingLevel(cfg.ThinkingLevel))
	a.applyToolFilter(cfg.Tools, cfg.ExcludeTools, cfg.NoTools)
	a.refreshGitContext()
	return a
}

func (a *Agent) SetMode(mode Mode)       { a.mode = mode }
func (a *Agent) Mode() Mode              { return a.mode }
func (a *Agent) SetAutoRepair(on bool)   { a.autoRepair = on }
func (a *Agent) AutoRepairEnabled() bool { return a.autoRepair }

func (a *Agent) SetThinking(level ThinkingLevel) {
	if validThinking[level] {
		a.thinking = level
	}
}
func (a *Agent) Thinking() ThinkingLevel { return a.thinking }

func (a *Agent) SwitchModel(name string) bool {
	normalized := a.provider.NormalizeModel(name)
	if _, ok := a.provider.Models[normalized]; !ok {
		return false
	}
	a.cfg.Model = normalized
	a.client = llm.New(a.cfg.APIKey, a.baseURL, normalized)
	a.client.TotalUsage = llm.Usage{}
	a.deepseekClient.TotalUsage = llm.Usage{}
	a.resetResponsesChain() // stored response belongs to the previous model
	return true
}

// SwitchProvider switches the active provider, rebuilding both API clients
// against the new provider's endpoints. The API key is re-read from the
// provider's environment variable (already set by /login or the user's
// shell), and the model falls back to the provider default when the current
// model doesn't exist there. Message history, session, and thinking level
// are preserved.
func (a *Agent) SwitchProvider(id string) bool {
	p := ProviderByID(id)
	if p == nil {
		return false
	}
	prevKey := a.cfg.APIKey
	a.provider = p
	a.cfg.ProviderID = p.ID
	// Endpoints: env overrides win, otherwise provider defaults. Only the
	// resolved Agent endpoints change; cfg keeps the user's explicit values.
	a.baseURL = envOr(os.Getenv("PIGO_BASE_URL"), p.BaseURL)
	a.dsBaseURL = envOr(os.Getenv("PIGO_DS_BASE_URL"), p.DSBaseURL)
	// API key: the provider's own env var wins; fall back to the current
	// key (e.g. from --api-key) or the generic env vars.
	a.cfg.APIKey = lookupKeyFromEnvFor(p)
	if a.cfg.APIKey == "" {
		a.cfg.APIKey = prevKey
	}
	// Model: keep current if it exists on the new provider, else default.
	prevModel := a.cfg.Model
	a.cfg.Model = p.Resolve(a.cfg.Model)
	if a.cfg.Model != prevModel {
		fmt.Fprintf(os.Stderr, "%s⚠ model %q not available on %s — using default %q%s\n",
			ANSIYellow, prevModel, p.ID, a.cfg.Model, ANSIReset)
	}
	a.client = llm.New(a.cfg.APIKey, a.baseURL, a.cfg.Model)
	a.deepseekClient = llm.NewDeepSeekClient(a.cfg.APIKey, a.dsBaseURL)
	a.client.TotalUsage = llm.Usage{}
	a.deepseekClient.TotalUsage = llm.Usage{}
	a.resetResponsesChain() // stored response belongs to the previous provider
	return true
}

func envOr(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

// SetAPIKey updates the API key on the running agent's clients without
// touching the session, message history, model, or thinking level.
// Used by /login so the new key takes effect immediately.
func (a *Agent) SetAPIKey(key string) {
	a.cfg.APIKey = key
	a.client = llm.New(key, a.baseURL, a.cfg.Model)
	a.deepseekClient = llm.NewDeepSeekClient(key, a.dsBaseURL)
	a.client.TotalUsage = llm.Usage{}
	a.deepseekClient.TotalUsage = llm.Usage{}
}

// BaseURL returns the resolved Anthropic-compatible endpoint of the active
// provider (provider default, or PIGO_BASE_URL override).
func (a *Agent) BaseURL() string { return a.baseURL }

// DSBaseURL returns the resolved OpenAI-compatible endpoint.
func (a *Agent) DSBaseURL() string { return a.dsBaseURL }

func (a *Agent) Model() string { return a.cfg.Model }

// ProviderID returns the active provider id.
func (a *Agent) ProviderID() string { return a.provider.ID }

// ProviderName returns the display name of the active provider.
func (a *Agent) ProviderName() string { return a.provider.Name }

// Provider returns the active provider descriptor.
func (a *Agent) Provider() *Provider { return a.provider }

// ModelInfo returns the info for the current model, or nil.
func (a *Agent) ModelInfo() *llm.ModelInfo { return a.provider.Model(a.cfg.Model) }

// ─── Session Management ──────────────────────────────────────────

// Session returns the current session (nil if ephemeral).
func (a *Agent) Session() *session.Session { return a.session }

// IsEphemeral returns true if running without session persistence.
func (a *Agent) IsEphemeral() bool { return a.noSession }

// SessionManager returns the session manager.
func (a *Agent) SessionManager() *session.Manager { return a.sessionMan }

// InitSession creates a new session for this agent.
// An empty name falls back to the --name/-n CLI value so `pigo --name "task"`
// names the first session it creates.
func (a *Agent) InitSession(name string) error {
	if a.noSession {
		return nil
	}
	if name == "" {
		name = a.cfg.SessionName
	}
	s, err := a.sessionMan.Create(a.cfg.WorkDir, name)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	a.session = s
	return nil
}

// ResumeSession resumes from an existing session by loading its entries into history.
func (a *Agent) ResumeSession(s *session.Session) error {
	a.session = s
	a.messages = nil
	a.messageIDs = nil

	// Batch consecutive tool results into a single user message.
	// Anthropic requires all tool_results for one assistant turn
	// to be in the same user message.
	var pendingToolResults []interface{}

	flushToolResults := func() {
		if len(pendingToolResults) == 0 {
			return
		}
		a.messages = append(a.messages, llm.Message{
			Role:    "user",
			Content: pendingToolResults,
		})
		pendingToolResults = nil
	}

	for _, entry := range s.Entries {
		a.messageIDs = append(a.messageIDs, entry.ID)
		switch entry.Role {
		case "user":
			flushToolResults()
			a.messages = append(a.messages, llm.Message{
				Role: "user",
				Content: []llm.TextContent{
					{Type: "text", Text: entry.Content},
				},
			})
		case "assistant":
			flushToolResults()
			// Try to parse structured content (JSON array of text/tool_use blocks);
			// fallback to plain text for legacy entries.
			var structured []interface{}
			if err := json.Unmarshal([]byte(entry.Content), &structured); err == nil {
				a.messages = append(a.messages, llm.Message{
					Role:    "assistant",
					Content: structured,
				})
			} else {
				a.messages = append(a.messages, llm.Message{
					Role: "assistant",
					Content: []llm.TextContent{
						{Type: "text", Text: entry.Content},
					},
				})
			}
		case "compaction":
			flushToolResults()
			// A compaction summary of earlier conversation: re-inject it as
			// a user message so the model retains context of what happened.
			a.messages = append(a.messages, llm.Message{
				Role: "user",
				Content: []llm.TextContent{
					{Type: "text", Text: "[Compacted summary of earlier conversation]\n" + entry.Content},
				},
			})
		case "tool":
			// Batch tool results: they'll be flushed together as one user message
			// when the next non-tool entry arrives.
			if entry.ToolUseID != "" {
				pendingToolResults = append(pendingToolResults, map[string]interface{}{
					"type":        "tool_result",
					"tool_use_id": entry.ToolUseID,
					"content":     toolResultContent(entry.Content),
				})
			} else {
				// Legacy format — no tool_use_id, convert to text
				pendingToolResults = append(pendingToolResults, llm.TextContent{
					Type: "text", Text: entry.Content,
				})
			}
		}
	}
	// Flush any remaining tool results at end
	flushToolResults()

	// Clean orphan tool_uses anywhere in the message history.
	// This handles sessions that were saved mid-turn before tools ran,
	// or sessions damaged by previous bugs.
	a.cleanOrphanToolUses()

	return nil
}

// cleanOrphanToolUses scans all messages and strips tool_use blocks
// that don't have matching tool_result blocks in the next message.
func (a *Agent) cleanOrphanToolUses() {
	i := 0
	for i < len(a.messages) {
		msg := a.messages[i]
		if msg.Role != "assistant" {
			i++
			continue
		}

		toolUseIDs := collectToolUseIDs(msg.Content)
		if len(toolUseIDs) == 0 {
			i++
			continue
		}

		// Last message - don't strip, it's the current turn
		if i == len(a.messages)-1 {
			return
		}

		// Check if the next message has matching tool_results
		hasResults := i+1 < len(a.messages) && a.messages[i+1].Role == "user"
		if hasResults {
			toolResultIDs := collectToolResultIDs(a.messages[i+1].Content)
			for _, id := range toolUseIDs {
				if !toolResultIDs[id] {
					hasResults = false
					break
				}
			}
		}

		if hasResults {
			i += 2
			continue
		}

		// Orphan: strip tool_uses
		orphans := make(map[string]bool)
		for _, id := range toolUseIDs {
			orphans[id] = true
		}
		cleaned := stripToolUses(msg.Content, orphans)
		if cleaned == nil {
			// Remove the entire assistant message
			a.messages = append(a.messages[:i], a.messages[i+1:]...)
			// Also remove the paired user message (tool_results) if present
			if i < len(a.messages) && a.messages[i].Role == "user" && len(collectToolResultIDs(a.messages[i].Content)) > 0 {
				a.messages = append(a.messages[:i], a.messages[i+1:]...)
			}
			// Don't advance i — the next message shifted into position i
		} else {
			a.messages[i].Content = cleaned
			i++
		}
	}
}

func collectToolUseIDs(content interface{}) []string {
	list, _ := content.([]interface{})
	var ids []string
	for _, block := range list {
		switch b := block.(type) {
		case llm.ToolUseContent:
			ids = append(ids, b.ID)
		case map[string]interface{}:
			if t, _ := b["type"].(string); t == "tool_use" {
				if id, _ := b["id"].(string); id != "" {
					ids = append(ids, id)
				}
			}
		}
	}
	return ids
}

func collectToolResultIDs(content interface{}) map[string]bool {
	result := make(map[string]bool)
	list, _ := content.([]interface{})
	for _, block := range list {
		switch b := block.(type) {
		case map[string]interface{}:
			if t, _ := b["type"].(string); t == "tool_result" {
				if id, _ := b["tool_use_id"].(string); id != "" {
					result[id] = true
				}
			}
		}
	}
	return result
}

func stripToolUses(content interface{}, orphans map[string]bool) interface{} {
	list, _ := content.([]interface{})
	var cleaned []interface{}
	for _, block := range list {
		switch b := block.(type) {
		case llm.ToolUseContent:
			if orphans[b.ID] {
				continue
			}
			cleaned = append(cleaned, b)
		case map[string]interface{}:
			if t, _ := b["type"].(string); t == "tool_use" {
				if id, _ := b["id"].(string); orphans[id] {
					continue
				}
				cleaned = append(cleaned, b)
			} else {
				cleaned = append(cleaned, b)
			}
		default:
			cleaned = append(cleaned, b)
		}
	}
	if len(cleaned) == 0 {
		return nil // remove entire message
	}
	return cleaned
}

// saveEntry persists a message to the session JSONL.
func (a *Agent) saveEntry(role, content string, toolUseID string) {
	if a.noSession || a.session == nil {
		return
	}
	parentID := ""
	if len(a.messageIDs) > 0 {
		parentID = a.messageIDs[len(a.messageIDs)-1]
	}
	if err := a.session.AddEntry(parentID, role, content, toolUseID); err != nil {
		fmt.Fprintf(os.Stderr, "%s⚠ session write: %v%s\n", ANSIYellow, err, ANSIReset)
		return
	}
	a.messageIDs = append(a.messageIDs, a.session.LastID())
	// Keep meta in sync (name might have been set)
	a.session.WriteMeta()
}

// ─── Usage & Footer ─────────────────────────────────────────────

func (a *Agent) TotalUsage() llm.Usage {
	return llm.Usage{
		InputTokens:      a.client.TotalUsage.InputTokens + a.deepseekClient.TotalUsage.InputTokens,
		OutputTokens:     a.client.TotalUsage.OutputTokens + a.deepseekClient.TotalUsage.OutputTokens,
		CacheHitTokens:   a.client.TotalUsage.CacheHitTokens + a.deepseekClient.TotalUsage.CacheHitTokens,
		CacheMissTokens:  a.client.TotalUsage.CacheMissTokens + a.deepseekClient.TotalUsage.CacheMissTokens,
		CacheWriteTokens: a.client.TotalUsage.CacheWriteTokens + a.deepseekClient.TotalUsage.CacheWriteTokens,
	}
}

func (a *Agent) Footer() {
	usage := a.TotalUsage()
	info := a.ModelInfo()
	ctxWindow := 0
	if info != nil {
		ctxWindow = info.ContextWindow
	}
	pct := 0.0
	if ctxWindow > 0 {
		pct = float64(usage.InputTokens) / float64(ctxWindow) * 100
	}
	cost := usage.CostUSD(info)

	// Model display name: provider name + model name (e.g. "OpenCode Go · DeepSeek V4 Flash").
	displayModel := a.provider.Name
	if info != nil && info.Name != "" {
		displayModel += " · " + info.Name
	}

	dir := a.cfg.WorkDir
	if len([]rune(dir)) > 24 {
		dir = "…" + TruncRunesRight(dir, 23)
	}

	// Session indicator
	sessIndicator := ""
	if !a.noSession && a.session != nil {
		sessID := a.session.ID
		if len(sessID) > 8 {
			sessID = sessID[:8]
		}
		sessIndicator = " · session " + sessID
	}
	// Build footer as colored segments for CJK-aware width truncation.
	segs := []colorSeg{
		{fmt.Sprintf("%s", displayModel), ANSIBold},
		{" | ", ANSIGray},
		{fmt.Sprintf("think:%s", a.Thinking()), ANSIGray},
		{" | ", ANSIGray},
		{dir, ANSIGray},
		{sessIndicator, ANSIGray},
		{" | ", ANSIGray},
		{fmt.Sprintf("◫ %s/%s (%.1f%%) AC", formatTokens(usage.InputTokens), formatTokens(ctxWindow), pct), ANSIGray},
	}
	cacheTotal := usage.CacheHitTokens + usage.CacheWriteTokens
	if cacheTotal > 0 {
		segs = append(segs, colorSeg{fmt.Sprintf(" | cache in: %s", formatBytes(cacheTotal*4)), ANSIGray})
	}
	segs = append(segs, colorSeg{fmt.Sprintf(" | $%.2f", cost), ANSIYellow})

	// Always print inline — avoids cursor-positioning issues
	// across different terminals (some don't support \033[s/\033[u)
	termWidth, _ := getTerminalSize()
	w := termWidth
	if w < 1 {
		w = 60
	}
	fmt.Fprint(os.Stderr, "\n")
	fmt.Fprintf(os.Stderr, "%s%s%s\n%s\n", ANSIGray, strings.Repeat("─", w), ANSIReset, renderSegs(segs, termWidth))

}

// ─── Core Run Loop ──────────────────────────────────────────────

func (a *Agent) Run(ctx context.Context, prompt string) (string, error) {
	// Clean up any orphan tool_uses from previous interrupted turns.
	// This handles the case where the user types a message while
	// the agent's last response had pending tool calls.
	a.cleanOrphanToolUses()

	// Auto-compact when the conversation approaches the context limit.
	if a.shouldAutoCompact() {
		fmt.Fprintf(os.Stderr, "%s🧹 Context at capacity — compacting...%s\n", ANSIYellow, ANSIReset)
		if err := a.Compact(ctx, ""); err != nil {
			fmt.Fprintf(os.Stderr, "%s⚠ compact failed: %v%s\n", ANSIYellow, err, ANSIReset)
		} else {
			fmt.Fprintf(os.Stderr, "%s✓ Context compacted — earlier messages summarized%s\n", ANSIGreen, ANSIReset)
		}
	}

	// Init session on first message
	if !a.noSession && a.session == nil {
		a.InitSession("")
	}

	// Save user message
	a.saveEntry("user", prompt, "")

	a.messages = append(a.messages, llm.Message{
		Role: "user",
		Content: []llm.TextContent{
			{Type: "text", Text: prompt},
		},
	})

	if a.useCoT() {
		return a.runCoT(ctx, prompt)
	}

	return a.runStandardLoop(ctx)
}

// runStandardLoop runs the tool-calling agent loop (non-CoT path).
// Uses streaming API for real-time text display.
func (a *Agent) runStandardLoop(ctx context.Context) (string, error) {
	for turn := 0; turn < a.cfg.MaxTurns; turn++ {
		// Check for cancellation before each turn
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}

		sysPrompt := a.buildSysPrompt()
		maxTok := thinkingTokens[a.thinking]
		protocol := a.protocol()

		// Track streaming state
		var (
			textBuf    strings.Builder
			toolUses   []llm.ContentBlock
			firstToken bool
			inThinking bool
			mdOut      *markdownStream // renders markdown as lines complete
		)

		onThinking := func(thinking string) {
			if !inThinking {
				inThinking = true
				// Clear "thinking..." indicator and show header
				fmt.Fprintf(os.Stderr, "\r%s\r", strings.Repeat(" ", 30))
				fmt.Fprintf(os.Stderr, "%s💭 思考中 · Thinking%s\n%s%s\n",
					ANSICyan, ANSIReset,
					ANSIGray, strings.Repeat("─", 50))
				fmt.Fprint(os.Stderr, ANSIThinking)
			}
			fmt.Fprint(os.Stderr, thinking)
		}

		onText := func(text string) {
			if !firstToken {
				firstToken = true
				if inThinking {
					// Close thinking section
					fmt.Fprintf(os.Stderr, "%s\n", ANSIReset)
					fmt.Fprintf(os.Stderr, "%s\n", strings.Repeat("─", 50))
					fmt.Fprintf(os.Stderr, "%s💡 回答 · Answer%s\n", ANSIGreen, ANSIReset)
				} else {
					// Clear the "thinking..." line
					fmt.Fprintf(os.Stderr, "\r%s\r", strings.Repeat(" ", 30))
				}
			}
			if mdOut == nil {
				mdOut = NewMarkdownStream(func(s string) { fmt.Print(s) })
			}
			mdOut.Write(text)
			textBuf.WriteString(text)
		}

		onTool := func(name, id string) {
			if !firstToken {
				firstToken = true
				if inThinking {
					fmt.Fprintf(os.Stderr, "%s\n", ANSIReset)
					fmt.Fprintf(os.Stderr, "%s\n", strings.Repeat("─", 50))
				} else {
					fmt.Fprintf(os.Stderr, "\r%s\r", strings.Repeat(" ", 30))
				}
			}
		}

		// Show "thinking..." indicator on stderr while waiting
		fmt.Fprintf(os.Stderr, "%s⏳ thinking...%s", ANSIGray, ANSIReset)

		var resp *llm.Response
		var apiErr error
		var reasoningText string
		var respRS *llm.RSResponse // responses protocol: terminal response object
		var rsUseChain bool        // this turn chained onto a stored response
		switch protocol {
		case "responses":
			// DeepSeek Responses API (/v1/responses, Codex-compatible):
			// instructions → system prompt, input items carry the history,
			// tools use {"type":"function",...}, model answers with
			// function_call items. Reasoning arrives via
			// response.reasoning_text.delta events.
			//
			// Server-side chaining: request store=true so the server keeps the
			// response; once it confirms (response.store), the next turn sends
			// only the new items via previous_response_id instead of the whole
			// history. A provider that silently ignores store (DeepSeek) never
			// confirms, so rsUseChain stays false and the full history is sent
			// — identical to the previous behavior.
			var rsInput interface{}
			rsUseChain = a.respStoreEnabled() && a.respStoreOK && a.respLastID != "" &&
				a.respSentLen <= len(a.messages)
			if rsUseChain {
				rsInput = a.responsesItems(a.respSentLen, true)
			} else {
				rsInput = a.responsesItems(0, false)
			}
			rsReq := &llm.RSRequest{
				Model:           a.cfg.Model,
				Instructions:    sysPrompt,
				Input:           rsInput,
				MaxOutputTokens: maxTok,
				Tools:           a.buildResponsesToolDefs(),
			}
			if a.respStoreEnabled() {
				storeOn := true
				rsReq.Store = &storeOn
			}
			if rsUseChain {
				rsReq.PreviousResponseID = a.respLastID
			}
			// Map the active thinking level to the Responses-API
			// reasoning.effort (none/low/medium/high). ThinkOff leaves the
			// field unset so the server keeps its default behavior.
			if a.thinking != ThinkOff {
				rsReq.Reasoning = &llm.RSReasoning{Effort: responsesEffort(a.thinking)}
			}
			// DeepSeek's Responses API ships a native web_search tool
			// (Codex-style). Advertise it alongside the function tools so the
			// model can research live web content; set PIGO_WEB_SEARCH=0 to
			// disable. The model decides when to search (tool_choice stays
			// auto); search results arrive as message content in the stream.
			if a.webSearchEnabled() {
				rsReq.Tools = append(rsReq.Tools, llm.RSTool{Type: "web_search"})
			}
			text, reasoning, calls, finalResp, err := a.deepseekClient.SendResponsesStream(ctx, rsReq, onThinking, onText)
			apiErr = err
			respRS = finalResp
			if reasoning != "" {
				reasoningText = reasoning
			} else if finalResp != nil {
				reasoningText = finalResp.Reasoning()
			}
			resp = &llm.Response{}
			if text != "" {
				resp.Content = append(resp.Content, llm.ContentBlock{Type: "text", Text: text})
			}
			for _, c := range calls {
				var input map[string]interface{}
				if err := json.Unmarshal([]byte(c.Arguments), &input); err != nil || input == nil {
					input = map[string]interface{}{}
				}
				// The Responses API links function_call ↔ function_call_output
				// via `call_id` (call_00_…), NOT the item `id` (uuid). Using the
				// uuid makes the server intermittently lose the association and
				// reject the follow-up with "reasoning_text must be passed back".
				toolUseID := c.CallID
				if toolUseID == "" {
					toolUseID = c.ID
				}
				resp.Content = append(resp.Content, llm.ContentBlock{
					Type: "tool_use", ID: toolUseID, Name: c.Name, Input: input,
				})
				if onTool != nil {
					onTool(c.Name, toolUseID)
				}
			}
		case "openai":
			// OpenAI-compatible endpoint (opencode.ai/zen/go for DeepSeek family):
			// tools use `parameters`, tool results are role=tool messages, and the
			// model answers with tool_calls.
			dsReq := &llm.DSRequest{
				Model:     a.cfg.Model,
				Messages:  a.messagesToOpenAI(sysPrompt),
				MaxTokens: maxTok,
				Tools:     a.buildOpenAIToolDefs(),
			}
			text, calls, err := a.deepseekClient.SendStreamWithTools(ctx, dsReq, onThinking, onText)
			apiErr = err
			resp = &llm.Response{}
			if text != "" {
				resp.Content = append(resp.Content, llm.ContentBlock{Type: "text", Text: text})
			}
			for _, c := range calls {
				var input map[string]interface{}
				if err := json.Unmarshal([]byte(c.Function.Arguments), &input); err != nil || input == nil {
					input = map[string]interface{}{}
				}
				resp.Content = append(resp.Content, llm.ContentBlock{
					Type: "tool_use", ID: c.ID, Name: c.Function.Name, Input: input,
				})
				if onTool != nil {
					onTool(c.Function.Name, c.ID)
				}
			}
		default:
			req := &llm.Request{
				Model:     a.cfg.Model,
				MaxTokens: maxTok,
				System:    sysPrompt,
				Messages:  a.messages,
				Tools:     a.buildToolDefs(),
			}
			resp, apiErr = a.client.SendStreamWithContext(ctx, req, onText, onTool, onThinking)
		}

		// Clear thinking indicator if still showing
		if !firstToken {
			if inThinking {
				// Thinking was displayed but no text/tool followed — close thinking section
				fmt.Fprintf(os.Stderr, "%s\n", ANSIReset)
				fmt.Fprintf(os.Stderr, "%s\n", strings.Repeat("─", 50))
			} else {
				fmt.Fprintf(os.Stderr, "\r%s\r", strings.Repeat(" ", 30))
			}
		}

		if apiErr != nil {
			// A failed chained request may mean the stored response expired
			// or was rejected — drop the chain so the retry sends full history.
			if rsUseChain {
				a.resetResponsesChain()
			}
			return "", fmt.Errorf("API: %w", apiErr)
		}
		if resp == nil {
			return "", fmt.Errorf("API: empty response")
		}

		// Collect text and tool_use blocks from the response
		var textParts []string
		for _, block := range resp.Content {
			switch block.Type {
			case "text":
				textParts = append(textParts, block.Text)
			case "tool_use":
				toolUses = append(toolUses, block)
			}
		}

		assistantText := strings.Join(textParts, "")

		// Ensure clean separation after streamed text
		if mdOut != nil {
			mdOut.Flush() // close code blocks / tables / partial line
		}
		if textBuf.Len() > 0 {
			fmt.Println()
		}

		// Build assistant message and save
		var assistantContent []interface{}
		if reasoningText != "" {
			assistantContent = append(assistantContent, llm.ReasoningContent{Type: "reasoning", Text: reasoningText})
		}
		for _, block := range resp.Content {
			switch block.Type {
			case "text":
				assistantContent = append(assistantContent, llm.TextContent{Type: "text", Text: block.Text})
			case "tool_use":
				assistantContent = append(assistantContent, llm.ToolUseContent{Type: "tool_use", ID: block.ID, Name: block.Name, Input: block.Input})
			}
		}

		a.messages = append(a.messages, llm.Message{Role: "assistant", Content: assistantContent})

		// Responses-API chaining bookkeeping: only keep the chain if the
		// server confirmed it stored this response; otherwise reset so the
		// next turn sends the full history. respSentLen marks everything now
		// covered by the stored chain (up to and including this assistant
		// turn); the next turn's increment is a.messages[respSentLen:].
		if protocol == "responses" && a.respStoreEnabled() {
			if respRS != nil && respRS.Store && respRS.ID != "" {
				a.respStoreOK = true
				a.respLastID = respRS.ID
				a.respSentLen = len(a.messages)
			} else {
				a.resetResponsesChain()
			}
		}

		// Persist full structured content (text + tool_use blocks) as JSON
		// so tool_use_id references survive session resume.
		assistantJSON, _ := json.Marshal(assistantContent)
		a.saveEntry("assistant", string(assistantJSON), "")

		if len(toolUses) == 0 {
			a.Footer()
			return assistantText, nil
		}

		// Execute tools
		toolResults := make([]interface{}, len(toolUses))
		for i, tu := range toolUses {
			tool := a.registry.Get(tu.Name)
			if tool == nil || !a.toolEnabled(tu.Name) {
				reason := "Unknown"
				if tool != nil {
					reason = "disabled by --exclude-tools/--no-tools"
				}
				toolResults[i] = map[string]interface{}{
					"type": "tool_result", "tool_use_id": tu.ID,
					"content": fmt.Sprintf("%s: %s", reason, tu.Name),
				}
				a.saveEntry("tool", fmt.Sprintf("%s tool: %s", reason, tu.Name), tu.ID)
				continue
			}
			// Self-iteration editable surface: reject out-of-scope write/edit
			// BEFORE running the tool (and before the edit diff preview, so the
			// model sees the rejection as the tool result).
			if tu.Name == "write" || tu.Name == "edit" {
				path, _ := tu.Input["path"].(string)
				if serr := a.checkSelfScope(path); serr != nil {
					fmt.Fprintf(os.Stderr, "\n%s %s %s %s✗ %v%s\n",
						ANSICyan, tu.Name, ANSIGray+path+ANSIReset, ANSIRed, serr, ANSIReset)
					msg := "Error: " + serr.Error()
					toolResults[i] = map[string]interface{}{
						"type": "tool_result", "tool_use_id": tu.ID,
						"content": msg,
					}
					a.saveEntry("tool", msg, tu.ID)
					continue
				}
			}
			// Tool header line
			fmt.Fprintf(os.Stderr, "\n%s %s", ANSICyan, tu.Name)

			// Bash: preview the command being run
			if tu.Name == "bash" {
				cmd, _ := tu.Input["command"].(string)
				fmt.Fprintf(os.Stderr, " %s$ %s%s", ANSIGray, truncDisplay(cmd, 120), ANSIReset)
			}

			// Edit: preview the change as a pi-style line diff (with word-level
			// highlighting on changed lines), computed WITHOUT applying it.
			if tu.Name == "edit" {
				path, _ := tu.Input["path"].(string)
				oldText, _ := tu.Input["oldText"].(string)
				newText, _ := tu.Input["newText"].(string)
				displayEditDiff(path, oldText, newText)
			}

			// Read/Write/Grep/Find/Ls: show a short arg preview
			if argPreview := toolArgPreview(tu); argPreview != "" {
				fmt.Fprintf(os.Stderr, " %s%s%s", ANSIGray, argPreview, ANSIReset)
			}

			// Read: route image files per the MAIN model's capabilities —
			// multimodal models (e.g. deepseek-v4-flash-vision-exp) get the
			// base64 data URL they can see; text models get metadata only
			// (a raw base64 blob would be unreadable token garbage).
			if tu.Name == "read" {
				if rt, ok := tool.(*tools.ReadTool); ok {
					if a.isMultimodalMain() {
						rt.ImageMode = tools.ImageModeDataURL
					} else {
						rt.ImageMode = ""
					}
				}
			}

			// Let ESC/Ctrl+C cancel propagate into the bash command so an
			// interrupt kills long-running commands immediately (not just at
			// the next turn boundary). Session metadata (PI_* vars) is
			// exported to the command too, like pi.
			if tu.Name == "bash" {
				if bt, ok := tool.(*tools.BashTool); ok {
					bt.Ctx = ctx
					bt.Env = a.sessionEnv()
				}
			}

			result := tool.Execute(tu.Input)
			resultJSON := result.Output

			if !result.Success {
				resultJSON = result.Output + "\nError: " + result.Error
				fmt.Fprintf(os.Stderr, " %s✗%s", ANSIRed, ANSIReset)
			} else {
				fmt.Fprintf(os.Stderr, " %s✓%s", ANSIGreen, ANSIReset)
			}

			// Bash: show command output inline with gutter
			if tu.Name == "bash" && result.Output != "" {
				fmt.Fprint(os.Stderr, "\n")
				displayBashOutput(result.Output)
			}

			fmt.Println()

			toolResults[i] = map[string]interface{}{
				"type": "tool_result", "tool_use_id": tu.ID,
				"content": toolResultContent(resultJSON),
			}
			a.saveEntry("tool", resultJSON, tu.ID)
		}

		// Append tool results to messages
		a.messages = append(a.messages, llm.Message{
			Role:    "user",
			Content: toolResults,
		})
	}
	return "", fmt.Errorf("max turns exceeded")
}

// ─── CoT Path ───────────────────────────────────────────────────

func (a *Agent) runCoT(ctx context.Context, prompt string) (string, error) {
	dsMessages := a.buildDSMessages(prompt)

	req := &llm.DSRequest{
		Model:     a.cfg.Model,
		Messages:  dsMessages,
		MaxTokens: thinkingTokens[a.thinking],
	}

	// All CoT UI output goes to stderr so reasoning and content
	// are interleaved correctly (stdout/stderr otherwise race).
	sep := strings.Repeat("─", 50)
	fmt.Fprintf(os.Stderr, "\n%s💭 思考链 · Chain of Thought%s\n", ANSICyan, ANSIReset)
	fmt.Fprintf(os.Stderr, "%s\n", sep)

	reasoningStarted := false
	contentStarted := false
	var mdOut *markdownStream

	finalContent, err := a.deepseekClient.SendStreamWithContext(ctx, req,
		func(reasoning string) {
			if !reasoningStarted {
				reasoningStarted = true
				fmt.Fprint(os.Stderr, ANSIThinking)
			}
			fmt.Fprint(os.Stderr, reasoning)
		},
		func(content string) {
			if !contentStarted {
				contentStarted = true
				if reasoningStarted {
					fmt.Fprintf(os.Stderr, "%s\n", ANSIReset)
				}
				fmt.Fprintf(os.Stderr, "%s\n", sep)
				fmt.Fprintf(os.Stderr, "%s💡 回答 · Answer%s\n", ANSIGreen, ANSIReset)
			}
			if mdOut == nil {
				mdOut = NewMarkdownStream(func(s string) { fmt.Fprint(os.Stderr, s) })
			}
			mdOut.Write(content)
		},
	)

	if err != nil {
		return "", fmt.Errorf("CoT API: %w", err)
	}
	if mdOut != nil {
		mdOut.Flush()
	}

	// Persist the completed turn so multi-turn CoT conversations retain
	// the assistant's answer (otherwise only the user prompts accumulate
	// and buildDSMessages sends history without replies).
	a.messages = append(a.messages, llm.Message{
		Role:    "assistant",
		Content: []llm.TextContent{{Type: "text", Text: finalContent}},
	})
	a.saveEntry("assistant", finalContent, "")

	// Close out any open formatting
	if reasoningStarted && !contentStarted {
		fmt.Fprintf(os.Stderr, "%s\n", ANSIReset)
		fmt.Fprintf(os.Stderr, "%s\n", sep)
	}
	fmt.Fprintln(os.Stderr)

	a.Footer()
	return finalContent, nil
}

// ─── Session-aware save ────────────────────────────────────────

// SaveSession explicitly saves the current session (useful for /save command).
// If no session exists yet, creates one.
func (a *Agent) SaveSession(name string) error {
	if a.noSession {
		return fmt.Errorf("ephemeral mode — sessions disabled")
	}
	if a.session == nil {
		if err := a.InitSession(name); err != nil {
			return err
		}
		return nil // InitSession already writes meta & flush
	}
	if name != "" {
		a.session.Name = name
	}
	if err := a.session.Flush(); err != nil {
		return err
	}
	return a.session.WriteMeta()
}

// ─── Compaction ────────────────────────────────────────────────

// Compact summarizes older messages into a single summary message while
// keeping a recent tail verbatim, freeing context window space. The summary
// is recorded as a "compaction" session entry so it survives resume.
func (a *Agent) Compact(ctx context.Context, customInstr string) error {
	const keep = 8 // recent messages retained verbatim

	// Compaction rewrites a.messages, invalidating any server-side chain
	// (the stored response no longer matches the history). Reset up front so
	// even a failed compaction leaves us on the safe full-resend path.
	a.resetResponsesChain()

	if len(a.messages) <= keep+2 {
		return fmt.Errorf("conversation too short to compact (need more than %d messages, have %d)", keep+2, len(a.messages))
	}

	cut := len(a.messages) - keep

	// Advance the cut point so the retained tail never starts with orphaned
	// tool_result blocks (their tool_use was summarized away).
	for cut < len(a.messages) && isToolResultMessage(a.messages[cut]) {
		cut++
	}
	if cut == len(a.messages) {
		return fmt.Errorf("cannot compact: no safe cut point")
	}

	old := a.messages[:cut]
	tail := a.messages[cut:]
	transcript := a.renderTranscript(old)

	instr := customInstr
	if instr == "" {
		instr = "Focus on durable knowledge a future session can act on."
	}

	const compactSystem = "You are a meticulous conversation summarizer for a coding agent. Output structured, itemized bullets only — never prose paragraphs."
	userText := fmt.Sprintf(
		"Summarize the following coding-agent conversation as an itemized logbook.\n\n%s\n\n"+
			"Output ONLY bullet entries, grouped under exactly these headers:\n"+
			"## Decisions\n- ...\n"+
			"## Artifacts\n- path/to/file — what changed\n"+
			"## Commands\n- command — outcome\n"+
			"## Open Issues\n- ...\n\n"+
			"Rules:\n"+
			"- Every bullet is self-contained: a future session must understand it without the original transcript.\n"+
			"- No paragraphs, no full rewrite of history, no preamble.\n"+
			"- If a section has nothing, write \"- none\".\n\n"+
			"%s\n\nSummary:",
		transcript, instr)

	// Route the summarizer through the ACTIVE protocol channel. "openai"
	// and "responses" providers serve DeepSeek via an OpenAI-compatible
	// endpoint — the Anthropic /v1/messages client (a.client) would POST to
	// a nonexistent route there (e.g. opencode.ai/zen/go/v1/messages) and
	// /compact would always fail.
	summary, err := a.summarize(ctx, compactSystem, userText)
	if err != nil {
		return fmt.Errorf("summarize: %w", err)
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return fmt.Errorf("summarize: empty summary returned")
	}

	// Persist the itemized summary as durable cross-session memory
	// (ACE-style logbook: structured bullets, not a rewritten prompt blob).
	saveMemory(summary)

	// Rebuild the message list: summary message + retained tail.
	newMessages := []llm.Message{
		{
			Role: "user",
			Content: []llm.TextContent{{
				Type: "text",
				Text: "[Compacted summary of earlier conversation]\n" + summary,
			}},
		},
	}
	newMessages = append(newMessages, tail...)
	a.messages = newMessages

	// Record the compaction in the session so it survives resume.
	a.saveEntry("compaction", summary, "")

	return nil
}

// summarize sends a one-shot text (system+user) summarization request over
// the ACTIVE protocol's transport and returns the model's text reply. The
// Anthropic client is used for /v1/messages providers; OpenAI-compatible
// chat completions (non-streaming, via the native client) for "openai" and
// "responses" providers — compaction must work regardless of provider.
func (a *Agent) summarize(ctx context.Context, system, userText string) (string, error) {
	switch a.protocol() {
	case "openai", "responses":
		req := &llm.DSRequest{
			Model:     a.cfg.Model,
			MaxTokens: 2048,
			Messages: []llm.DSMessage{
				{Role: "system", Content: system},
				{Role: "user", Content: userText},
			},
		}
		return a.deepseekClient.SendChat(ctx, req)
	default:
		req := &llm.Request{
			Model:     a.cfg.Model,
			MaxTokens: 2048,
			System:    system,
			Messages: []llm.Message{{
				Role: "user",
				Content: []llm.TextContent{{
					Type: "text", Text: userText,
				}},
			}},
		}
		resp, err := a.client.SendWithContext(ctx, req)
		if err != nil {
			return "", err
		}
		var sb strings.Builder
		for _, block := range resp.Content {
			if block.Type == "text" {
				sb.WriteString(block.Text)
			}
		}
		return sb.String(), nil
	}
}

// shouldAutoCompact reports whether the conversation should be summarized
// before the next turn because it is approaching the context window limit.
func (a *Agent) shouldAutoCompact() bool {
	if len(a.messages) < 14 {
		return false
	}
	info := a.ModelInfo()
	if info == nil || info.ContextWindow <= 0 {
		return false
	}
	return a.estimateTokens() > int(float64(info.ContextWindow)*0.85)
}

// estimateTokens roughly estimates the token count of the message history
// (chars/4 is a common approximation). Used only for compaction decisions.
// Tool-result content is counted too — it is the largest token consumer in
// tool-calling sessions and ignoring it delays compaction past the window.
func (a *Agent) estimateTokens() int {
	total := 0
	for _, m := range a.messages {
		switch m.Role {
		case "user":
			if results := extractToolResults(m.Content); len(results) > 0 {
				for _, r := range results {
					total += len(r)
				}
			} else {
				total += len(extractTextContent(m.Content))
			}
		default:
			total += len(extractTextContent(m.Content))
		}
	}
	return total / 4
}

// renderTranscript renders messages as a compact text transcript for
// summarization. Tool results are truncated to keep the prompt small.
func (a *Agent) renderTranscript(msgs []llm.Message) string {
	var sb strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case "user":
			if results := extractToolResults(m.Content); len(results) > 0 {
				for _, r := range results {
					sb.WriteString(fmt.Sprintf("[tool result] %s\n", truncateForSummary(r, 300)))
				}
			} else {
				sb.WriteString(fmt.Sprintf("[user] %s\n", extractTextContent(m.Content)))
			}
		case "assistant":
			text := extractTextContent(m.Content)
			if text != "" {
				sb.WriteString(fmt.Sprintf("[assistant] %s\n", text))
			}
			for _, id := range collectToolUseIDs(m.Content) {
				sb.WriteString(fmt.Sprintf("[tool call: %s]\n", id))
			}
		}
	}
	s := sb.String()
	if len(s) > 60000 {
		s = s[:60000] + "\n...[transcript truncated]"
	}
	return s
}

// isToolResultMessage reports whether the message is a user message that
// contains tool_result blocks.
func isToolResultMessage(m llm.Message) bool {
	if m.Role != "user" {
		return false
	}
	return len(collectToolResultIDs(m.Content)) > 0
}

// imageDataURL parses a "data:image/png;base64,..." string into
// (mediaType, base64Data). ok is false for anything that isn't an image
// data URL (plain text, other schemes, non-base64 encoding).
func imageDataURL(s string) (mime, data string, ok bool) {
	const prefix = "data:"
	if !strings.HasPrefix(s, prefix) {
		return "", "", false
	}
	idx := strings.Index(s, ";base64,")
	if idx < 0 {
		return "", "", false
	}
	mime = s[len(prefix):idx]
	if !strings.HasPrefix(mime, "image/") {
		return "", "", false
	}
	return mime, s[idx+len(";base64,"):], true
}

// imageBlockFromDataURL converts an image data URL into an Anthropic-style
// image content block ({"type":"image","source":{...}}), or nil when s is
// not an image data URL.
func imageBlockFromDataURL(s string) interface{} {
	mime, data, ok := imageDataURL(s)
	if !ok {
		return nil
	}
	return map[string]interface{}{
		"type": "image",
		"source": map[string]interface{}{
			"type":       "base64",
			"media_type": mime,
			"data":       data,
		},
	}
}

// toolResultContent builds the `content` field of a tool_result block.
// Image data URLs (from the read tool on image files) become a single image
// content block so multimodal models can see the picture; everything else
// stays a plain string.
func toolResultContent(s string) interface{} {
	if img := imageBlockFromDataURL(s); img != nil {
		return []interface{}{img}
	}
	return s
}

// openAIImageBlocks converts an Anthropic-style image content block
// (map with "type":"image" and a base64 source) into OpenAI-style
// image_url blocks. Returns nil when the block isn't a valid image.
func openAIImageBlocks(block map[string]interface{}) []interface{} {
	src, _ := block["source"].(map[string]interface{})
	if src == nil {
		return nil
	}
	mime, _ := src["media_type"].(string)
	data, _ := src["data"].(string)
	if mime == "" || data == "" {
		return nil
	}
	return []interface{}{
		map[string]interface{}{
			"type": "image_url",
			"image_url": map[string]interface{}{
				"url": "data:" + mime + ";base64," + data,
			},
		},
	}
}

// extractToolResults returns the content strings of tool_result blocks.
func extractToolResults(content interface{}) []string {
	list, _ := content.([]interface{})
	var out []string
	for _, block := range list {
		switch b := block.(type) {
		case map[string]interface{}:
			if t, _ := b["type"].(string); t == "tool_result" {
				if c, ok := b["content"].(string); ok {
					out = append(out, c)
				}
			}
		}
	}
	return out
}

// truncateForSummary truncates a string for inclusion in a summary prompt.
func truncateForSummary(s string, maxLen int) string {
	// Take first line only for compactness
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	if len(s) > maxLen {
		return s[:maxLen-3] + "..."
	}
	return s
}

// ─── Helpers ───────────────────────────────────────────────────

func (a *Agent) buildDSMessages(currentPrompt string) []llm.DSMessage {
	var out []llm.DSMessage

	sysPrompt := a.buildSysPrompt()
	if sysPrompt != "" {
		out = append(out, llm.DSMessage{
			Role:    "system",
			Content: sysPrompt,
		})
	}

	for i, msg := range a.messages {
		if i == len(a.messages)-1 && msg.Role == "user" {
			continue
		}
		switch msg.Role {
		case "user":
			text := extractTextContent(msg.Content)
			out = append(out, llm.DSMessage{Role: "user", Content: text})
		case "assistant":
			text := extractTextContent(msg.Content)
			out = append(out, llm.DSMessage{Role: "assistant", Content: text})
		}
	}

	out = append(out, llm.DSMessage{Role: "user", Content: currentPrompt})
	return out
}

func extractTextContent(content interface{}) string {
	switch c := content.(type) {
	case string:
		return c
	case []interface{}:
		var parts []string
		for _, item := range c {
			switch v := item.(type) {
			case llm.TextContent:
				parts = append(parts, v.Text)
			case map[string]interface{}:
				if t, ok := v["type"].(string); ok && t == "text" {
					if txt, ok := v["text"].(string); ok {
						parts = append(parts, txt)
					}
				}
			}
		}
		return strings.Join(parts, "")
	case []llm.TextContent:
		var parts []string
		for _, v := range c {
			parts = append(parts, v.Text)
		}
		return strings.Join(parts, "")
	}
	return fmt.Sprintf("%v", content)
}

// ─── System prompt assembly ──────────────────────────────────

// buildSysPrompt assembles the full system prompt for a turn: the built-in
// prompt (mode + context files), git context, and — when a tool filter is
// active — the exact list of tools the model may call. Without the list the
// model would keep trying tools that --exclude-tools/--no-tools removed.
func (a *Agent) buildSysPrompt() string {
	// Persistent memory (ACE-style structured logbook) is injected into the
	// normal-mode context only — self-iterate / auto-repair modes stay
	// focused on their task and are not steered by past session entries.
	contextInfo := a.cfg.SystemPrompt
	if mem := loadMemory(); mem != "" {
		contextInfo += "\n\n## Persistent Memory\n" + mem
	}
	sysPrompt := BuildSystemPromptWithDir(a.mode, contextInfo, a.cfg.WorkDir)
	sysPrompt += a.selfScopePrompt()
	if a.gitContext != "" {
		sysPrompt += "\n\n" + a.gitContext
	}
	if a.toolFilterActive() {
		names := a.enabledToolNames()
		if len(names) == 0 {
			sysPrompt += "\n\nAvailable tools: none — answer directly without tools."
		} else {
			sysPrompt += "\n\nAvailable tools: " + strings.Join(names, ", ")
		}
	}
	return sysPrompt
}

// ─── Tool filtering (--tools / --exclude-tools / --no-tools) ─

// applyToolFilter stores the tool allowlist/denylist from the config.
// Empty include = all tools allowed; exclude removes named tools; none
// disables everything. Applied at construction and again on /reload.
func (a *Agent) applyToolFilter(include, exclude []string, none bool) {
	a.toolInclude = nil
	a.toolExclude = nil
	a.noTools = none
	if len(include) > 0 {
		a.toolInclude = make(map[string]bool, len(include))
		for _, n := range include {
			if n = strings.TrimSpace(n); n != "" {
				a.toolInclude[n] = true
			}
		}
	}
	if len(exclude) > 0 {
		a.toolExclude = make(map[string]bool, len(exclude))
		for _, n := range exclude {
			if n = strings.TrimSpace(n); n != "" {
				a.toolExclude[n] = true
			}
		}
	}
}

// toolFilterActive reports whether any tool filtering is in effect.
func (a *Agent) toolFilterActive() bool {
	return a.noTools || len(a.toolInclude) > 0 || len(a.toolExclude) > 0
}

// enabledTools returns the registry tools that pass the active filter, in
// registration order.
func (a *Agent) enabledTools() []tools.Tool {
	if a.noTools {
		return nil
	}
	var out []tools.Tool
	for _, t := range a.registry.List() {
		if a.toolInclude != nil && !a.toolInclude[t.Name()] {
			continue
		}
		if a.toolExclude != nil && a.toolExclude[t.Name()] {
			continue
		}
		out = append(out, t)
	}
	return out
}

// enabledToolNames returns the names of enabled tools in registration order.
func (a *Agent) enabledToolNames() []string {
	ts := a.enabledTools()
	names := make([]string, len(ts))
	for i, t := range ts {
		names[i] = t.Name()
	}
	return names
}

// toolEnabled reports whether a single tool may be executed. Used as a
// second gate in the loop: even if the API (wrongly) returns a tool_use for
// a disabled tool, it is reported back as unavailable instead of run.
func (a *Agent) toolEnabled(name string) bool {
	if a.noTools {
		return false
	}
	if a.toolInclude != nil && !a.toolInclude[name] {
		return false
	}
	if a.toolExclude != nil && a.toolExclude[name] {
		return false
	}
	return true
}

// sessionEnv returns the session metadata exported to bash commands as
// environment variables, mirroring pi (PI_SESSION_ID, PI_SESSION_FILE,
// PI_PROVIDER, PI_MODEL, PI_REASONING_LEVEL). Values are resolved when each
// command starts; PI_SESSION_FILE is omitted for ephemeral sessions.
// PI_CODING_AGENT=true tells child processes they are running inside a
// coding agent (pi parity).
func (a *Agent) sessionEnv() map[string]string {
	env := map[string]string{
		"PI_PROVIDER":        a.ProviderID(),
		"PI_MODEL":           a.Model(),
		"PI_REASONING_LEVEL": string(a.Thinking()),
		"PI_CODING_AGENT":    "true",
	}
	if a.session != nil {
		env["PI_SESSION_ID"] = a.session.ID
		env["PI_SESSION_FILE"] = a.session.FilePath
	}
	return env
}

// ─── New session ─────────────────────────────────────────────

// NewSession starts a fresh session, discarding the current in-memory
// history (the old session stays persisted on disk — /new only resets
// state, it never deletes anything).
func (a *Agent) NewSession() error {
	if a.noSession {
		return fmt.Errorf("ephemeral mode — sessions disabled")
	}
	if a.session != nil {
		if err := a.session.Flush(); err != nil {
			return err
		}
	}
	a.messages = nil
	a.messageIDs = nil
	return a.InitSession("")
}

func (a *Agent) buildToolDefs() []llm.Tool {
	format := ""
	if a.provider != nil {
		format = a.provider.ToolsFormat
	}
	// Model-level ToolsFormat (if set) wins over the provider default —
	// opencode.ai/zen/go routes different models to different upstreams
	// that each accept only one tool-schema style.
	if info := a.ModelInfo(); info != nil && info.ToolsFormat != "" {
		format = info.ToolsFormat
	}
	openAI := format == "openai"
	var defs []llm.Tool
	for _, t := range a.enabledTools() {
		def := llm.Tool{Name: t.Name(), Description: t.Description()}
		if openAI {
			def.Parameters = t.Schema()
		} else {
			def.InputSchema = t.Schema()
		}
		defs = append(defs, def)
	}
	return defs
}

// protocol returns the API protocol for the active model: "anthropic"
// (/v1/messages), "openai" (/v1/chat/completions), or "responses"
// (/v1/responses — DeepSeek's Codex-compatible endpoint). The model-level
// ToolsFormat override wins; otherwise the provider default applies.
func (a *Agent) protocol() string {
	if info := a.ModelInfo(); info != nil && info.ToolsFormat != "" {
		return info.ToolsFormat
	}
	if a.provider != nil && a.provider.ToolsFormat != "" {
		return a.provider.ToolsFormat
	}
	return "anthropic"
}

// useOpenAIProtocol reports whether the active model talks to an
// OpenAI-compatible /v1/chat/completions endpoint (tool schema: parameters,
// messages: role=tool, response: tool_calls) instead of the Anthropic
// /v1/messages protocol. opencode.ai/zen/go routes the DeepSeek family
// through the OpenAI endpoint only.
func (a *Agent) useOpenAIProtocol() bool {
	return a.protocol() == "openai"
}

// webSearchEnabled reports whether the native web_search tool is advertised
// to the model. Only the Responses API (/v1/responses) provides it; set
// PIGO_WEB_SEARCH=0 to disable. On by default so the model can research
// live web content when it deems a search useful.
func (a *Agent) webSearchEnabled() bool {
	if a.protocol() != "responses" {
		return false
	}
	return os.Getenv("PIGO_WEB_SEARCH") != "0"
}

// buildResponsesToolDefs builds Responses-API function tools from the
// registry ({"type":"function","name","description","parameters"}).
func (a *Agent) buildResponsesToolDefs() []llm.RSTool {
	var defs []llm.RSTool
	for _, t := range a.enabledTools() {
		defs = append(defs, llm.RSTool{
			Type:        "function",
			Name:        t.Name(),
			Description: t.Description(),
			Parameters:  t.Schema(),
		})
	}
	return defs
}

// buildOpenAIToolDefs builds OpenAI-style function tools from the registry.
func (a *Agent) buildOpenAIToolDefs() []llm.DSTool {
	var defs []llm.DSTool
	for _, t := range a.enabledTools() {
		defs = append(defs, llm.DSTool{
			Type: "function",
			Function: llm.DSToolFunction{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  t.Schema(),
			},
		})
	}
	return defs
}

// messagesToOpenAI converts the internal (Anthropic-shaped) message list to
// OpenAI chat-completions format, prepending the system prompt. user
// tool_result blocks become role=tool messages; assistant tool_use blocks
// become tool_calls entries. Image content blocks (Anthropic "image" form)
// are converted to OpenAI "image_url" blocks so multimodal models can see
// pictures read via the read tool.
func (a *Agent) messagesToOpenAI(sysPrompt string) []llm.DSMessage {
	var out []llm.DSMessage
	if sysPrompt != "" {
		out = append(out, llm.DSMessage{Role: "system", Content: sysPrompt})
	}
	for _, m := range a.messages {
		switch m.Role {
		case "user":
			var text strings.Builder
			flushText := func() {
				if text.Len() > 0 {
					out = append(out, llm.DSMessage{Role: "user", Content: text.String()})
					text.Reset()
				}
			}
			for _, block := range contentBlocks(m.Content) {
				switch b := block.(type) {
				case llm.TextContent:
					text.WriteString(b.Text)
				case map[string]interface{}:
					switch b["type"] {
					case "text":
						if s, ok := b["text"].(string); ok {
							text.WriteString(s)
						}
					case "image":
						// Anthropic image block → OpenAI image_url block. Flush
						// any accumulated text first so ordering is preserved.
						flushText()
						out = append(out, llm.DSMessage{Role: "user", Content: openAIImageBlocks(b)})
					case "tool_result":
						id, _ := b["tool_use_id"].(string)
						switch content := b["content"].(type) {
						case string:
							out = append(out, llm.DSMessage{Role: "tool", ToolCallID: id, Content: content})
						case []interface{}:
							// Content blocks (image from the read tool, plus any text).
							var blocks []interface{}
							for _, blk := range content {
								switch cb := blk.(type) {
								case map[string]interface{}:
									switch cb["type"] {
									case "text":
										if s, ok := cb["text"].(string); ok {
											blocks = append(blocks, map[string]interface{}{"type": "text", "text": s})
										}
									case "image":
										blocks = append(blocks, openAIImageBlocks(cb)...)
									}
								}
							}
							if len(blocks) > 0 {
								out = append(out, llm.DSMessage{Role: "tool", ToolCallID: id, Content: blocks})
							}
						}
					}
				}
			}
			flushText()
		case "assistant":
			ds := llm.DSMessage{Role: "assistant"}
			var text strings.Builder
			for _, block := range contentBlocks(m.Content) {
				switch b := block.(type) {
				case llm.TextContent:
					text.WriteString(b.Text)
				case llm.ToolUseContent:
					args, _ := json.Marshal(b.Input)
					ds.ToolCalls = append(ds.ToolCalls, llm.DSToolCall{
						ID:   b.ID,
						Type: "function",
						Function: llm.DSFunctionCall{
							Name:      b.Name,
							Arguments: string(args),
						},
					})
				case map[string]interface{}:
					switch b["type"] {
					case "text":
						if s, ok := b["text"].(string); ok {
							text.WriteString(s)
						}
					case "tool_use":
						id, _ := b["id"].(string)
						name, _ := b["name"].(string)
						input, _ := b["input"].(map[string]interface{})
						args, _ := json.Marshal(input)
						ds.ToolCalls = append(ds.ToolCalls, llm.DSToolCall{
							ID:   id,
							Type: "function",
							Function: llm.DSFunctionCall{
								Name:      name,
								Arguments: string(args),
							},
						})
					}
				}
			}
			ds.Content = text.String()
			out = append(out, ds)
		}
	}
	return out
}

// messagesToResponses converts the internal (Anthropic-shaped) message list
// to Responses-API input items. The system prompt goes into `instructions`
// (handled by the caller); user text becomes message items, tool results
// become function_call_output items, and assistant replies become message
// items (output_text blocks) followed by function_call items. Image blocks
// become input_image content parts — with the official vision model
// (deepseek-v4-flash-vision-exp) the server processes them as real images.
func (a *Agent) messagesToResponses() []llm.RSInputItem {
	return a.responsesItems(0, false)
}

// responsesItems is messagesToResponses with two knobs used by server-side
// chaining: `start` skips the already-stored prefix of a.messages, and
// `skipAssistant` drops assistant turns — their content lives in the stored
// response the chain is built on, so re-sending them would duplicate it.
func (a *Agent) responsesItems(start int, skipAssistant bool) []llm.RSInputItem {
	if start < 0 {
		start = 0
	}
	if start > len(a.messages) {
		start = len(a.messages)
	}
	var items []llm.RSInputItem
	appendText := func(role, text string) {
		if text == "" {
			return
		}
		items = append(items, llm.RSInputItem{Type: "message", Role: role, Content: text})
	}
	for _, m := range a.messages[start:] {
		switch m.Role {
		case "user":
			var text strings.Builder
			var images []llm.RSInputImage
			flush := func() {
				if text.Len() == 0 && len(images) == 0 {
					return
				}
				if len(images) == 0 {
					appendText("user", text.String())
				} else {
					// Text + image(s) become content parts (input_text /
					// input_image). Only deepseek-v4-flash-vision-exp
					// processes input_image as a real image.
					parts := make([]interface{}, 0, len(images)+1)
					if text.Len() > 0 {
						parts = append(parts, llm.RSContentBlock{Type: "input_text", Text: text.String()})
					}
					for _, img := range images {
						parts = append(parts, img)
					}
					items = append(items, llm.RSInputItem{Type: "message", Role: "user", Content: parts})
				}
				text.Reset()
				images = nil
			}
			for _, block := range contentBlocks(m.Content) {
				switch b := block.(type) {
				case llm.TextContent:
					text.WriteString(b.Text)
				case map[string]interface{}:
					switch b["type"] {
					case "text":
						if s, ok := b["text"].(string); ok {
							text.WriteString(s)
						}
					case "image":
						if img := rsImagePart(b); img != nil {
							images = append(images, *img)
						}
					case "tool_result":
						flush()
						id, _ := b["tool_use_id"].(string)
						textPart, imageParts := toolResultContentParts(b)
						// The Responses API requires function_call_output
						// items to carry `output`; a result with no readable
						// content (empty bash output, or an image-only read
						// restored from a session entry) must still include
						// the field or the server 400s with "missing field
						// `output`". RSInputItem.Output is omitempty, so an
						// empty string would drop the key entirely.
						var out interface{}
						switch {
						case len(imageParts) > 0:
							// Image results ride in output content parts so
							// vision models actually see them.
							parts := make([]interface{}, 0, len(imageParts)+1)
							if textPart != "" {
								parts = append(parts, llm.RSContentBlock{Type: "input_text", Text: textPart})
							}
							for _, img := range imageParts {
								parts = append(parts, img)
							}
							out = parts
						case textPart != "":
							out = textPart
						default:
							out = "(tool produced no text output)"
						}
						if id == "" {
							// Nothing to pair with (orphan/legacy entry):
							// fall back to plain user text instead of a
							// dangling function_call_output.
							items = append(items, llm.RSInputItem{Type: "message", Role: "user", Content: out})
							break
						}
						items = append(items, llm.RSInputItem{
							Type:   "function_call_output",
							CallID: id,
							Output: out,
						})
					}
				}
			}
			flush()
		case "assistant":
			// When chaining, this assistant turn is already part of the
			// stored response — skip it to avoid duplicating the output.
			if skipAssistant {
				continue
			}
			var blocks []llm.RSContentBlock
			flushBlocks := func() {
				if len(blocks) > 0 {
					items = append(items, llm.RSInputItem{Type: "message", Role: "assistant", Content: blocks})
					blocks = nil
				}
			}
			for _, block := range contentBlocks(m.Content) {
				switch b := block.(type) {
				case llm.ReasoningContent:
					flushBlocks()
					if b.Text != "" {
						items = append(items, llm.RSInputItem{
							Type: "reasoning",
							Content: []llm.RSContentBlock{
								{Type: "reasoning_text", Text: b.Text},
							},
						})
					}
				case llm.TextContent:
					blocks = append(blocks, llm.RSContentBlock{Type: "output_text", Text: b.Text})
				case llm.ToolUseContent:
					flushBlocks()
					args, _ := json.Marshal(b.Input)
					items = append(items, llm.RSInputItem{
						Type:      "function_call",
						CallID:    b.ID,
						Name:      b.Name,
						Arguments: string(args),
					})
				case map[string]interface{}:
					switch b["type"] {
					case "reasoning":
						flushBlocks()
						if s, ok := b["text"].(string); ok && s != "" {
							items = append(items, llm.RSInputItem{
								Type: "reasoning",
								Content: []llm.RSContentBlock{
									{Type: "reasoning_text", Text: s},
								},
							})
						}
					case "text":
						if s, ok := b["text"].(string); ok {
							blocks = append(blocks, llm.RSContentBlock{Type: "output_text", Text: s})
						}
					case "tool_use":
						flushBlocks()
						id, _ := b["id"].(string)
						name, _ := b["name"].(string)
						input, _ := b["input"].(map[string]interface{})
						args, _ := json.Marshal(input)
						items = append(items, llm.RSInputItem{
							Type:      "function_call",
							CallID:    id,
							Name:      name,
							Arguments: string(args),
						})
					}
				}
			}
			flushBlocks()
		}
	}
	return items
}

// rsImagePart converts an Anthropic image content block (map with
// "type":"image" and a base64 source) into an RSInputImage part, or nil when
// the block isn't a usable image.
func rsImagePart(block map[string]interface{}) *llm.RSInputImage {
	if block["type"] != "image" {
		return nil
	}
	src, _ := block["source"].(map[string]interface{})
	if src == nil {
		return nil
	}
	mime, _ := src["media_type"].(string)
	data, _ := src["data"].(string)
	if mime == "" || data == "" {
		return nil
	}
	return &llm.RSInputImage{
		Type:     "input_image",
		ImageURL: "data:" + mime + ";base64," + data,
	}
}

// toolResultContentParts splits a tool_result block into its plain-text
// portion and any image parts (for the Responses API, images travel in
// function_call_output output content parts so vision models see them).
func toolResultContentParts(block map[string]interface{}) (string, []llm.RSInputImage) {
	content, ok := block["content"]
	if !ok {
		return "", nil
	}
	switch c := content.(type) {
	case string:
		return c, nil
	case []interface{}:
		var textParts []string
		var images []llm.RSInputImage
		for _, blk := range c {
			cb, ok := blk.(map[string]interface{})
			if !ok {
				continue
			}
			switch cb["type"] {
			case "text":
				if s, ok := cb["text"].(string); ok {
					textParts = append(textParts, s)
				}
			case "image":
				if img := rsImagePart(cb); img != nil {
					images = append(images, *img)
				}
			}
		}
		return strings.Join(textParts, ""), images
	}
	return "", nil
}

// contentBlocks normalizes message content into a []interface{} of blocks.
func contentBlocks(content interface{}) []interface{} {
	switch c := content.(type) {
	case []interface{}:
		return c
	case []llm.TextContent:
		out := make([]interface{}, len(c))
		for i, v := range c {
			out[i] = v
		}
		return out
	case string:
		return []interface{}{llm.TextContent{Type: "text", Text: c}}
	}
	return nil
}

func (a *Agent) isCoTModel() bool {
	if info := a.ModelInfo(); info != nil {
		return info.CoT
	}
	return false
}

func (a *Agent) useCoT() bool {
	return a.isCoTModel() && a.thinking != ThinkOff
}

// responsesEffort maps PiGo thinking levels to the Responses-API
// reasoning.effort values (none/low/medium/high). max saturates at "high" —
// the Responses API has no effort above high.
func responsesEffort(l ThinkingLevel) string {
	switch l {
	case ThinkOff:
		return "none"
	case ThinkLow:
		return "low"
	case ThinkHigh:
		return "high"
	case ThinkMax:
		return "high"
	default:
		return "medium"
	}
}

// isMultimodalMain reports whether the ACTIVE main model can see images
// directly (read tool returns base64 data URLs).
func (a *Agent) isMultimodalMain() bool {
	if info := a.ModelInfo(); info != nil {
		return info.Multimodal
	}
	return false
}

func (a *Agent) SelfIterate(ctx context.Context) error {
	a.SetMode(ModeSelfIterate)
	fmt.Println("🔁 Self-Iteration Mode — improving PiGo...")
	fmt.Printf("   %sEditable surface: %s%s\n", ANSIGray, strings.Join(a.SelfScope(), ", "), ANSIReset)
	fmt.Printf("   %sProtected (never editable): .env, ~/.pigo/, go.sum, pigo binaries, .git/%s\n", ANSIGray, ANSIReset)

	var srcFiles []string
	filepath.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(path, ".go") {
			srcFiles = append(srcFiles, path)
		}
		return nil
	})

	prompt := fmt.Sprintf(`Read all Go source files and improve PiGo:
%s

After making changes, run: go build -o pigo .
If it fails, fix errors. Summarize changes.`, strings.Join(srcFiles, "\n"))

	return a.RunCommand(ctx, prompt)
}

func (a *Agent) AutoRepair(ctx context.Context, bugDesc string) error {
	a.SetMode(ModeAutoRepair)
	fmt.Println("🔧 Auto-Repair Mode — fixing:", bugDesc)

	prompt := "Bug report: " + bugDesc + "\n\n" +
		"Apply a minimal fix. After you finish, the repository will be " +
		"verified automatically (go build + go vet); if it fails you will " +
		"receive the errors and must fix the root cause."

	const maxRepairRounds = 3
	for round := 1; round <= maxRepairRounds; round++ {
		if err := a.RunCommand(ctx, prompt); err != nil {
			return err
		}
		ok, out := a.verifyRepo()
		if ok {
			fmt.Println("✅ Verification passed — fix accepted.")
			return nil
		}
		if round == maxRepairRounds {
			return fmt.Errorf("auto-repair: fix still fails verification after %d rounds:\n%s",
				maxRepairRounds, truncateForSummary(out, 1000))
		}
		fmt.Printf("⚠️  Verification failed (round %d/%d) — feeding errors back.\n", round, maxRepairRounds)
		prompt = "Your previous fix does not pass verification. Errors:\n" +
			truncateForSummary(out, 4000) + "\n\n" +
			"Analyze the ROOT CAUSE and fix it. Do not repeat the same approach."
	}
	return nil
}

// verifyRepo builds and vets the project — the verifier-grounded gate for
// AutoRepair. ok=true only when both pass clean.
func (a *Agent) verifyRepo() (ok bool, output string) {
	var sb strings.Builder
	build := exec.Command("go", "build", "-o", "pigo", ".")
	if out, err := build.CombinedOutput(); err != nil {
		sb.WriteString("$ go build -o pigo .\n")
		sb.Write(out)
		return false, sb.String()
	}
	vet := exec.Command("go", "vet", "./...")
	if out, err := vet.CombinedOutput(); err != nil {
		sb.WriteString("$ go vet ./...\n")
		sb.Write(out)
		return false, sb.String()
	}
	return true, ""
}

func (a *Agent) Rebuild() error {
	fmt.Println("\n🔨 Rebuilding...")
	cmd := exec.Command("go", "build", "-o", "pigo", ".")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (a *Agent) RunCommand(ctx context.Context, prompt string) error {
	_, err := a.Run(ctx, prompt)
	return err
}

// ─── Reload ─────────────────────────────────────────────────────

// Reload re-reads context files (AGENTS.md, CLAUDE.md, docs/) and re-registers tools.
// It keeps the current session, message history, model, and thinking level intact.
// Returns a summary of what was reloaded.
func (a *Agent) Reload() (string, error) {
	home, _ := os.UserHomeDir()
	var reloaded []string

	// 1. Re-read AGENTS.md / CLAUDE.md context files (skipped with -nc)
	if !a.cfg.NoContextFiles {
		newCtx := loadContextFiles(home)
		if newCtx != a.cfg.SystemPrompt {
			a.cfg.SystemPrompt = newCtx
			reloaded = append(reloaded, "context files (AGENTS.md/CLAUDE.md/docs)")
		}
	}

	// 2. Re-register tools (in case new tools were added)
	a.registry = tools.NewRegistry()
	a.registry.Register(&tools.ReadTool{})
	a.registry.Register(&tools.WriteTool{})
	a.registry.Register(&tools.EditTool{})
	a.registry.Register(&tools.BashTool{})
	a.registry.Register(&tools.LsTool{})
	a.registry.Register(&tools.GrepTool{})
	a.registry.Register(&tools.FindTool{})
	a.applyToolFilter(a.cfg.Tools, a.cfg.ExcludeTools, a.cfg.NoTools)
	reloaded = append(reloaded, "tools")

	// 3. Re-read config (API key might have changed in .env)
	newAPIKey := lookupKeyFromEnvFor(a.provider)
	if newAPIKey != "" && newAPIKey != a.cfg.APIKey {
		a.cfg.APIKey = newAPIKey
		a.client = llm.New(a.cfg.APIKey, a.baseURL, a.cfg.Model)
		a.deepseekClient = llm.NewDeepSeekClient(a.cfg.APIKey, a.dsBaseURL)
		reloaded = append(reloaded, "API credentials")
	}

	// 4. Refresh git context
	a.refreshGitContext()
	reloaded = append(reloaded, "git context")

	if len(reloaded) == 0 {
		return "nothing changed — already up to date", nil
	}

	return strings.Join(reloaded, ", ") + " — reloaded", nil
}

// refreshGitContext gathers project structure & recent git history
// for AI context. Cached; call on startup and /reload.
func (a *Agent) refreshGitContext() {
	// Only if we're in a git repo
	if _, err := exec.Command("git", "rev-parse", "--git-dir").Output(); err != nil {
		a.gitContext = ""
		return
	}

	var parts []string

	// Branch
	if out, err := exec.Command("git", "branch", "--show-current").Output(); err == nil {
		branch := strings.TrimSpace(string(out))
		if branch != "" {
			parts = append(parts, "## Git Branch: "+branch)
		}
	}

	// Recent commits
	if out, err := exec.Command("git", "log", "--oneline", "-10").Output(); err == nil {
		commits := strings.TrimSpace(string(out))
		if commits != "" {
			parts = append(parts, "## Recent Commits\n```\n"+commits+"\n```")
		}
	}

	// Working tree status
	if out, err := exec.Command("git", "status", "--short").Output(); err == nil {
		status := strings.TrimSpace(string(out))
		if status != "" {
			if len(status) > 600 {
				status = status[:600] + "\n... (truncated)"
			}
			parts = append(parts, "## Working Tree (git status --short)\n```\n"+status+"\n```")
		} else {
			parts = append(parts, "## Working Tree: clean ✓")
		}
	}

	// Unstaged diff stat (uncommitted changes)
	if out, err := exec.Command("git", "diff", "--stat").Output(); err == nil {
		diff := strings.TrimSpace(string(out))
		if diff != "" {
			if len(diff) > 400 {
				diff = diff[:400] + "\n..."
			}
			parts = append(parts, "## Unstaged Changes (git diff --stat)\n```\n"+diff+"\n```")
		}
	}

	// Staged diff stat
	if out, err := exec.Command("git", "diff", "--staged", "--stat").Output(); err == nil {
		staged := strings.TrimSpace(string(out))
		if staged != "" {
			if len(staged) > 400 {
				staged = staged[:400] + "\n..."
			}
			parts = append(parts, "## Staged Changes (git diff --staged --stat)\n```\n"+staged+"\n```")
		}
	}

	a.gitContext = strings.Join(parts, "\n\n")
}

// ─── Persistent Memory (ACE-style structured logbook) ──────────
//
// Compact() writes itemized, self-contained bullets (Decisions / Artifacts /
// Commands / Open Issues) to ~/.pigo/memory.md. buildSysPrompt injects the
// file into the normal-mode system prompt, so durable knowledge survives
// across sessions — Pattern 2 ("file system as persistent memory") applied to
// context engineering.

// memoryFilePath returns the path of the cross-session memory file.
func memoryFilePath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".pigo", "memory.md")
}

// loadMemory reads the persistent memory file. Empty string when absent.
func loadMemory() string {
	data, err := os.ReadFile(memoryFilePath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// saveMemory prepends a timestamped entry (newest first) to the persistent
// memory file, keeping the file bounded to ~380 lines (~30-40 entries) so the
// injected context stays small.
func saveMemory(entry string) {
	path := memoryFilePath()
	os.MkdirAll(filepath.Dir(path), 0755)

	stamp := time.Now().Format("2006-01-02 15:04")
	block := "### " + stamp + "\n" + strings.TrimSpace(entry)

	lines := []string{block}
	if data, err := os.ReadFile(path); err == nil {
		existing := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(existing) > 380 {
			existing = existing[len(existing)-380:]
		}
		lines = append(existing, lines...)
	}
	os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0644)
}

func loadContextFiles(home string) string {
	var parts []string

	// Global AGENTS.md
	if home != "" {
		if data, err := os.ReadFile(filepath.Join(home, ".pigo", "AGENTS.md")); err == nil {
			parts = append(parts, string(data))
		}
	}

	// Project AGENTS.md / CLAUDE.md
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		if data, err := os.ReadFile(name); err == nil {
			parts = append(parts, string(data))
			break // only one project-level context file
		}
	}

	// Docs reference
	if _, err := os.Stat("docs"); err == nil {
		parts = append(parts, "Check `docs/` for pi design reference & feature specs.")
	}

	// Available capability packages (project packages/ + ~/.pigo/packages).
	if info := config.PackagesInfo(); info != "" {
		parts = append(parts, strings.TrimPrefix(info, "\n\n"))
	}

	if len(parts) == 0 {
		return "You are PiGo — a coding agent in Go.\nTools: read, write, edit, bash, grep, find, ls.\nBe concise. Use edit, not write, for changes. Multimodal main models see image files directly via `read` (returned as data URLs).\n\n## Docs\nCheck `docs/` for pi design reference & feature specs.\n"
	}

	return strings.Join(parts, "\n\n")
}

// lookupKeyFromEnv reads API key from environment variables for a provider:
// the provider's own env key first, then the generic fallbacks.
func lookupKeyFromEnvFor(p *Provider) string {
	keys := []string{}
	if p != nil && p.EnvKey != "" {
		keys = append(keys, p.EnvKey)
	}
	keys = append(keys, "ANTHROPIC_API_KEY", "PIGO_API_KEY")
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// lookupKeyFromEnv reads the API key for the current provider from env.
func lookupKeyFromEnv() string {
	return lookupKeyFromEnvFor(ProviderByID("deepseek"))
}

// ─── Tool Display Helpers ──────────────────────────────────────

// truncDisplay truncates a string for terminal display (rune-safe).
func truncDisplay(s string, maxLen int) string {
	// Take first line only for preview
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	r := []rune(s)
	if len(r) > maxLen {
		return string(r[:maxLen-3]) + "..."
	}
	return s
}

// displayEditDiff shows a pi-style line diff of the pending edit, without
// applying it: removed lines red, added lines green, context gray, with
// line numbers and word-level inverse highlighting on changed lines.
func displayEditDiff(path, oldText, newText string) {
	if oldText == newText {
		return
	}
	diff, err := tools.PreviewEdit(path, oldText, newText)
	if err != nil {
		// Fall back to the compact inline preview when the file can't be
		// diffed (missing file, oldText mismatch reported by the tool anyway).
		ol := truncDisplay(oldText, 40)
		nl := truncDisplay(newText, 40)
		if ol != nl {
			fmt.Fprintf(os.Stderr, " %s-%s%s %s+%s%s",
				ANSIRed, ol, ANSIReset,
				ANSIGreen, nl, ANSIReset)
		}
		return
	}
	fmt.Fprint(os.Stderr, "\n")
	renderDiffLines(os.Stderr, diff)
}

// renderDiffLines colors a pi-format diff text ("+<n> ...", "-<n> ...",
// " <n> ...", "...") and applies word-level inverse highlighting to
// paired removed/added lines. Output is capped at 80 lines.
func renderDiffLines(w io.Writer, diff string) {
	lines := strings.Split(diff, "\n")
	if len(lines) > 80 {
		lines = append(lines[:80], fmt.Sprintf("   ... (%d more lines)", len(lines)-80))
	}
	var pendingDel string
	flushDel := func() {
		if pendingDel != "" {
			fmt.Fprintf(w, "%s%s%s\n", ANSIRed, pendingDel, ANSIReset)
			pendingDel = ""
		}
	}
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		switch line[0] {
		case '+':
			if pendingDel != "" {
				// Pair with the previous removed line for word-level highlight.
				delMarked, addMarked := markWordDiff(pendingDel, line)
				fmt.Fprintf(w, "%s%s%s\n", ANSIRed, delMarked, ANSIReset)
				fmt.Fprintf(w, "%s%s%s\n", ANSIGreen, addMarked, ANSIReset)
				pendingDel = ""
			} else {
				fmt.Fprintf(w, "%s%s%s\n", ANSIGreen, line, ANSIReset)
			}
		case '-':
			flushDel()
			pendingDel = line
		case ' ':
			flushDel()
			fmt.Fprintf(w, "%s%s%s\n", ANSIGray, line, ANSIReset)
		default:
			flushDel()
			fmt.Fprintln(w, line)
		}
	}
	flushDel()
}

// markWordDiff computes word-level LCS of two diff line bodies and returns
// them with changed words wrapped in inverse-video ANSI. Both lines carry
// their own line-number prefix ("+12 " / "-12 "), which is excluded.
func markWordDiff(delLine, addLine string) (string, string) {
	// Split off the line-number prefixes ("-12 text" → prefix + body).
	_, delBody := splitDiffLine(delLine)
	_, addBody := splitDiffLine(addLine)
	delMarked, addMarked := diffWordsMarked(delBody, addBody)
	return delLine[:len(delLine)-len(delBody)] + delMarked, addLine[:len(addLine)-len(addBody)] + addMarked
}

// splitDiffLine splits "±<n> body" into (prefix, body).
func splitDiffLine(line string) (string, string) {
	for i := 1; i < len(line); i++ {
		if line[i] == ' ' {
			return line[:i+1], line[i+1:]
		}
	}
	return line, ""
}

// diffWordsMarked marks words that differ between a and b with inverse
// video: common words plain, changed words wrapped in \x1b[7m…\x1b[0m.
func diffWordsMarked(a, b string) (string, string) {
	wa := splitWords(a)
	wb := splitWords(b)
	// LCS on words.
	n, m := len(wa), len(wb)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if wa[i] == wb[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	const invOn, invOff = "\x1b[7m", "\x1b[0m"
	var ra, rb strings.Builder
	i, j := 0, 0
	for i < n && j < m {
		if wa[i] == wb[j] {
			ra.WriteString(wa[i])
			rb.WriteString(wb[j])
			i, j = i+1, j+1
		} else if dp[i+1][j] >= dp[i][j+1] {
			ra.WriteString(invOn + wa[i] + invOff)
			i++
		} else {
			rb.WriteString(invOn + wb[j] + invOff)
			j++
		}
	}
	for i < n {
		ra.WriteString(invOn + wa[i] + invOff)
		i++
	}
	for j < m {
		rb.WriteString(invOn + wb[j] + invOff)
		j++
	}
	return ra.String(), rb.String()
}

// splitWords splits s into whitespace-delimited words (whitespace itself is
// attached to the preceding word so spacing survives highlighting).
func splitWords(s string) []string {
	var words []string
	var cur strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c == ' ' || c == '\t') && cur.Len() > 0 {
			cur.WriteByte(c)
			words = append(words, cur.String())
			cur.Reset()
		} else if c == ' ' || c == '\t' {
			// leading whitespace: attach to next word
			cur.WriteByte(c)
		} else {
			cur.WriteByte(c)
		}
	}
	if cur.Len() > 0 {
		words = append(words, cur.String())
	}
	if len(words) == 0 {
		words = []string{s}
	}
	return words
}

// displayBashOutput prints command output with a clean gutter.
// Lines are indented with a vertical bar; output is capped at 50 lines.
func displayBashOutput(output string) {
	lines := strings.Split(output, "\n")
	limit := 50
	total := len(lines)
	truncated := total > limit
	if truncated {
		lines = lines[:limit]
	}
	for _, line := range lines {
		line = strings.TrimRight(line, " \t\r")
		// Replace control characters (except tab) with a dot
		cleaned := strings.Map(func(r rune) rune {
			if r < 32 && r != '\t' {
				return '.'
			}
			return r
		}, line)
		fmt.Fprintf(os.Stderr, "%s  │%s %s\n", ANSIGray, ANSIReset, cleaned)
	}
	if truncated {
		fmt.Fprintf(os.Stderr, "%s  │%s %s... (%d lines total, showing first %d)%s\n",
			ANSIGray, ANSIReset, ANSIGray, total, limit, ANSIReset)
	}
}

// toolArgPreview returns a short preview of tool arguments.
func toolArgPreview(tu llm.ContentBlock) string {
	switch tu.Name {
	case "read":
		path, _ := tu.Input["path"].(string)
		return filepath.Base(path)
	case "write":
		path, _ := tu.Input["path"].(string)
		return filepath.Base(path)
	case "grep":
		pattern, _ := tu.Input["pattern"].(string)
		return truncDisplay(pattern, 60)
	case "find":
		pattern, _ := tu.Input["pattern"].(string)
		return truncDisplay(pattern, 40)
	case "ls":
		path, _ := tu.Input["path"].(string)
		if path == "" || path == "." {
			return "."
		}
		return filepath.Base(path)
	}
	return ""
}

func getTerminalSize() (int, int) {
	// syscall-based — no subprocess spawn on every footer
	cols, rows, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		return 0, 0
	}
	return cols, rows
}

// TruncRunes truncates a string to at most n runes (not bytes), avoiding
// cutting multi-byte UTF-8 characters (CJK, emoji) mid-sequence.
func TruncRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// TruncRunesRight keeps the last n runes of a string (rune-safe).
func TruncRunesRight(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

func formatTokens(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	if n < 10000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	if n < 1000000 {
		return fmt.Sprintf("%dk", n/1000)
	}
	if n < 10_000_000 {
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	}
	return fmt.Sprintf("%dM", n/1_000_000)
}

func formatBytes(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%dB", n)
	}
	if n < 1024*1024 {
		return fmt.Sprintf("%dK", n/1024)
	}
	return fmt.Sprintf("%dM", n/(1024*1024))
}

var thinkingTokens = map[ThinkingLevel]int{
	ThinkOff:    2048,
	ThinkLow:    4096,
	ThinkMedium: 8192,
	ThinkHigh:   16384,
	ThinkMax:    32768,
}

// validThinking is the set of accepted thinking levels (used by SetThinking).
var validThinking = map[ThinkingLevel]bool{
	ThinkOff: true, ThinkLow: true, ThinkMedium: true, ThinkHigh: true, ThinkMax: true,
}
