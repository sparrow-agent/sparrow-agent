package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
)

// This file implements the scrolling transcript region of the full-screen TUI
// (US-005, SPEC 5.1 transcript, FR-5/FR-10). The transcript owns a
// viewport.Model and an ordered list of rendered blocks (user / assistant /
// system turns). Streaming assistant text arrives as textDeltaMsg values that
// append to the current assistant block; turnEndMsg finalizes it. Content is
// re-flowed through the viewport with theme.WrapToWidth at the live width so CJK
// and emoji never split mid-rune. Tool cards are a later node (#389); this file
// leaves a clean seam (system lines) without building cards.

// blockRole distinguishes the three transcript block kinds so each renders with
// its own theme style.
type blockRole int

const (
	roleUser blockRole = iota
	roleAssistant
	roleSystem
	roleTool
	roleThought
	roleActivity
	// roleBanner is the startup logo + config splash. Its text is pre-rendered
	// (already colored, already laid out) and emitted verbatim, so reflow neither
	// wraps it nor overrides its colors with a role style.
	roleBanner
	// roleWarning is the startup [Skill warnings] block. It is styled with the
	// theme's warning color (yellow) so skill diagnostics read as actionable.
	roleWarning
)

// transcriptBlock is one rendered turn in the transcript. text is the raw
// (unstyled, unwrapped) message body; the role selects the theme style and any
// prefix applied at render time. For roleTool blocks text is unused and card
// points at the live tool card (#389); the pointer lets a later toolEndMsg /
// Ctrl+O mutate the card in place and have it re-render on the next reflow.
type transcriptBlock struct {
	role     blockRole
	text     string
	stream   *strings.Builder
	card     *toolCard
	activity *activityBlock
	expanded bool
	// midRun marks a roleUser echo recorded while a run is in flight (mid-run
	// /steer guidance), so it does not start a new prompt boundary.
	midRun bool

	rendered          string
	renderedWidth     int
	renderedStreaming bool
	renderedValid     bool
	altRendered       string
	altWidth          int
	altStreaming      bool
	altValid          bool
}

type activityBlock struct {
	thought  string
	tools    []*toolCard
	duration time.Duration

	// spilledCards / spilledThoughtLen / spilledSummary record how much of the
	// group has already been printed into native scrollback. While a group is
	// live the inline frame is height-bounded, so an expanded group with many
	// cards cannot fit it; printing the finished prefix instead of hiding it
	// behind the row cap keeps every card reachable (see spillActivity).
	// spilledThoughtLen tracks a thought that arrived late so no reasoning text
	// is lost; spilledSummary marks the summary line as printed. The summary is
	// deliberately NOT printed while the group can still grow: it carries the
	// tool counts, and a scrollback line can never be revised, so printing it
	// early froze e.g. "ran 14 shell commands" while later calls kept arriving.
	spilledCards      int
	spilledThoughtLen int
	spilledSummary    bool
	// settledBatches records batches for which ToolBatchEndEvent has arrived,
	// so a batch whose prepareToolCall failures skipped ToolExecutionStartEvent
	// (leaving count < batchSize) still settles instead of sticking in-flight.
	settledBatches map[int]bool
}

// spilled reports whether any part of the group has already gone to scrollback.
func (a *activityBlock) spilled() bool {
	return a.spilledCards > 0 || a.spilledThoughtLen > 0 || a.spilledSummary
}

func (b *transcriptBlock) invalidateRender() {
	b.renderedValid = false
	b.altValid = false
}

// displayText returns the current streaming body while a delta turn is in
// progress, or the finalized block text otherwise.
func (b transcriptBlock) displayText() string {
	if b.stream != nil {
		return b.stream.String()
	}
	return b.text
}

// transcript is the scrolling message log. It wraps a viewport.Model and keeps
// the source blocks so it can re-flow on width changes. activeAssistant indexes
// the assistant block currently receiving streaming deltas, or -1 when no turn
// is streaming.
type transcript struct {
	vp           viewport.Model
	theme        Theme
	showThinking bool
	showTools    bool

	// totalWidth is the full width the transcript may occupy (terminal columns
	// minus any chrome the model reserves). width (below) is the content width
	// the blocks actually wrap to: it equals totalWidth when the content fits, or
	// totalWidth-1 when it overflows and a scrollbar column must be held back.
	// reflow recomputes width from totalWidth on every content change, so the bar
	// column appears/disappears correctly even as a run streams in new lines.
	totalWidth int

	// width is the content width (terminal columns) the blocks wrap to. It is
	// separate from the viewport's own width so reflow measurements stay stable
	// even before the first size message.
	width int

	blocks          []transcriptBlock
	activeAssistant int
	activeActivity  int

	// follow is the stick-to-bottom intent: while true, every reflow snaps the
	// viewport to the newest line so streamed output stays visible. It is set
	// when the user submits a turn and cleared when they scroll up to read
	// history (re-armed when they scroll back to the bottom). Tracking intent
	// explicitly — rather than sampling viewport.AtBottom() inside reflow — keeps
	// auto-scroll correct across height changes (setSize resizes the viewport
	// before reflow runs, which would make an AtBottom() sample read false).
	follow bool

	// flushed is the index of the first block in blocks not yet flushed into
	// native terminal scrollback via tea.Println (inline mode only).
	// Invariant: 0 <= flushed <= len(blocks).
	flushed int
	// inlineMode skips the custom scrollbar column and flushes finalized blocks.
	inlineMode bool

	// spilledAny records that part of a still-live activity group has already
	// been written to scrollback (see spillActivity). Unlike flushed it is not a
	// block cursor: the group keeps growing in the live region. It exists so a
	// re-render can tell that a clear screen and a full replay are needed.
	spilledAny bool

	// bannerPinned holds the startup banner in the live inline region instead of
	// letting drainCommitted print it into native scrollback. The model sets it
	// while the terminal background probe (OSC 11) is still outstanding: the
	// "auto" theme resolves to dark until the reply arrives, and once the banner
	// is in scrollback it cannot be erased — a later dark→light flip would print
	// a second banner. Pinned, the banner repaints in place and lands in the
	// scrollback once, with the right palette.
	bannerPinned bool

	// cardsExpanded is the current prompt's Ctrl+O tool-output preference. New
	// tool cards created while a run is still in flight inherit it (expanded or
	// collapsed), and a new prompt resets it to collapsed.
	cardsExpanded bool
}

// newTranscript builds an empty transcript with the given theme. The viewport
// starts zero-sized; the model drives setSize from the first tea.WindowSizeMsg.
func newTranscript(theme Theme) transcript {
	vp := viewport.New()
	return transcript{
		vp:              vp,
		theme:           theme,
		showThinking:    true,
		showTools:       true,
		activeAssistant: -1,
		activeActivity:  -1,
	}
}

// reset clears all transcript blocks and resets streaming/scroll state for a
// fresh or resumed session.
func (t *transcript) reset() {
	t.blocks = nil
	t.flushed = 0
	t.spilledAny = false
	t.cardsExpanded = false
	t.activeAssistant = -1
	t.activeActivity = -1
	t.follow = true
	t.vp.GotoTop()
	t.reflow()
}

// setSize resizes the transcript's viewport and re-flows the blocks to the new
// width. A non-positive dimension is clamped to zero so the viewport never sees
// a negative extent. width is the total space available; reflow decides whether
// to spend one column on the scrollbar based on whether the content overflows.
func (t *transcript) setSize(width, height int) {
	if width < 0 {
		width = 0
	}
	if height < 0 {
		height = 0
	}
	t.totalWidth = width
	t.vp.SetHeight(height)
	t.reflow()
}

// addUser appends a user turn and closes any streaming assistant block, then
// re-flows. Submitting a prompt is an explicit action where the user always
// wants to see their new turn and the response that follows, so it re-arms
// follow: the viewport snaps to the bottom even if the user had scrolled up
// (e.g. reading the startup banner) — otherwise the streamed reply would
// accumulate off-screen and look like nothing happened. Subsequent streaming
// deltas keep the bottom via follow, which the user can pause by scrolling up.
func (t *transcript) addUser(text string) {
	t.addUserBlock(text, false)
}

// addUserMidRun records mid-run guidance (/steer) as a user echo without
// starting a new prompt: the in-flight prompt's activity and collapsible scope
// stay anchored to the original prompt.
func (t *transcript) addUserMidRun(text string) {
	t.addUserBlock(text, true)
}

func (t *transcript) addUserBlock(text string, midRun bool) {
	if !midRun {
		t.cardsExpanded = false
	}
	t.blocks = append(t.blocks, transcriptBlock{role: roleUser, text: text, midRun: midRun})
	t.activeAssistant = -1
	t.follow = true
	t.reflow()
}

// addSystem appends a system / meta notice (used for run lifecycle and other
// inline notes).
func (t *transcript) addSystem(text string) {
	t.blocks = append(t.blocks, transcriptBlock{role: roleSystem, text: text})
	t.reflow()
}

// addBanner appends a pre-rendered splash block (startup logo + config). It is
// emitted verbatim by renderBlock, so its colors and horizontal layout survive
// reflow untouched.
func (t *transcript) addBanner(text string) {
	t.blocks = append(t.blocks, transcriptBlock{role: roleBanner, text: text})
	t.reflow()
}

func (t *transcript) setShowThinking(show bool) {
	if t.showThinking == show {
		return
	}
	t.showThinking = show
	t.invalidateAll()
	t.reflow()
}

func (t *transcript) setShowTools(show bool) {
	if t.showTools == show {
		return
	}
	t.showTools = show
	t.invalidateAll()
	t.reflow()
}

func (t *transcript) setTheme(theme Theme) {
	t.theme = theme
	t.invalidateAll()
	t.reflow()
}

func (t *transcript) invalidateAll() {
	for i := range t.blocks {
		t.blocks[i].invalidateRender()
	}
}

func (t *transcript) replaceBanner(text string) {
	for i := range t.blocks {
		if t.blocks[i].role == roleBanner {
			t.blocks[i].text = text
			t.blocks[i].invalidateRender()
			return
		}
	}
}

// addWarning appends the pre-formatted [Skill warnings] startup block.
func (t *transcript) addWarning(text string) {
	t.blocks = append(t.blocks, transcriptBlock{role: roleWarning, text: text})
	t.reflow()
}

// addToolCard appends a rich tool-call card (#389) as an ordered block so it
// renders inline in the transcript. The card is held by pointer, so a later
// state change (toolEndMsg) or expand toggle (Ctrl+O) followed by reflow
// re-renders it in place.
func (t *transcript) addToolCard(c *toolCard) {
	if t.cardsExpanded {
		c.expanded = true
	}
	if t.activeActivity >= 0 && t.activeActivity < len(t.blocks) &&
		t.blocks[t.activeActivity].activity != nil {
		a := t.blocks[t.activeActivity].activity
		a.tools = insertCardInBatch(a.tools, c)
		t.reflow()
		return
	}
	t.blocks = append(t.blocks, transcriptBlock{role: roleTool, card: c})
	t.reflow()
}

// insertCardInBatch appends c to the group's cards but keeps the calls of one
// batch in source order. A parallel batch emits its start events from
// concurrent goroutines, so arrival order is arbitrary and the card rows would
// otherwise shuffle from run to run. Batches never overlap - ExecuteToolCalls
// waits for the whole batch before the loop starts the next turn - so scanning
// back over the trailing cards of c's own batch finds the insertion point.
func insertCardInBatch(tools []*toolCard, c *toolCard) []*toolCard {
	if c == nil || c.batch == 0 {
		return append(tools, c)
	}
	at := len(tools)
	for at > 0 {
		prev := tools[at-1]
		if prev == nil || prev.batch != c.batch || prev.index <= c.index {
			break
		}
		at--
	}
	if at == len(tools) {
		return append(tools, c)
	}
	tools = append(tools, nil)
	copy(tools[at+1:], tools[at:])
	tools[at] = c
	return tools
}

func (t *transcript) startActivity() {
	// A previous turn of the same run may have produced only thinking/tool calls
	// with no visible assistant text; keep extending that activity group instead
	// of emitting a second summary line. Only reuse it when it is still the last
	// block, so mid-run notices (/steer, compaction) keep their ordering.
	if t.activeActivity >= 0 && t.activeActivity == len(t.blocks)-1 &&
		t.blocks[t.activeActivity].role == roleActivity &&
		t.blocks[t.activeActivity].activity != nil {
		t.reflow()
		return
	}
	t.blocks = append(t.blocks, transcriptBlock{
		role:     roleActivity,
		activity: &activityBlock{},
	})
	t.activeActivity = len(t.blocks) - 1
	t.reflow()
}

// closeActivity ends the current activity group so it can be flushed to
// scrollback. Called when the run finishes or emits its final assistant text.
func (t *transcript) closeActivity() {
	t.activeActivity = -1
	t.reflow()
}

// addThought appends a collapsed reasoning block. The full reasoning text stays
// in the transcript and expands with Ctrl+O.
func (t *transcript) addThought(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	t.blocks = append(t.blocks, transcriptBlock{role: roleThought, text: text})
	t.reflow()
}

// appendDelta grows the current assistant block by delta, creating the block on
// the first delta of a turn. The re-flow auto-sticks to the bottom when the user
// has not scrolled up.
func (t *transcript) appendDelta(delta string) {
	if t.activeAssistant < 0 {
		t.blocks = append(t.blocks, transcriptBlock{
			role:   roleAssistant,
			stream: &strings.Builder{},
		})
		t.activeAssistant = len(t.blocks) - 1
	}
	blk := &t.blocks[t.activeAssistant]
	if blk.stream == nil {
		blk.stream = &strings.Builder{}
		blk.stream.WriteString(blk.text)
		blk.text = ""
	}
	blk.stream.WriteString(delta)
	blk.invalidateRender()
	t.reflow()
}

// finalizeTurn closes the streaming assistant block. When the final message
// carries text it becomes the block's authoritative body (covering turns that
// arrive without incremental deltas); otherwise the accumulated deltas stand.
func (t *transcript) finalizeTurn(msg agentcore.AssistantMessage) {
	text := agentcore.ContentToText(msg.Content)
	thought := thinkingFromContent(msg.Content)
	if t.activeAssistant >= 0 {
		blk := &t.blocks[t.activeAssistant]
		if text != "" {
			blk.text = text
			blk.stream = nil
		} else if blk.stream != nil {
			blk.text = blk.stream.String()
			blk.stream = nil
		}
		blk.invalidateRender()
		if thought != "" && t.activeActivity < 0 {
			index := t.activeAssistant
			t.blocks = append(t.blocks, transcriptBlock{})
			copy(t.blocks[index+1:], t.blocks[index:])
			t.blocks[index] = transcriptBlock{role: roleThought, text: thought}
			t.activeAssistant++
		}
	} else if thought != "" || text != "" {
		if thought != "" && t.activeActivity < 0 {
			t.blocks = append(t.blocks, transcriptBlock{role: roleThought, text: thought})
		}
		if text != "" {
			t.blocks = append(t.blocks, transcriptBlock{role: roleAssistant, text: text})
		}
	}
	t.activeAssistant = -1
	if strings.TrimSpace(text) != "" {
		t.activeActivity = -1
	}
	t.reflow()
}

func (t *transcript) finalizeActivity(duration time.Duration, thought string) {
	if t.activeActivity < 0 || t.activeActivity >= len(t.blocks) {
		return
	}
	activity := t.blocks[t.activeActivity].activity
	if activity == nil {
		return
	}
	if thought != "" {
		if activity.thought == "" {
			activity.thought = thought
		} else {
			activity.thought += "\n\n" + thought
		}
	}
	activity.duration += duration
	if activity.thought == "" && len(activity.tools) == 0 {
		t.blocks = append(t.blocks[:t.activeActivity], t.blocks[t.activeActivity+1:]...)
		if t.activeAssistant > t.activeActivity {
			t.activeAssistant--
		}
		t.activeActivity = -1
	}
}

func thinkingFromContent(content agentcore.ContentList) string {
	var parts []string
	for _, block := range content {
		if thought, ok := block.(agentcore.ThinkingContent); ok && strings.TrimSpace(thought.Thinking) != "" {
			parts = append(parts, thought.Thinking)
		}
	}
	return strings.Join(parts, "\n\n")
}

// update forwards a message (typically a key press or scroll) to the viewport so
// PgUp/PgDn/arrow scrolling works, then re-syncs the follow intent: scrolling up
// off the bottom pauses auto-scroll, and scrolling back to the bottom re-arms it.
func (t *transcript) update(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	t.vp, cmd = t.vp.Update(msg)
	t.follow = t.vp.AtBottom()
	return cmd
}

// toggleCollapsibles expands or collapses the collapsible blocks of the latest
// prompt that has any (normally the current prompt: the blocks after the
// latest user message). If any of them is collapsed, one Ctrl+O reveals all of
// them; once all are expanded, the next press collapses them again. Earlier
// prompts are left untouched. When the latest prompt has no collapsible blocks
// (e.g. a slash-command echo), the search falls back to the previous prompt so
// Ctrl+O is not a dead key. Activity groups themselves stay expanded; Ctrl+O
// toggles each tool card's output inside them (and standalone thought blocks).
func (t *transcript) toggleCollapsibles() bool {
	starts := t.turnStarts()
	for s := len(starts) - 1; s >= 0; s-- {
		start := starts[s]
		end := len(t.blocks)
		if s+1 < len(starts) {
			end = starts[s+1]
		}
		expand, found := t.scanCollapsibles(start, end)
		if !found {
			if t.hasVisibleActivityThought(start, end) {
				return false
			}
			continue
		}
		t.applyCollapsibles(start, end, expand)
		// Only the current prompt's own toggle updates the sticky preference
		// for cards that arrive later; a fallback into an earlier prompt must
		// not change what the new prompt inherits.
		if s == len(starts)-1 {
			t.cardsExpanded = expand
		}
		// What a spilled prefix would show has changed, so it has to render
		// again from the top (the caller clears the screen and replays).
		t.resetSpill()
		t.reflow()
		return true
	}
	return false
}

// toggleAllCollapsibles expands or collapses every visible collapsible block
// across the whole transcript, allowing inline scrollback users to reach tool
// outputs from earlier prompts.
func (t *transcript) toggleAllCollapsibles() bool {
	expand, found := t.scanCollapsibles(0, len(t.blocks))
	if !found {
		return false
	}
	t.applyCollapsibles(0, len(t.blocks), expand)
	t.cardsExpanded = expand
	t.resetSpill()
	t.reflow()
	return true
}

// hasVisibleActivityThought reports whether [start, end) contains an activity
// group with visible reasoning text. Activity thoughts stay expanded and are
// not toggled by Ctrl+O, so their presence prevents Ctrl+O from silently
// falling back and toggling an earlier prompt's tool cards.
func (t *transcript) hasVisibleActivityThought(start, end int) bool {
	if !t.showThinking {
		return false
	}
	for i := start; i < end; i++ {
		if t.blocks[i].role == roleActivity && t.blocks[i].activity != nil &&
			strings.TrimSpace(t.blocks[i].activity.thought) != "" {
			return true
		}
	}
	return false
}

// scanCollapsibles reports whether blocks [start, end) contain any collapsible
// content and, if so, whether any of it is currently collapsed (so a toggle
// should expand rather than collapse).
func (t *transcript) scanCollapsibles(start, end int) (expand, found bool) {
	for i := start; i < end; i++ {
		switch t.blocks[i].role {
		case roleActivity:
			a := t.blocks[i].activity
			if a == nil || !t.showTools ||
				activitySummary(a, t.showThinking, t.showTools) == "" {
				continue
			}
			for _, card := range a.tools {
				if card == nil || !card.hasOutput() {
					continue
				}
				found = true
				if !card.expanded {
					expand = true
				}
			}
		case roleTool:
			if !t.showTools || t.blocks[i].card == nil || !t.blocks[i].card.hasOutput() {
				continue
			}
			found = true
			if !t.blocks[i].card.expanded {
				expand = true
			}
		case roleThought:
			if !t.showThinking {
				continue
			}
			found = true
			if !t.blocks[i].expanded {
				expand = true
			}
		}
	}
	return expand, found
}

// applyCollapsibles sets every visible collapsible block in [start, end) to
// expand.
func (t *transcript) applyCollapsibles(start, end int, expand bool) {
	for i := start; i < end; i++ {
		switch t.blocks[i].role {
		case roleActivity:
			if t.blocks[i].activity != nil && t.showTools {
				for _, card := range t.blocks[i].activity.tools {
					if card != nil {
						card.expanded = expand
					}
				}
			}
		case roleTool:
			if t.showTools && t.blocks[i].card != nil {
				t.blocks[i].card.expanded = expand
			}
		case roleThought:
			if !t.showThinking {
				continue
			}
			t.blocks[i].expanded = expand
			t.blocks[i].invalidateRender()
		}
	}
}

// turnStarts returns the block index where each user-prompt segment begins:
// 0 (blocks before any user message) followed by the index after every
// prompt-boundary roleUser block. Mid-run /steer echoes are skipped so they do
// not split the in-flight prompt.
func (t *transcript) turnStarts() []int {
	starts := []int{0}
	for i := range t.blocks {
		if t.blocks[i].role == roleUser && !t.blocks[i].midRun {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// toggleAtRow toggles the collapsible block whose header or summary occupies
// the given visible transcript row. It is used by mouse clicks and maps the
// viewport row back through the current scroll offset.
func (t *transcript) toggleAtRow(row int) bool {
	if row < 0 || row >= t.vp.Height() {
		return false
	}
	target := t.vp.YOffset() + row
	line := 0
	for i := range t.blocks {
		// Render the way the live frame does (unspilled remainder for activity
		// groups) so the row math matches what the user is pointing at.
		var rendered string
		if i >= t.flushed {
			rendered = t.renderBlockLive(i)
		} else {
			rendered = t.renderBlock(t.blocks[i], i == t.activeAssistant)
		}
		// renderAll inserts one newline before every block after the first.
		// The line count of the preceding block already accounts for that
		// transition; only a user block's additional blank line advances the
		// next header by one more row.
		if i > 0 && t.blocks[i].role == roleUser {
			line++
		}
		if rendered != "" && target >= line {
			if t.blocks[i].role == roleActivity && target < line+strings.Count(rendered, "\n")+1 {
				return t.toggleActivityRow(i, target-line)
			}
			if target == line {
				return t.toggleBlock(i)
			}
		}
		line += strings.Count(rendered, "\n") + 1
		if target < line {
			return false
		}
	}
	return false
}

// toggleActivityRow toggles an activity summary or one of its nested tool-card
// headers. offset is the rendered row relative to the activity's first row.
func (t *transcript) toggleActivityRow(index, offset int) bool {
	activity := t.blocks[index].activity
	if activity == nil {
		return false
	}
	if offset == 0 {
		return t.toggleBlock(index)
	}

	// renderActivity joins the summary, optional thought, and tool cards with a
	// blank line ("\n\n"), so each following part starts two rows after the
	// previous part's final row.
	row := strings.Count(t.renderMarked("✻", t.theme.Spinner, t.theme.System, activitySummary(activity, t.showThinking, t.showTools), false), "\n") + 2
	if t.showThinking && strings.TrimSpace(activity.thought) != "" {
		thought := t.renderMarked(" ", t.theme.Spinner, t.theme.System, activity.thought, false)
		row += strings.Count(thought, "\n") + 2
	}
	if !t.showTools {
		return false
	}
	inFlight := activity.inFlightBatches()
	for _, run := range cardRuns(activity.tools) {
		cards := make([]*toolCard, 0, len(run.cards))
		for _, c := range run.cards {
			if c != nil {
				cards = append(cards, c)
			}
		}
		if len(cards) == 0 {
			continue
		}
		live := false
		if b := cards[0].batch; b != 0 {
			live = inFlight[b]
		}
		merge := len(cards) > 1 && !runWarns(cards) && (live || !runExpanded(cards))
		if merge {
			if offset == row {
				// While the batch is live it is forced-collapsed regardless of
				// card.expanded, so toggling based on runExpanded would flip
				// an already-expanded preference off with no visible change.
				if live {
					return false
				}
				expand := !runExpanded(cards)
				for _, c := range cards {
					c.expanded = expand
				}
				if t.inCurrentTurn(index) {
					t.cardsExpanded = expand
				}
				t.resetSpill()
				t.reflow()
				return true
			}
			rendered := renderMergedRun(cards, t.theme, t.width)
			row += strings.Count(rendered, "\n") + 2
			continue
		}
		for _, card := range cards {
			renderedCard := card
			if live && card.expanded {
				clone := *card
				clone.expanded = false
				renderedCard = &clone
			}
			if offset == row {
				card.expanded = !card.expanded
				if t.inCurrentTurn(index) {
					t.cardsExpanded = card.expanded
				}
				t.resetSpill()
				t.reflow()
				return true
			}
			rendered := renderedCard.render(t.theme, t.width)
			if rendered != "" {
				row += strings.Count(rendered, "\n") + 2
			}
		}
	}
	return false
}

func (t *transcript) inCurrentTurn(index int) bool {
	starts := t.turnStarts()
	return len(starts) > 0 && index >= starts[len(starts)-1]
}

func (t *transcript) toggleBlock(index int) bool {
	switch t.blocks[index].role {
	case roleActivity:
		a := t.blocks[index].activity
		if a == nil || !t.showTools {
			return false
		}
		found := false
		expand := false
		for _, card := range a.tools {
			if card != nil && card.hasOutput() {
				found = true
				if !card.expanded {
					expand = true
				}
			}
		}
		if !found {
			return false
		}
		for _, card := range a.tools {
			if card != nil {
				card.expanded = expand
			}
		}
		if t.inCurrentTurn(index) {
			t.cardsExpanded = expand
		}
	case roleTool:
		if t.blocks[index].card == nil {
			return false
		}
		t.blocks[index].card.expanded = !t.blocks[index].card.expanded
		if t.inCurrentTurn(index) {
			t.cardsExpanded = t.blocks[index].card.expanded
		}
	case roleThought:
		t.blocks[index].expanded = !t.blocks[index].expanded
		t.blocks[index].invalidateRender()
	default:
		return false
	}
	t.resetSpill()
	t.reflow()
	return true
}

// scrollToRow positions the viewport so the scrollbar thumb aligns with the
// given viewport row y (0-based). It is the inverse of the thumb-position math
// in scrollbar(): pressing or dragging on row y maps that row to the matching
// scroll offset, so clicking the gutter jumps there and dragging the thumb
// tracks the cursor. It is a no-op when the content fits (nothing to scroll).
func (t *transcript) scrollToRow(y int) {
	h := t.vp.Height()
	if h <= 0 {
		return
	}
	total := t.vp.TotalLineCount()
	if total <= h {
		return
	}
	thumb := h * h / total
	if thumb < 2 {
		thumb = 2
	}
	if thumb > h {
		thumb = h
	}
	span := h - thumb // rows the thumb top can occupy
	if span <= 0 {
		return
	}
	// Center the grab on the thumb: aim its top at y minus half its body so the
	// cursor sits roughly mid-thumb, then clamp into the track.
	top := y - thumb/2
	if top < 0 {
		top = 0
	}
	if top > span {
		top = span
	}
	maxOff := total - h
	t.vp.SetYOffset(top * maxOff / span)
	t.follow = t.vp.AtBottom()
}

// viewportHeight reports the number of visible transcript rows, so the model can
// tell whether a mouse Y falls within the scrollable region.
func (t transcript) viewportHeight() int { return t.vp.Height() }

// overflowing reports whether the transcript has more content than fits in the
// viewport, i.e. there is history to scroll. relayout uses this to reserve the
// scrollbar column only when scrolling is possible, and view uses it to decide
// whether to attach the thumb at all.
func (t transcript) overflowing() bool {
	return t.vp.Height() > 0 && t.vp.TotalLineCount() > t.vp.Height()
}

// view renders the current visible slice of the transcript. When the content
// overflows the viewport a one-column vertical scrollbar is drawn down the right
// edge (FR-10): each viewport row is normalized to exactly the content width
// before the scrollbar cell is appended, so the bar sits flush against the
// terminal's right edge and a dangling SGR from Markdown rendering can never
// bleed into (and hide) the bar column. When everything fits there is nothing to
// scroll, so no bar is drawn and the viewport uses the full width (relayout
// releases the reserved column in that case).
func (t transcript) view() string {
	if !t.overflowing() {
		return t.vp.View()
	}

	bar := strings.Split(t.scrollbar(), "\n")
	body := strings.Split(t.vp.View(), "\n")

	// Fit every body line to exactly t.width columns (ANSI-aware pad/truncate),
	// terminating any open style so the bar cell renders on a clean slate.
	fit := lipgloss.NewStyle().Width(t.width).MaxWidth(t.width)

	var b strings.Builder
	for i := 0; i < len(bar); i++ {
		if i > 0 {
			b.WriteByte('\n')
		}
		line := ""
		if i < len(body) {
			line = body[i]
		}
		if t.width > 0 {
			b.WriteString(fit.Render(line))
		}
		b.WriteString(bar[i])
	}
	return b.String()
}

// scrollbar renders the one-column vertical scrollbar the height of the
// viewport. A proportional thumb marks the visible window and its position marks
// the scroll offset, so scrolling up through history moves the thumb; the
// remaining rows draw a thin groove (│). The thumb is drawn as a capsule like
// the macOS system scrollbar: a lower-half block ▄ caps the top and an upper-half
// block ▀ caps the bottom (their filled halves sit on the inner edges so the
// outer ends taper to rounded), with the full block █ filling the body rows
// between the caps. The thumb is never shorter than three rows, so the capsule
// always shows a body between its two rounded caps rather than collapsing to a
// flat blob. When the content fits (no overflow) the capsule fills the full
// height.
func (t transcript) scrollbar() string {
	h := t.vp.Height()
	if h <= 0 {
		return ""
	}
	total := t.vp.TotalLineCount()
	thumb := h
	pos := 0
	if total > h {
		thumb = h * h / total
		// Keep the capsule shape (rounded cap + body + rounded cap) by never
		// letting the thumb shrink below three rows; clamp down to the viewport
		// height when it is shorter than that.
		if thumb < 3 {
			thumb = 3
		}
		if thumb > h {
			thumb = h
		}
		maxOff := total - h
		off := t.vp.YOffset()
		if off > maxOff {
			off = maxOff
		}
		if maxOff > 0 {
			pos = off * (h - thumb) / maxOff
		}
	}
	var b strings.Builder
	for i := 0; i < h; i++ {
		if i > 0 {
			b.WriteByte('\n')
		}
		switch {
		case i < pos || i >= pos+thumb:
			b.WriteString(t.theme.ScrollTrack.Render("│"))
		case thumb >= 2 && i == pos:
			b.WriteString(t.theme.ScrollThumb.Render("▄"))
		case thumb >= 2 && i == pos+thumb-1:
			b.WriteString(t.theme.ScrollThumb.Render("▀"))
		default:
			b.WriteString(t.theme.ScrollThumb.Render("█"))
		}
	}
	return b.String()
}

// reflow re-renders every block to the current width and pushes the joined
// content into the viewport. When the follow intent is set it snaps to the
// bottom so new content auto-scrolls; otherwise the offset is preserved so
// reading history is not interrupted. follow is tracked in update/scrollToRow
// (user scroll) and addUser (new turn) rather than sampled here, because setSize
// resizes the viewport before reflow runs and an AtBottom() sample would misread.
//
// Width is decided here rather than in setSize so it stays correct as a run
// streams in new lines (which reach reflow via appendDelta/finalizeTurn, not
// setSize): the blocks are first laid out at the full width, and only if that
// overflows the viewport is one column handed back to the scrollbar and the
// blocks re-laid at totalWidth-1. When the content fits, the transcript keeps
// the full width and view() draws no bar.
func (t *transcript) reflow() {
	t.width = t.totalWidth
	t.vp.SetWidth(t.width)
	t.vp.SetContent(t.renderAll())

	// A narrower width never reduces the line count, so if the full-width layout
	// already overflows it still overflows at totalWidth-1: reserve the scrollbar
	// column and re-lay the blocks so the body never sits under the bar.
	if !t.inlineMode && t.totalWidth > 0 && t.vp.TotalLineCount() > t.vp.Height() {
		t.width = t.totalWidth - 1
		t.vp.SetWidth(t.width)
		t.vp.SetContent(t.renderAll())
	}

	if t.follow {
		t.vp.GotoBottom()
	}
}

// renderAll joins every block, rendered to the current content width, into the
// transcript body string. Every block is separated by a blank line so each
// section (prompt, reply, tool card, meta notice, recap) reads as its own
// paragraph rather than running together.
func (t *transcript) renderAll() string {
	var b strings.Builder
	for i := range t.blocks {
		if i > 0 {
			b.WriteByte('\n')
			if t.blocks[i].role == roleUser {
				b.WriteByte('\n')
			}
		}
		b.WriteString(t.renderBlockCached(i))
	}
	return b.String()
}

// renderBlockCached renders one block, reusing the cached result when its
// content, width, and streaming state are unchanged. Keeping two slots avoids
// cache thrashing when reflow tries totalWidth and totalWidth-1 in one frame.
func (t *transcript) renderBlockCached(index int) string {
	blk := &t.blocks[index]
	streaming := index == t.activeAssistant
	// Collapsible blocks mutate through shared pointers or flags, so render them
	// fresh rather than tracking every nested state change in the text cache.
	if blk.role == roleTool || blk.role == roleActivity || blk.role == roleThought {
		return t.renderBlock(*blk, streaming)
	}
	if blk.renderedValid && blk.renderedWidth == t.width && blk.renderedStreaming == streaming {
		return blk.rendered
	}
	if blk.altValid && blk.altWidth == t.width && blk.altStreaming == streaming {
		return blk.altRendered
	}
	rendered := t.renderBlock(*blk, streaming)
	if blk.renderedValid {
		blk.altRendered = blk.rendered
		blk.altWidth = blk.renderedWidth
		blk.altStreaming = blk.renderedStreaming
		blk.altValid = true
	}
	blk.rendered = rendered
	blk.renderedWidth = t.width
	blk.renderedStreaming = streaming
	blk.renderedValid = true
	return rendered
}

// renderBlock wraps a block's text to the content width and applies the role's
// theme style and leading section marker. Wrapping happens on the raw text
// (measured in display columns via WrapToWidth) before styling so ANSI escapes
// never confuse the width math and no double-width rune is split. A finalized
// assistant block is rendered as Markdown (fix #3, mirroring the REPL's
// turn-end render); the still-streaming block (streaming==true) stays plain text
// because Markdown can only be laid out once the whole block is known.
func (t transcript) renderBlock(blk transcriptBlock, streaming bool) string {
	if blk.role == roleTool && blk.card != nil {
		if !t.showTools {
			return ""
		}
		return blk.card.render(t.theme, t.width)
	}
	if blk.role == roleActivity && blk.activity != nil {
		return t.renderActivity(blk.activity)
	}
	switch blk.role {
	case roleBanner:
		return blk.text
	case roleUser:
		return t.renderMarked("❯", t.theme.Accent, t.theme.User, blk.text, false)
	case roleSystem:
		icon, iconStyle, bodyStyle := t.systemMarker(blk.text)
		return t.renderMarked(icon, iconStyle, bodyStyle, blk.text, false)
	case roleWarning:
		return t.renderMarked("!", t.theme.Warn, t.theme.Warn, blk.text, false)
	case roleThought:
		if !t.showThinking {
			return ""
		}
		return t.renderThought(blk)
	default:
		text := blk.displayText()
		if streaming {
			return t.renderMarked("●", t.theme.Success, t.theme.Assistant, text, false)
		}
		return t.renderMarked("●", t.theme.Success, t.theme.Assistant, text, true)
	}
}

// renderActivity renders an activity group in full. Groups are always
// expanded: the summary line, any thought, and every tool card's header stay
// visible, while each card's output toggles independently with Ctrl+O. The
// whole group is rendered here for width reflows and full replays; the live
// inline frame renders only the unspilled remainder (renderActivityRemainder).
// Full renders keep the summary above the cards, which is the order a group
// that never spilled is printed in.
func (t transcript) renderActivity(activity *activityBlock) string {
	summary := activitySummary(activity, t.showThinking, t.showTools)
	if summary == "" {
		return ""
	}
	parts := t.activitySummaryParts(activity)
	parts = append(parts, t.activityThoughtParts(activity, 0)...)
	parts = append(parts, t.renderActivityCards(activity, 0)...)
	return strings.Join(parts, "\n\n")
}

// activitySummaryParts renders the group's summary line ("ran N shell
// commands") as a marked paragraph, when there is anything to summarize.
func (t transcript) activitySummaryParts(activity *activityBlock) []string {
	summary := activitySummary(activity, t.showThinking, t.showTools)
	if summary == "" {
		return nil
	}
	return []string{t.renderMarked("✻", t.theme.Spinner, t.theme.System, summary, false)}
}

// activityThoughtParts renders the group's reasoning body as a marked
// paragraph, starting at byte offset from so a head that was already printed
// can render only the thought text that arrived afterwards.
func (t transcript) activityThoughtParts(activity *activityBlock, from int) []string {
	if !t.showThinking || from >= len(activity.thought) {
		return nil
	}
	rest := strings.TrimSpace(activity.thought[from:])
	if rest == "" {
		return nil
	}
	return []string{t.renderMarked(" ", t.theme.Spinner, t.theme.System, rest, false)}
}

// cardRun is one rendered unit of an activity group's cards: a single card, or
// a run of consecutive same-batch, same-tool calls that share one row. start is
// the card index the run begins at, which is the unit the spill cursor advances
// by: a merged row is printed once for the whole run, so the cursor has to move
// past all of its cards.
type cardRun struct {
	start int
	cards []*toolCard
}

// end reports the card index just past the run.
func (r cardRun) end() int { return r.start + len(r.cards) }

// batch reports the batch the run came from, or 0 when it carries no batch
// information (a hand-built card, or a call that no true batch dispatched).
func (r cardRun) batch() int {
	for _, c := range r.cards {
		if c != nil {
			return c.batch
		}
	}
	return 0
}

// running reports whether any call of the run is still executing.
func (r cardRun) running() bool {
	for _, c := range r.cards {
		if c != nil && c.state == cardRunning {
			return true
		}
	}
	return false
}

// cardRuns groups the group's cards into rendered runs. Consecutive cards that
// one batch dispatched to the same tool merge into a single run, so a
// fourteen-call parallel bash batch is one "bash × 14" row instead of fourteen
// rows; a card with no batch information always stands alone, so look-alike
// calls from different turns are never merged together.
func cardRuns(tools []*toolCard) []cardRun {
	runs := make([]cardRun, 0, len(tools))
	for i := 0; i < len(tools); {
		card := tools[i]
		j := i + 1
		if card != nil && card.batch != 0 {
			for j < len(tools) {
				next := tools[j]
				if next == nil || next.batch != card.batch || !strings.EqualFold(next.name, card.name) {
					break
				}
				j++
			}
		}
		runs = append(runs, cardRun{start: i, cards: tools[i:j]})
		i = j
	}
	return runs
}

// markBatchSettled records that all calls of batchID have finished executing.
func (t *transcript) markBatchSettled(batchID int) {
	if batchID == 0 {
		return
	}
	var target *activityBlock
	if t.activeActivity >= 0 && t.activeActivity < len(t.blocks) &&
		t.blocks[t.activeActivity].activity != nil {
		target = t.blocks[t.activeActivity].activity
	} else {
		for i := len(t.blocks) - 1; i >= 0; i-- {
			a := t.blocks[i].activity
			if a == nil {
				continue
			}
			for _, c := range a.tools {
				if c != nil && c.batch == batchID {
					target = a
					break
				}
			}
			if target != nil {
				break
			}
		}
	}
	if target == nil {
		return
	}
	if target.settledBatches == nil {
		target.settledBatches = make(map[int]bool)
	}
	target.settledBatches[batchID] = true
}

// inFlightBatches reports the batches of this group that are still in flight:
// at least one of their calls is executing, or fewer than batchSize starts have
// arrived and ToolBatchEndEvent has not yet settled the batch. Keeping the
// count < size guard until settlement prevents a fast high-index call from
// spilling before a slower low-index sibling inserts ahead of it, while
// settledBatches ensures prepareToolCall failures (which emit no start event)
// never leave a batch stuck in-flight.
func (a *activityBlock) inFlightBatches() map[int]bool {
	type progress struct {
		count   int
		size    int
		running bool
	}
	seen := map[int]*progress{}
	for _, card := range a.tools {
		if card == nil || card.batch == 0 {
			continue
		}
		p := seen[card.batch]
		if p == nil {
			p = &progress{}
			seen[card.batch] = p
		}
		p.count++
		if card.batchSize > p.size {
			p.size = card.batchSize
		}
		if card.state == cardRunning {
			p.running = true
		}
	}
	inFlight := make(map[int]bool, len(seen))
	for id, p := range seen {
		if p.running || (!a.settledBatches[id] && p.size > 0 && p.count < p.size) {
			inFlight[id] = true
		}
	}
	return inFlight
}

// renderRun renders one run for the live transcript: several look-alike calls
// of a settled batch collapse into a single "bash × N" row (renderMergedRun),
// while a single call, a run containing a failure, and an expanded run render
// card by card. While the run's batch is still in flight it collapses whatever
// the Ctrl+O preference says, and the bodies of its finished calls are deferred
// until the batch completes: rendering them now is what pushed a many-call
// parallel batch past the height-bounded live frame, and they cannot move to
// scrollback yet because the batch's rows are not settled.
func (t transcript) renderRun(run cardRun, inFlight map[int]bool) []string {
	cards := make([]*toolCard, 0, len(run.cards))
	for _, c := range run.cards {
		if c != nil {
			cards = append(cards, c)
		}
	}
	if len(cards) == 0 {
		return nil
	}
	live := false
	if b := cards[0].batch; b != 0 {
		live = inFlight[b]
	}
	merge := len(cards) > 1 && !runWarns(cards) && (live || !runExpanded(cards))
	if merge {
		return []string{renderMergedRun(cards, t.theme, t.width)}
	}
	parts := make([]string, 0, len(cards))
	for _, card := range cards {
		rendered := card
		if live && card.expanded {
			// Suppress only the body: the card's own state stays untouched so
			// Ctrl+O keeps its meaning once the batch settles.
			clone := *card
			clone.expanded = false
			rendered = &clone
		}
		if s := rendered.render(t.theme, t.width); s != "" {
			parts = append(parts, s)
		}
	}
	return parts
}

// runExpanded reports whether any call of the run is expanded, which is what
// keeps the run card-by-card instead of collapsed into one row.
func runExpanded(cards []*toolCard) bool {
	for _, c := range cards {
		if c != nil && (c.expanded || c.alwaysExpanded()) {
			return true
		}
	}
	return false
}

// runWarns reports whether any call of the run failed. A failed call keeps its
// own row and its error line, so a run with a failure is never merged.
func runWarns(cards []*toolCard) bool {
	for _, c := range cards {
		if c != nil && c.state == cardWarn {
			return true
		}
	}
	return false
}

// renderActivityCards renders the group's cards from card index from onward, one
// run at a time. from is always a run boundary: the spill cursor only ever moves
// past a whole run.
func (t transcript) renderActivityCards(activity *activityBlock, from int) []string {
	if !t.showTools {
		return nil
	}
	inFlight := activity.inFlightBatches()
	var parts []string
	for _, run := range cardRuns(activity.tools) {
		if run.end() <= from {
			continue
		}
		parts = append(parts, t.renderRun(run, inFlight)...)
	}
	return parts
}

// renderActivityRemainder renders only the part of an activity group that has
// not been printed to scrollback yet. A group that has spilled nothing renders
// exactly like the full group (summary, thought, cards); once its finished
// prefix is in scrollback the remainder is the outstanding thought, the runs
// past spilledCards (see renderRun), and - until the group closes and
// flushActivity prints it - the summary line, which stays live so its tool
// counts keep counting the calls that arrive while the group grows.
func (t transcript) renderActivityRemainder(activity *activityBlock) string {
	if !activity.spilled() {
		return t.renderActivity(activity)
	}
	var parts []string
	parts = append(parts, t.activityThoughtParts(activity, activity.spilledThoughtLen)...)
	parts = append(parts, t.renderActivityCards(activity, activity.spilledCards)...)
	if !activity.spilledSummary {
		parts = append(parts, t.activitySummaryParts(activity)...)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n\n")
}

// spillActivity prints the part of a still-growing group that is finished - the
// outstanding thought body and the contiguous prefix of finished cards -
// recording how far it got so the live frame renders only the remainder. A
// still-running card stops the prefix: its header icon and output are still
// changing, so it must stay live. The summary line is never spilled here: it
// carries the group's tool counts and would be frozen at whatever it happened
// to say. It is printed once by flushActivity when the group closes.
// Returns the chunk to write to scrollback, empty when nothing new was due.
func (t transcript) spillActivity(activity *activityBlock) string {
	if activity == nil {
		return ""
	}
	var parts []string
	thoughtParts := t.activityThoughtParts(activity, activity.spilledThoughtLen)
	if len(thoughtParts) > 0 {
		parts = append(parts, thoughtParts...)
		activity.spilledThoughtLen = len(activity.thought)
	}
	parts = append(parts, t.spillActivityCards(activity, false)...)
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n\n")
}

// flushActivity prints what a closed group still owes to scrollback: if
// nothing has spilled yet it keeps summary above thought and cards; once live
// overflow has already spilled earlier content, remaining thought and cards go
// first and the closing summary follows them. spilledSummary is only marked
// true when a non-empty summary was emitted.
func (t transcript) flushActivity(activity *activityBlock) string {
	if activity == nil {
		return ""
	}
	var parts []string
	alreadySpilled := activity.spilled()
	thoughtParts := t.activityThoughtParts(activity, activity.spilledThoughtLen)
	if !alreadySpilled {
		summaryParts := t.activitySummaryParts(activity)
		if len(summaryParts) > 0 {
			parts = append(parts, summaryParts...)
			activity.spilledSummary = true
		}
		if len(thoughtParts) > 0 {
			parts = append(parts, thoughtParts...)
			activity.spilledThoughtLen = len(activity.thought)
		}
		parts = append(parts, t.spillActivityCards(activity, true)...)
	} else {
		if len(thoughtParts) > 0 {
			parts = append(parts, thoughtParts...)
			activity.spilledThoughtLen = len(activity.thought)
		}
		parts = append(parts, t.spillActivityCards(activity, true)...)
		if !activity.spilledSummary {
			summaryParts := t.activitySummaryParts(activity)
			if len(summaryParts) > 0 {
				parts = append(parts, summaryParts...)
				activity.spilledSummary = true
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n\n")
}

// spillActivityCards prints the runs of the group that are settled enough to
// become scrollback and advances the cursor past them. A run is settled when
// nothing in it is running and, for a call that came from a batch, when the
// whole batch has arrived and finished: a card's final rows (merged into a
// "× N" row or expanded per call) are only decided once its batch is complete,
// and a scrollback line can never be revised. Because ExecuteToolCalls never
// overlaps batches, stopping at the first unsettled run stops everything after
// it too. force prints whatever is left regardless of stability, which is only
// safe once the group has closed and can no longer grow.
func (t transcript) spillActivityCards(activity *activityBlock, force bool) []string {
	if !t.showTools {
		return nil
	}
	var inFlight map[int]bool
	if !force {
		inFlight = activity.inFlightBatches()
	}
	var parts []string
	for _, run := range cardRuns(activity.tools) {
		if run.end() <= activity.spilledCards {
			continue
		}
		if !force {
			if b := run.batch(); b != 0 {
				if inFlight[b] {
					break
				}
			} else if run.running() {
				break
			}
		}
		parts = append(parts, t.renderRun(run, inFlight)...)
		activity.spilledCards = run.end()
	}
	return parts
}

// hasUnflushedActivity reports whether the live inline region holds an activity
// group: either the still-growing group of the current run or one kept live by a
// still-running card. Only those can be spilled to make room, so a cheaper check
// gates the spill on every update.
func (t transcript) hasUnflushedActivity() bool {
	for i := t.flushed; i < len(t.blocks); i++ {
		if t.blocks[i].role == roleActivity && t.blocks[i].activity != nil {
			return true
		}
	}
	return false
}

// spillLiveOverflow makes room in the height-bounded live frame by printing the
// finished prefix of the live activity group into scrollback, but only when the
// live region would otherwise be clipped to its bottom budget rows. Trimming
// from the top there would silently hide the group's summary line and every
// card but the last few — the exact symptom an expanded group with many cards
// hits — so the overflow is printed instead. It returns the chunk to write to
// scrollback (empty when nothing needed to move).
func (t *transcript) spillLiveOverflow(budget int) string {
	t.width = t.totalWidth
	if budget <= 0 {
		return ""
	}
	if countRows(t.liveContent()) <= budget {
		return ""
	}
	// Walk the unflushed blocks and spill live activity groups until the
	// remainder fits. Only the activity group can release rows this way: every
	// other unflushed block is a finalized one the drain already emitted, or a
	// streaming reply, which has no stable prefix to print.
	var parts []string
	for i := t.flushed; i < len(t.blocks); i++ {
		blk := t.blocks[i]
		if blk.role != roleActivity || blk.activity == nil {
			continue
		}
		var chunk string
		if !t.blockMutable(i) {
			chunk = t.flushActivity(blk.activity)
		} else {
			chunk = t.spillActivity(blk.activity)
		}
		if chunk != "" {
			parts = append(parts, chunk)
		}
		if countRows(t.liveContent()) <= budget {
			break
		}
	}
	if len(parts) == 0 {
		return ""
	}
	t.spilledAny = true
	return hardwrapInlineLines(strings.Join(parts, "\n\n"), t.width) + "\n"
}

// countRows reports how many terminal rows s occupies.
func countRows(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// hasPrinted reports whether any transcript content already sits in terminal
// scrollback — either finalized blocks or a spilled activity prefix. A re-render
// then needs a clear screen and a full replay.
func (t transcript) hasPrinted() bool {
	return t.flushed > 0 || t.spilledAny
}

// resetSpill drops the per-group "already printed" bookkeeping so spilled
// activity groups render in full again. Expanding or collapsing changes what
// those printed rows should show, so the prefix is invalidated (spilledAny stays
// set: the stale rows are still on screen until the caller clears and replays).
func (t *transcript) resetSpill() {
	for i := range t.blocks {
		if a := t.blocks[i].activity; a != nil {
			a.spilledSummary = false
			a.spilledCards = 0
			a.spilledThoughtLen = 0
		}
	}
}

// resetFlush rewinds the scrollback bookkeeping so every block renders in full
// again: the finalized-block cursor and any spilled activity prefixes. Callers
// pair it with a clear screen and replay the whole transcript from the top.
func (t *transcript) resetFlush() {
	t.flushed = 0
	t.spilledAny = false
	t.resetSpill()
}

func activitySummary(activity *activityBlock, showThinking, showTools bool) string {
	var parts []string
	if showThinking && activity.thought != "" {
		parts = append(parts, "Thought for "+formatThoughtDuration(activity.duration))
	}
	shells, other := 0, 0
	if showTools {
		for _, card := range activity.tools {
			if isShellTool(card.name) {
				shells++
			} else {
				other++
			}
		}
	}
	if shells > 0 {
		parts = append(parts, fmt.Sprintf("ran %d shell command%s", shells, pluralSuffix(shells)))
	}
	if other > 0 {
		parts = append(parts, fmt.Sprintf("ran %d tool%s", other, pluralSuffix(other)))
	}
	return strings.Join(parts, ", ")
}

func formatThoughtDuration(duration time.Duration) string {
	seconds := int(duration.Round(time.Second) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return fmt.Sprintf("%ds", seconds)
}

func pluralSuffix(count int) string {
	if count == 1 {
		return ""
	}
	return "s"
}

func isShellTool(name string) bool {
	switch strings.ToLower(name) {
	case "bash", "bash_output", "kill_bash", "shell":
		return true
	default:
		return false
	}
}

func (t transcript) renderThought(blk transcriptBlock) string {
	text := strings.TrimSpace(blk.text)
	if !blk.expanded {
		lines := strings.Split(text, "\n")
		text = strings.TrimSpace(lines[0])
		if len(lines) > 1 {
			text += " …"
		}
	}
	return t.renderMarked("✻", t.theme.Spinner, t.theme.System, text, false)
}

func (t transcript) renderMarked(icon string, iconStyle, bodyStyle lipgloss.Style, text string, markdown bool) string {
	prefix := icon + " "
	gutter := ui.Width(prefix)
	if t.width > 0 && t.width <= gutter {
		if markdown {
			return renderMarkdown(text, t.width)
		}
		return bodyStyle.Render(WrapToWidth(text, t.width))
	}
	bodyWidth := t.width - gutter
	if t.width == 0 {
		bodyWidth = 0
	}
	var body string
	if markdown {
		body = renderMarkdown(text, bodyWidth)
	} else {
		body = bodyStyle.Render(WrapToWidth(text, bodyWidth))
	}
	if body == "" {
		return iconStyle.Render(icon)
	}
	lines := strings.Split(body, "\n")
	var b strings.Builder
	b.WriteString(iconStyle.Render(icon))
	b.WriteByte(' ')
	b.WriteString(lines[0])
	cont := strings.Repeat(" ", gutter)
	for _, line := range lines[1:] {
		b.WriteByte('\n')
		b.WriteString(cont)
		b.WriteString(line)
	}
	return b.String()
}

func (t transcript) systemMarker(text string) (string, lipgloss.Style, lipgloss.Style) {
	lower := strings.ToLower(strings.TrimSpace(text))
	switch {
	case strings.HasPrefix(lower, "error:"),
		strings.HasPrefix(lower, "run ended:"),
		strings.HasPrefix(lower, "cannot "),
		strings.Contains(lower, "failed:"):
		return "✗", t.theme.Error, t.theme.Error
	case strings.HasPrefix(lower, "recap:"), strings.HasPrefix(lower, "note:"):
		return "※", t.theme.Warn, t.theme.System
	case strings.HasPrefix(lower, "finished in "):
		return "✻", t.theme.Spinner, t.theme.System
	case strings.HasPrefix(lower, "(interrupting"):
		return "■", t.theme.Warn, t.theme.System
	case strings.HasPrefix(lower, "resumed session"):
		return "⟳", t.theme.Accent, t.theme.System
	case strings.HasPrefix(lower, "renamed session"):
		return "✎", t.theme.Accent, t.theme.System
	case strings.HasPrefix(lower, "branched session"),
		strings.HasPrefix(lower, "forked session"),
		strings.HasPrefix(lower, "cloned session"):
		return "↳", t.theme.Accent, t.theme.System
	case strings.HasPrefix(lower, "cleared:"):
		return "◇", t.theme.Accent, t.theme.System
	case strings.HasPrefix(lower, "imported "):
		return "⇣", t.theme.Accent, t.theme.System
	case strings.HasPrefix(lower, "context rebuilt"),
		strings.HasPrefix(lower, "(context compacted)"),
		strings.HasPrefix(lower, "nothing to rebuild"):
		return "↻", t.theme.Accent, t.theme.System
	default:
		return "›", t.theme.System, t.theme.System
	}
}

// blockMutable reports whether blocks[index] is still changing (streaming
// assistant reply, active activity group, or running tool card) and therefore
// must stay in the live inline tail rather than being flushed to scrollback.
func (t transcript) blockMutable(index int) bool {
	if index < 0 || index >= len(t.blocks) {
		return false
	}
	blk := t.blocks[index]
	switch blk.role {
	case roleAssistant:
		return index == t.activeAssistant || blk.stream != nil
	case roleActivity:
		if index == t.activeActivity {
			return true
		}
		if blk.activity != nil {
			for _, card := range blk.activity.tools {
				if card != nil && card.state == cardRunning {
					return true
				}
			}
		}
		return false
	case roleTool:
		return blk.card != nil && blk.card.state == cardRunning
	case roleBanner:
		// The startup banner stays mutable (live) while the terminal background
		// probe is outstanding so it can repaint in place instead of being
		// printed into scrollback twice. See bannerPinned.
		return t.bannerPinned
	default:
		return false
	}
}

// hasCommitted reports whether at least one unflushed block is finalized and
// ready to be emitted into native terminal scrollback.
func (t transcript) hasCommitted() bool {
	return t.flushed < len(t.blocks) && !t.blockMutable(t.flushed)
}

// hardwrapInlineLines ANSI- and CJK-safely hard-wraps over-wide lines to width
// so Bubble Tea's insertAbove line-offset accounting stays exact.
func hardwrapInlineLines(s string, width int) string {
	if width <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		if ansi.StringWidth(ln) > width {
			lines[i] = ansi.Hardwrap(ln, width, true)
		}
	}
	return strings.Join(lines, "\n")
}

// drainCommitted renders and consumes the contiguous prefix of finalized
// blocks starting at t.flushed, stopping at the first still-mutable block.
// Empty renders are skipped without emitting blank lines.
func (t *transcript) drainCommitted() string {
	t.width = t.totalWidth
	var parts []string
	stop := t.flushed
	for i := t.flushed; i < len(t.blocks); i++ {
		if t.blockMutable(i) {
			break
		}
		// An activity group emits through spillActivity: it may already have
		// printed its head and some cards while it was live, and only the
		// remainder is still owed to scrollback.
		var rendered string
		if t.blocks[i].role == roleActivity {
			rendered = t.flushActivity(t.blocks[i].activity)
		} else {
			rendered = t.renderBlockCached(i)
		}
		stop = i + 1
		if rendered == "" {
			continue
		}
		parts = append(parts, rendered)
	}
	t.flushed = stop
	if len(parts) == 0 {
		return ""
	}
	return hardwrapInlineLines(strings.Join(parts, "\n\n"), t.width) + "\n"
}

// renderBlockLive renders block index the way the height-bounded live inline
// region shows it: an activity group contributes only the part that has not
// been printed to scrollback yet.
func (t *transcript) renderBlockLive(index int) string {
	if blk := &t.blocks[index]; blk.role == roleActivity && blk.activity != nil {
		return t.renderActivityRemainder(blk.activity)
	}
	return t.renderBlockCached(index)
}

// hasLiveContent reports whether any unflushed block renders non-empty content.
func (t *transcript) hasLiveContent() bool {
	t.width = t.totalWidth
	for i := t.flushed; i < len(t.blocks); i++ {
		if t.renderBlockLive(i) != "" {
			return true
		}
	}
	return false
}

// liveContent renders every unflushed block the way the live inline region
// shows it (an activity group contributes only its unspilled remainder),
// hard-wrapped to the content width and with no row cap. spillLiveOverflow
// measures it to decide whether the bounded frame needs room made.
func (t *transcript) liveContent() string {
	t.width = t.totalWidth
	var parts []string
	for i := t.flushed; i < len(t.blocks); i++ {
		if rendered := t.renderBlockLive(i); rendered != "" {
			parts = append(parts, rendered)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return hardwrapInlineLines(strings.Join(parts, "\n\n"), t.width)
}

// liveView renders only unflushed blocks for the live inline region above the
// composer/spinner, hard-wrapping over-wide lines and capping output to the
// bottom maxRows lines so the inline frame never overflows terminal height.
// Overflow is meant to be printed into scrollback by spillLiveOverflow first,
// so the cap is a last resort.
func (t *transcript) liveView(maxRows int) string {
	joined := t.liveContent()
	if joined == "" || maxRows <= 0 {
		return joined
	}
	if lines := strings.Split(joined, "\n"); len(lines) > maxRows {
		return strings.Join(lines[len(lines)-maxRows:], "\n")
	}
	return joined
}
