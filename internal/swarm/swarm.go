package swarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/subagentstatus"
	"github.com/sparrow-agent/sparrow-agent/internal/workspace"
)

// WorkerState represents a worker's lifecycle state in the swarm roster.
type WorkerState string

const (
	WorkerWorking       WorkerState = "working"
	WorkerWaiting       WorkerState = "waiting"
	WorkerFailed        WorkerState = "failed"
	WorkerKilled        WorkerState = "killed"
	WorkerBudgetLimited WorkerState = "budget_limited"
)

const (
	maxSwarmFanOut = 32
	// Default estimated USD price per 1M tokens used when provider reports no
	// EstimatedCostUSD and the model entry has no explicit price fields. These
	// are budgeting estimates, never billing statements.
	defaultInputPricePerMillion  = 3.0
	defaultOutputPricePerMillion = 15.0
)

// BoardEntry is one immutable message on the swarm's shared message board.
type BoardEntry struct {
	Seq     int       `json:"seq"`
	At      time.Time `json:"at"`
	From    string    `json:"from"`
	To      string    `json:"to,omitempty"`
	Kind    string    `json:"kind"`
	Content string    `json:"content"`
}

// WorkerSnapshot is a read-only view of a worker's state for status output.
type WorkerSnapshot struct {
	Name          string        `json:"name"`
	State         WorkerState   `json:"state"`
	Brief         string        `json:"brief,omitempty"`
	Model         string        `json:"model"`
	Provider      string        `json:"provider,omitempty"`
	Connection    string        `json:"connection,omitempty"`
	ThinkingLevel string        `json:"thinking_level,omitempty"`
	Workspace     WorkspaceMode `json:"workspace"`
	WorkDir       string        `json:"work_dir,omitempty"`
	Branch        string        `json:"branch,omitempty"`
	Activity      string        `json:"activity,omitempty"`
	Tokens        int           `json:"tokens,omitempty"`
	CostUSD       float64       `json:"cost_usd,omitempty"`
	Elapsed       time.Duration `json:"elapsed,omitempty"`
	LastOutput    string        `json:"last_output,omitempty"`
	Error         string        `json:"error,omitempty"`
}

// BoardFilter selects a subset of shared board entries.
type BoardFilter struct {
	Limit int
	From  string
	Kind  string
	Query string
}

// WorkerResult is the outcome returned when waiting on a worker turn.
type WorkerResult struct {
	Name            string
	State           WorkerState
	Model           string
	Provider        string
	Workspace       WorkspaceMode
	WorkDir         string
	Branch          string
	WorktreeSummary string
	Output          string
	Error           string
	Elapsed         time.Duration
	Tokens          int
	CostUSD         float64
}

// ModelSwitchResult reports the result of switching one worker's LLM.
type ModelSwitchResult struct {
	Name     string
	OldModel string
	NewModel string
	Provider string
}

// AddRequest configures spawning one worker or a fan-out group of workers.
type AddRequest struct {
	Name          string
	Brief         string
	Model         string
	Models        []string
	Provider      string
	Connection    string
	ThinkingLevel string
	Workspace     string
	N             int
	Tasks         []string
	Wait          *bool
}

// ManagerConfig configures a swarm Manager.
type ManagerConfig struct {
	// RepoRoot is the git repository root where worker worktrees are created
	// (typically the original launch repository root).
	RepoRoot string
	// InheritDir is the working directory for WorkspaceInherit workers
	// (defaults to RepoRoot; in session worktree mode this is the candidate dir).
	InheritDir string
	Resolver   *LLMResolver
	ChildTools func(workDir string) []agentcore.AgentTool
	// ToolFilter is applied after the worker BoardTool is appended so policy
	// rules (e.g. --disallowed-tools swarm_board) also filter worker board tools.
	ToolFilter func(tools []agentcore.AgentTool) []agentcore.AgentTool
	// BuildRunConfig builds a worker's RunConfig for its workDir, resolved LLM and
	// final filtered tools. Injected by the run assembly so parent approval
	// hooks, Hook seams, compaction settings and Bash cleanup are inherited.
	// Falls back to a minimal standalone RunConfig when nil (tests/direct use).
	BuildRunConfig func(workDir string, llm ResolvedLLM, tools []agentcore.AgentTool) runtime.RunConfig
	// Sem is the shared concurrency semaphore enforcing hard max_workers limit.
	Sem          chan struct{}
	DefaultModel string
	// MaxTokens and MaxCostUSD bound aggregate worker usage across the swarm
	// session (0 = unlimited).
	MaxTokens  int64
	MaxCostUSD float64
	// OnUsage reports per-turn real worker usage into the session usage hook.
	OnUsage func(ctx context.Context, toolCallID, description string, usage runtime.SubAgentUsage, runErr error)
}

type worker struct {
	name           string
	brief          string
	llm            ResolvedLLM
	workspace      WorkspaceMode
	workDir        string
	branch         string
	baseSHA        string
	baseline       *workspace.Baseline
	state          WorkerState
	activity       string
	usage          runtime.SubAgentUsage
	tokens         int
	budgetLimited  bool
	wtCleaned      bool
	startedAt      time.Time
	finishedAt     time.Time
	lastOutput     string
	errMsg         string
	pendingNotice  string
	agentCtx       *agentcore.AgentContext
	cancel         context.CancelFunc
	done           chan struct{}
	pendingCollect bool // latest detached turn has not been collected by Wait
}

// Manager owns the swarm roster, shared message board, git worktrees, and
// worker goroutines. Lifecycle is bound to the session (Reset on session
// switch, Close on process/session teardown).
//
// Locking rule: mu protects in-memory maps/board/usage counters; it is NEVER
// held while waiting on the semaphore, running git commands, or executing a
// worker agent loop.
type Manager struct {
	mu            sync.Mutex
	swarmID       string
	repoRoot      string
	inheritDir    string
	resolver      *LLMResolver
	childTools    func(workDir string) []agentcore.AgentTool
	toolFilter    func(tools []agentcore.AgentTool) []agentcore.AgentTool
	buildRunCfg   func(workDir string, llm ResolvedLLM, tools []agentcore.AgentTool) runtime.RunConfig
	sem           chan struct{}
	title         string
	defaultModel  string
	maxTokens     int64
	maxCostUSD    float64
	onUsage       func(context.Context, string, string, runtime.SubAgentUsage, error)
	workers       map[string]*worker
	order         []string
	board         []BoardEntry
	nextSeq       int
	lifeCtx       context.Context
	lifeCancel    context.CancelFunc
	retainedNotes map[string]bool
	closeNotes    []string
	closeOnce     sync.Once
}

var (
	workerNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,23}$`)
	swarmIDSeq   atomic.Uint64
)

// ValidateWorkerName checks roster naming rules (lowercase, 1-24 chars,
// excluding reserved names "all", "coordinator", and "coordinator-*").
func ValidateWorkerName(name string) error {
	if !workerNameRe.MatchString(name) {
		return fmt.Errorf("invalid worker name %q (must match ^[a-z0-9][a-z0-9_-]{0,23}$)", name)
	}
	if name == "all" || name == "coordinator" || strings.HasPrefix(name, "coordinator-") {
		return fmt.Errorf("worker name %q is reserved", name)
	}
	return nil
}

func newSwarmID() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + strconv.FormatUint(swarmIDSeq.Add(1), 36)
}

// NewManager constructs a swarm Manager.
func NewManager(cfg ManagerConfig) *Manager {
	repoRoot := cfg.RepoRoot
	if repoRoot == "" {
		repoRoot, _ = os.Getwd()
	}
	inheritDir := cfg.InheritDir
	if inheritDir == "" {
		inheritDir = repoRoot
	}
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	return &Manager{
		swarmID:       newSwarmID(),
		repoRoot:      repoRoot,
		inheritDir:    inheritDir,
		resolver:      cfg.Resolver,
		childTools:    cfg.ChildTools,
		toolFilter:    cfg.ToolFilter,
		buildRunCfg:   cfg.BuildRunConfig,
		sem:           cfg.Sem,
		defaultModel:  strings.TrimSpace(cfg.DefaultModel),
		maxTokens:     cfg.MaxTokens,
		maxCostUSD:    cfg.MaxCostUSD,
		onUsage:       cfg.OnUsage,
		workers:       make(map[string]*worker),
		lifeCtx:       lifeCtx,
		lifeCancel:    lifeCancel,
		retainedNotes: make(map[string]bool),
	}
}

// Resolver returns the manager's shared LLM resolver.
func (m *Manager) Resolver() *LLMResolver { return m.resolver }

// Tool returns the coordinator-facing `swarm` tool backed by this manager.
func (m *Manager) Tool() *SwarmTool { return NewSwarmTool(m) }

// CoordinatorBoardTool returns a main-session BoardTool posting as coordinator.
func (m *Manager) CoordinatorBoardTool() *BoardTool { return NewBoardTool(m, "coordinator") }

func (m *Manager) SetTitle(title string) {
	m.mu.Lock()
	m.title = strings.TrimSpace(title)
	m.mu.Unlock()
}

func (m *Manager) Title() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.title
}

func (m *Manager) DefaultModel() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.defaultModel
}

func (m *Manager) SetDefaultModel(spec string) (ResolvedLLM, error) {
	if m.resolver == nil {
		return ResolvedLLM{}, errors.New("swarm model resolver unavailable")
	}
	s := strings.TrimSpace(spec)
	if s == "" || strings.EqualFold(s, "inherit") || strings.EqualFold(s, "auto") {
		m.mu.Lock()
		m.defaultModel = ""
		m.mu.Unlock()
		return m.resolver.Resolve(ModelRequest{})
	}
	resolved, err := m.resolver.Resolve(ModelRequest{Model: s})
	if err != nil {
		return ResolvedLLM{}, err
	}
	m.mu.Lock()
	m.defaultModel = s
	m.mu.Unlock()
	return resolved, nil
}

// budgetExceededLocked reports whether aggregate worker usage already reached a
// configured budget ceiling. Caller must hold m.mu.
func (m *Manager) budgetExceededLocked() (bool, string) {
	if m.maxTokens <= 0 && m.maxCostUSD <= 0 {
		return false, ""
	}
	var totalTokens int64
	var totalCost float64
	for _, w := range m.workers {
		totalTokens += int64(w.usage.InputTokens + w.usage.OutputTokens)
		totalCost += w.usage.EstimatedCostUSD
	}
	if m.maxTokens > 0 && totalTokens >= m.maxTokens {
		return true, fmt.Sprintf("swarm token budget exhausted (%d/%d input+output tokens used)", totalTokens, m.maxTokens)
	}
	if m.maxCostUSD > 0 && totalCost >= m.maxCostUSD {
		return true, fmt.Sprintf("swarm cost budget exhausted ($%.4f/$%.4f estimated USD used)", totalCost, m.maxCostUSD)
	}
	return false, ""
}

// Add validates, resolves LLMs for, optionally creates worktrees for, and
// launches one worker or a fan-out group.
func (m *Manager) Add(ctx context.Context, toolCallID string, req AddRequest) ([]WorkerResult, error) {
	baseName := strings.TrimSpace(req.Name)
	brief := strings.TrimSpace(req.Brief)
	if brief == "" && len(req.Tasks) == 0 {
		return nil, fmt.Errorf("swarm add requires a brief")
	}
	wsMode, err := ParseWorkspaceMode(req.Workspace)
	if err != nil {
		return nil, err
	}

	modes := 0
	if req.N > 1 {
		modes++
	}
	if len(req.Tasks) > 0 {
		modes++
	}
	if len(req.Models) > 0 {
		modes++
	}
	if modes > 1 {
		return nil, fmt.Errorf("swarm add accepts at most one fan-out mode: n, tasks, or models")
	}
	// Reject out-of-range fan-out counts BEFORE expanding slices so a huge n
	// cannot allocate/loop unboundedly prior to the maxSwarmFanOut check.
	if req.N < 0 {
		return nil, fmt.Errorf("swarm add n must be positive (got %d)", req.N)
	}
	if req.N > maxSwarmFanOut {
		return nil, fmt.Errorf("swarm add fan-out of %d exceeds maximum %d workers per call", req.N, maxSwarmFanOut)
	}
	if len(req.Tasks) > maxSwarmFanOut || len(req.Models) > maxSwarmFanOut {
		return nil, fmt.Errorf("swarm add fan-out list exceeds maximum %d items per call", maxSwarmFanOut)
	}

	type spawnSpec struct {
		name     string
		brief    string
		modelReq ModelRequest
	}
	defaultModel := m.DefaultModel()
	baseModelReq := ModelRequest{
		Model:         strings.TrimSpace(req.Model),
		Provider:      strings.TrimSpace(req.Provider),
		Connection:    strings.TrimSpace(req.Connection),
		ThinkingLevel: strings.TrimSpace(req.ThinkingLevel),
	}
	if baseModelReq.Model == "" && baseModelReq.Provider == "" && baseModelReq.Connection == "" && defaultModel != "" {
		baseModelReq.Model = defaultModel
	}

	var specs []spawnSpec
	switch {
	case len(req.Models) > 0:
		for i, mod := range req.Models {
			mreq := baseModelReq
			mreq.Model = strings.TrimSpace(mod)
			specs = append(specs, spawnSpec{
				name:     fmt.Sprintf("%s-%d", baseName, i+1),
				brief:    brief,
				modelReq: mreq,
			})
		}
	case len(req.Tasks) > 0:
		for i, slice := range req.Tasks {
			slice = strings.TrimSpace(slice)
			combined := slice
			if brief != "" && slice != "" {
				combined = brief + "\n\nAssigned slice:\n" + slice
			} else if brief != "" {
				combined = brief
			}
			specs = append(specs, spawnSpec{
				name:     fmt.Sprintf("%s-%d", baseName, i+1),
				brief:    combined,
				modelReq: baseModelReq,
			})
		}
	case req.N > 1:
		for i := 0; i < req.N; i++ {
			specs = append(specs, spawnSpec{
				name:     fmt.Sprintf("%s-%d", baseName, i+1),
				brief:    brief,
				modelReq: baseModelReq,
			})
		}
	default:
		specs = append(specs, spawnSpec{
			name:     baseName,
			brief:    brief,
			modelReq: baseModelReq,
		})
	}
	if len(specs) > maxSwarmFanOut {
		return nil, fmt.Errorf("swarm add fan-out of %d exceeds maximum %d workers per call", len(specs), maxSwarmFanOut)
	}
	if m.resolver == nil {
		return nil, errors.New("swarm model resolver unavailable")
	}

	seen := make(map[string]bool, len(specs))
	resolvedLLMs := make([]ResolvedLLM, len(specs))
	m.mu.Lock()
	if exceeded, why := m.budgetExceededLocked(); exceeded {
		m.mu.Unlock()
		return nil, fmt.Errorf("%s; raise [swarm].max_tokens/[swarm].max_cost_usd or run /swarm reset", why)
	}
	existing := make(map[string]bool, len(m.workers))
	for k, w := range m.workers {
		if w.state != WorkerKilled {
			existing[k] = true
		}
	}
	m.mu.Unlock()

	for i, sp := range specs {
		if strings.TrimSpace(sp.brief) == "" {
			return nil, fmt.Errorf("worker %q: empty brief/task", sp.name)
		}
		if err := ValidateWorkerName(sp.name); err != nil {
			return nil, err
		}
		if seen[sp.name] {
			return nil, fmt.Errorf("duplicate worker name %q in request", sp.name)
		}
		if existing[sp.name] {
			return nil, fmt.Errorf("worker %q already exists (use send to message it or kill it first)", sp.name)
		}
		seen[sp.name] = true
		res, err := m.resolver.Resolve(sp.modelReq)
		if err != nil {
			return nil, fmt.Errorf("worker %q: %w", sp.name, err)
		}
		resolvedLLMs[i] = res
	}

	wait := req.Wait == nil || *req.Wait

	type createdWT struct{ dir, branch, baseSHA string }
	wts := make([]createdWT, len(specs))
	var batchBaseline *workspace.Baseline
	if wsMode == WorkspaceWorktree {
		baseCtx, cancelBase := context.WithTimeout(ctx, 60*time.Second)
		baseline, berr := workspace.CaptureBaseline(baseCtx, m.repoRoot, workspace.BaselineOptions{})
		cancelBase()
		batchBaseline = baseline
		if berr != nil {
			return nil, fmt.Errorf("swarm worktree baseline capture: %w", berr)
		}
		for i, sp := range specs {
			wctx, wcancel := context.WithTimeout(ctx, 60*time.Second)
			dir, branch, baseSHA, err := CreateWorktree(wctx, m.repoRoot, m.swarmID, sp.name, baseline)
			wcancel()
			if err != nil {
				for j := 0; j < i; j++ {
					cctx, ccancel := context.WithTimeout(context.Background(), 20*time.Second)
					_ = RemoveWorktree(cctx, m.repoRoot, wts[j].dir, wts[j].branch, true)
					ccancel()
				}
				return nil, err
			}
			wts[i] = createdWT{dir: dir, branch: branch, baseSHA: baseSHA}
		}
	}

	cleanupUnspawnedWTs := func() {
		for j := range wts {
			if wts[j].dir != "" {
				cctx, ccancel := context.WithTimeout(context.Background(), 20*time.Second)
				_ = RemoveWorktree(cctx, m.repoRoot, wts[j].dir, wts[j].branch, true)
				ccancel()
			}
		}
	}

	spawned := make([]*worker, 0, len(specs))
	runCtxs := make([]context.Context, len(specs))
	cancels := make([]context.CancelFunc, len(specs))
	doneChs := make([]chan struct{}, len(specs))
	var emitParentCtx context.Context
	if wait {
		emitParentCtx = ctx
	}
	now := time.Now()
	m.mu.Lock()
	if exceeded, why := m.budgetExceededLocked(); exceeded {
		m.mu.Unlock()
		cleanupUnspawnedWTs()
		return nil, fmt.Errorf("%s", why)
	}
	for _, sp := range specs {
		if existingW, ok := m.workers[sp.name]; ok && existingW.state != WorkerKilled {
			m.mu.Unlock()
			cleanupUnspawnedWTs()
			return nil, fmt.Errorf("worker %q already exists (use send to message it or kill it first)", sp.name)
		}
	}
	for i, sp := range specs {
		workDir := m.inheritDir
		if wsMode == WorkspaceWorktree {
			workDir = wts[i].dir
		}
		parentCtx := m.lifeCtx
		if wait {
			parentCtx = ctx
		}
		runCtx, cancel := context.WithCancel(parentCtx)
		// Detached workers never copy the parent's run-scoped ProgressEmitter;
		// retain the tracker for status snapshots.
		if !wait {
			if tr := subagentstatus.TrackerFromContext(ctx); tr != nil {
				runCtx = subagentstatus.WithTracker(runCtx, tr)
			}
		}
		doneCh := make(chan struct{})
		w := &worker{
			name:      sp.name,
			brief:     sp.brief,
			llm:       resolvedLLMs[i],
			workspace: wsMode,
			workDir:   workDir,
			branch:    wts[i].branch,
			baseSHA:   wts[i].baseSHA,
			baseline:  batchBaseline,
			state:     WorkerWorking,
			activity:  "Starting",
			startedAt: now,
			cancel:    cancel,
			done:      doneCh, pendingCollect: !wait,
		}
		w.agentCtx = &agentcore.AgentContext{
			SystemPrompt: workerSystemPrompt(w.name, w.workDir, w.workspace, w.branch, true),
			Messages: agentcore.MessageList{
				agentcore.UserMessage{
					RoleField: agentcore.RoleUser,
					Content:   agentcore.ContentList{agentcore.NewTextContent(sp.brief)},
				},
			},
		}
		if _, exists := m.workers[w.name]; !exists {
			m.order = append(m.order, w.name)
		}
		m.workers[w.name] = w
		m.postBoardLocked("coordinator", w.name, "brief", fmt.Sprintf("[%s] %s", w.llm.Display(), sp.brief))
		spawned = append(spawned, w)
		runCtxs[i] = runCtx
		cancels[i] = cancel
		doneChs[i] = doneCh
	}
	m.mu.Unlock()

	for i, w := range spawned {
		go m.runWorkerTurn(runCtxs[i], emitParentCtx, toolCallID, w, cancels[i], doneChs[i])
	}

	if !wait {
		results := make([]WorkerResult, len(spawned))
		for i, w := range spawned {
			results[i] = m.snapshotResult(w)
		}
		return results, nil
	}

	results := make([]WorkerResult, len(spawned))
	for i, w := range spawned {
		select {
		case <-doneChs[i]:
		case <-ctx.Done():
			cancels[i]()
			<-doneChs[i]
		}
		results[i] = m.snapshotResult(w)
	}
	return results, nil
}

// Send appends a follow-up message to an existing worker's conversation and
// executes another turn.
func (m *Manager) Send(ctx context.Context, toolCallID, name, message string, wait bool) (WorkerResult, error) {
	name = strings.TrimSpace(name)
	message = strings.TrimSpace(message)
	if name == "" {
		return WorkerResult{}, fmt.Errorf("swarm send requires a worker name")
	}
	if message == "" {
		return WorkerResult{}, fmt.Errorf("swarm send requires a message")
	}

	m.mu.Lock()
	w, ok := m.workers[name]
	if !ok {
		m.mu.Unlock()
		return WorkerResult{}, fmt.Errorf("unknown worker %q", name)
	}
	if w.state == WorkerKilled {
		m.mu.Unlock()
		return WorkerResult{}, fmt.Errorf("worker %q was killed", name)
	}
	if w.state == WorkerWorking {
		m.mu.Unlock()
		return WorkerResult{}, fmt.Errorf("worker %q is currently working (wait or kill first)", name)
	}
	if exceeded, why := m.budgetExceededLocked(); exceeded {
		m.mu.Unlock()
		return WorkerResult{}, fmt.Errorf("%s; raise [swarm].max_tokens/[swarm].max_cost_usd or run /swarm reset", why)
	}
	if w.pendingNotice != "" {
		message = w.pendingNotice + "\n\n" + message
		w.pendingNotice = ""
	}
	w.agentCtx.Messages = append(w.agentCtx.Messages, agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(message)},
	})
	doneCh := make(chan struct{})
	w.state = WorkerWorking
	w.activity = "Starting"
	w.errMsg = ""
	w.budgetLimited = false
	w.startedAt = time.Now()
	w.finishedAt = time.Time{}
	w.done = doneCh
	w.pendingCollect = !wait
	m.postBoardLocked("coordinator", name, "note", message)
	parentCtx := m.lifeCtx
	var emitParentCtx context.Context
	if wait {
		parentCtx = ctx
		emitParentCtx = ctx
	}
	runCtx, cancel := context.WithCancel(parentCtx)
	if !wait {
		if tr := subagentstatus.TrackerFromContext(ctx); tr != nil {
			runCtx = subagentstatus.WithTracker(runCtx, tr)
		}
	}
	w.cancel = cancel
	m.mu.Unlock()

	go m.runWorkerTurn(runCtx, emitParentCtx, toolCallID, w, cancel, doneCh)

	if !wait {
		return m.snapshotResult(w), nil
	}
	select {
	case <-doneCh:
	case <-ctx.Done():
		cancel()
		<-doneCh
	}
	return m.snapshotResult(w), nil
}

func (m *Manager) SwitchModel(name string, req ModelRequest) ([]ModelSwitchResult, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("swarm model requires a target name (worker, group, or \"all\")")
	}
	if m.resolver == nil {
		return nil, errors.New("swarm model resolver unavailable")
	}
	resolved, err := m.resolver.Resolve(req)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	targets := m.matchTargetsLocked(name)
	if len(targets) == 0 {
		return nil, fmt.Errorf("no live workers match %q", name)
	}
	for _, w := range targets {
		if w.state == WorkerWorking {
			return nil, fmt.Errorf("worker %q is currently working; wait or kill before switching model", w.name)
		}
	}
	out := make([]ModelSwitchResult, 0, len(targets))
	for _, w := range targets {
		old := w.llm.Display()
		w.llm = resolved
		w.pendingNotice = fmt.Sprintf("[System note: your model has been switched from %s to %s. Continue from the existing conversation.]", old, resolved.Display())
		m.postBoardLocked("coordinator", w.name, "model", fmt.Sprintf("%s -> %s", old, resolved.Display()))
		out = append(out, ModelSwitchResult{
			Name:     w.name,
			OldModel: old,
			NewModel: resolved.Display(),
			Provider: resolved.ProviderName,
		})
	}
	return out, nil
}

func (m *Manager) Wait(ctx context.Context, name string) ([]WorkerResult, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "all"
	}
	m.mu.Lock()
	var targets []*worker
	if name == "all" {
		for _, n := range m.order {
			w := m.workers[n]
			if w != nil && (w.state == WorkerWorking || (w.pendingCollect && w.state != WorkerKilled)) {
				targets = append(targets, w)
			}
		}
	} else {
		targets = m.matchTargetsLocked(name)
		if len(targets) == 0 {
			m.mu.Unlock()
			return nil, fmt.Errorf("unknown worker %q", name)
		}
	}
	chans := make([]chan struct{}, len(targets))
	for i, w := range targets {
		chans[i] = w.done
	}
	m.mu.Unlock()

	results := make([]WorkerResult, len(targets))
	for i, w := range targets {
		if chans[i] != nil {
			select {
			case <-chans[i]:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		results[i] = m.snapshotResult(w)
	}
	// A cancelled partial wait must not consume results or clear a newer send.
	m.mu.Lock()
	for i, w := range targets {
		if w.done == chans[i] {
			w.pendingCollect = false
		}
	}
	m.mu.Unlock()
	return results, nil
}

// Kill cancels named workers, reaps their background Bash jobs (before
// returning, via worker RunConfig.Cleanup), and cleans isolated worktrees using
// a non-destructive policy: dirty worktrees are kept in place with their branch
// and reported; clean worktrees with extra commits are removed while keeping
// the branch; clean unmodified worktrees are removed with their branch.
func (m *Manager) Kill(name string) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "all"
	}
	m.mu.Lock()
	targets := m.matchTargetsLocked(name)
	if len(targets) == 0 {
		m.mu.Unlock()
		return nil, nil
	}
	type targetInfo struct {
		w      *worker
		cancel context.CancelFunc
		done   chan struct{}
	}
	cleanups := make([]targetInfo, 0, len(targets))
	for _, w := range targets {
		w.state = WorkerKilled
		w.activity = ""
		w.finishedAt = time.Now()
		cleanups = append(cleanups, targetInfo{w: w, cancel: w.cancel, done: w.done})
		m.postBoardLocked("coordinator", w.name, "kill", "killed")
	}
	m.mu.Unlock()

	notes := make([]string, 0, len(cleanups))
	for _, c := range cleanups {
		if c.cancel != nil {
			c.cancel()
		}
		if c.done != nil {
			select {
			case <-c.done:
			case <-time.After(5 * time.Second):
			}
		}
		note := c.w.name + ": killed"
		if wtNote := m.cleanupWorkerWorktree(c.w); wtNote != "" {
			note += " (" + strings.TrimPrefix(wtNote, c.w.name+": ") + ")"
		}
		notes = append(notes, note)
	}
	return notes, nil
}

// cleanupWorkerWorktree applies the non-destructive worktree retention policy
// once per worker. Returns a human-readable note ("" if already cleaned or
// non-worktree). Never removes dirty uncommitted work and never holds m.mu
// during git commands.
func (m *Manager) cleanupWorkerWorktree(w *worker) string {
	m.mu.Lock()
	if w.workspace != WorkspaceWorktree || w.workDir == "" || w.wtCleaned {
		m.mu.Unlock()
		return ""
	}
	w.wtCleaned = true
	dir, branch, name := w.workDir, w.branch, w.name
	m.mu.Unlock()

	hasChanges, detail := m.inspectWorkerWorktree(w)
	if !hasChanges {
		// Worker made no changes and no commits beyond its frozen baseline:
		// the worktree dir holds only a copy of baseline overlay state that
		// still exists untouched in the original repository — safe to remove.
		ctx, cancel := boundedGitCtx()
		_ = RemoveWorktree(ctx, m.repoRoot, dir, branch, true)
		cancel()
		return ""
	}
	msg := fmt.Sprintf("%s: kept dirty worktree %s on branch %s (%s)", name, dir, branch, detail)
	m.mu.Lock()
	m.retainedNotes[msg] = true
	m.mu.Unlock()
	return msg
}

// inspectWorkerWorktree reports whether the worker itself changed files or made
// commits relative to its frozen baseline (baseline overlay dirt is NOT worker
// work). Fails closed (treats as changed) on any git/diff error so cleanup never
// deletes unverified work. Never holds m.mu during git commands.
func (m *Manager) inspectWorkerWorktree(w *worker) (hasChanges bool, detail string) {
	ctx, cancel := boundedGitCtx()
	defer cancel()
	commits := 0
	if w.baseSHA != "" {
		out, err := gitOutput(ctx, w.workDir, "rev-list", "--count", w.baseSHA+"..HEAD")
		if err != nil {
			return true, "commit count check failed (preserved)"
		}
		n, cerr := strconv.Atoi(strings.TrimSpace(out))
		if cerr != nil {
			return true, "commit count parse failed (preserved)"
		}
		commits = n
	}
	changedFiles := 0
	if w.baseline != nil {
		ps, err := workspace.DiffAgainstBaseline(ctx, w.baseline, w.workDir, "inspect")
		if err != nil {
			return true, "baseline diff check failed (preserved)"
		}
		changedFiles = len(ps.Changes)
	} else if out, err := gitOutput(ctx, w.workDir, "status", "--porcelain"); err != nil || strings.TrimSpace(out) != "" {
		return true, "uncommitted changes (or status check failed)"
	}
	if commits == 0 && changedFiles == 0 {
		return false, "clean relative to baseline"
	}
	return true, fmt.Sprintf("%d commit(s), %d changed file(s) relative to baseline", commits, changedFiles)
}

func (m *Manager) cleanRemainingWorktrees() {
	m.mu.Lock()
	list := make([]*worker, 0, len(m.workers))
	for _, w := range m.workers {
		list = append(list, w)
	}
	m.mu.Unlock()
	for _, w := range list {
		m.cleanupWorkerWorktree(w)
	}
}

// Reset cancels all live workers, cleans worktrees (retaining dirty worktrees
// and committed branches non-destructively), and clears the roster and board.
// The manager stays usable with a fresh swarm ID and life context intact.
func (m *Manager) Reset() {
	_, _ = m.Kill("all")
	m.cleanRemainingWorktrees()
	m.mu.Lock()
	m.workers = make(map[string]*worker)
	m.order = nil
	m.board = nil
	m.title = ""
	m.nextSeq = 0
	m.swarmID = newSwarmID()
	m.mu.Unlock()
}

// Close cancels the manager's life context, kills and waits for all workers and
// their background Bash tasks, then cleans isolated worktrees without losing
// work. Retained worktree/branch paths are recorded in CloseNotes. Idempotent.
func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		m.lifeCancel()
		m.mu.Lock()
		var waits []chan struct{}
		for _, w := range m.workers {
			if w.state == WorkerWorking {
				w.state = WorkerKilled
				w.activity = ""
				w.finishedAt = time.Now()
			}
			if w.cancel != nil {
				w.cancel()
			}
			if w.done != nil {
				waits = append(waits, w.done)
			}
		}
		m.mu.Unlock()

		deadline := time.Now().Add(6 * time.Second)
		for _, ch := range waits {
			rem := time.Until(deadline)
			if rem <= 0 {
				break
			}
			timer := time.NewTimer(rem)
			select {
			case <-ch:
				timer.Stop()
			case <-timer.C:
			}
		}
		m.cleanRemainingWorktrees()

		m.mu.Lock()
		notes := make([]string, 0, len(m.retainedNotes))
		for n := range m.retainedNotes {
			notes = append(notes, n)
		}
		sort.Strings(notes)
		m.closeNotes = notes
		m.mu.Unlock()
	})
}

// CloseNotes returns the sorted list of worktrees/branches intentionally
// retained on cleanup because they held uncommitted or committed worker work.
func (m *Manager) CloseNotes() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.closeNotes...)
}

func (m *Manager) Status() []WorkerSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]WorkerSnapshot, 0, len(m.order))
	now := time.Now()
	for _, name := range m.order {
		w := m.workers[name]
		if w == nil {
			continue
		}
		end := w.finishedAt
		if end.IsZero() && !w.startedAt.IsZero() {
			end = now
		}
		var elapsed time.Duration
		if !w.startedAt.IsZero() {
			elapsed = end.Sub(w.startedAt)
		}
		out = append(out, WorkerSnapshot{
			Name:          w.name,
			State:         w.state,
			Brief:         w.brief,
			Model:         w.llm.Model,
			Provider:      w.llm.ProviderName,
			Connection:    w.llm.Connection,
			ThinkingLevel: string(w.llm.ThinkingLevel),
			Workspace:     w.workspace,
			WorkDir:       w.workDir,
			Branch:        w.branch,
			Activity:      w.activity,
			Tokens:        w.usage.InputTokens + w.usage.OutputTokens,
			CostUSD:       w.usage.EstimatedCostUSD,
			Elapsed:       elapsed,
			LastOutput:    w.lastOutput,
			Error:         w.errMsg,
		})
	}
	return out
}

func (m *Manager) FormatStatus() string {
	snaps := m.Status()
	title := m.Title()
	defModel := firstNonEmptyTrimmed(m.DefaultModel(), "inherit")
	var b strings.Builder
	if title != "" {
		fmt.Fprintf(&b, "swarm: %s (default model: %s)\n", title, defModel)
	} else {
		fmt.Fprintf(&b, "swarm (default model: %s)\n", defModel)
	}
	if len(snaps) == 0 {
		b.WriteString("no workers yet")
		return b.String()
	}
	for _, s := range snaps {
		mod := s.Model
		if s.ThinkingLevel != "" && s.ThinkingLevel != string(agentcore.ThinkingOff) {
			mod += "@" + s.ThinkingLevel
		}
		extra := ""
		if s.Branch != "" {
			extra = " branch=" + s.Branch
		}
		act := ""
		if s.State == WorkerWorking && s.Activity != "" {
			act = " · " + s.Activity
		}
		errPart := ""
		if s.Error != "" {
			errPart = " err=" + s.Error
		}
		fmt.Fprintf(&b, "  %-16s %-14s [%s]%s (%s)%s%s\n",
			s.Name, s.State, mod, act, s.Elapsed.Round(time.Millisecond), extra, errPart)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (m *Manager) PostBoard(from, to, kind, content string) BoardEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.postBoardLocked(from, to, kind, content)
}

func (m *Manager) postBoardLocked(from, to, kind, content string) BoardEntry {
	m.nextSeq++
	entry := BoardEntry{
		Seq:     m.nextSeq,
		At:      time.Now().UTC(),
		From:    strings.TrimSpace(from),
		To:      strings.TrimSpace(to),
		Kind:    firstNonEmptyTrimmed(kind, "note"),
		Content: strings.TrimSpace(content),
	}
	m.board = append(m.board, entry)
	return entry
}

func (m *Manager) Board(limit int) []BoardEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 || limit >= len(m.board) {
		out := make([]BoardEntry, len(m.board))
		copy(out, m.board)
		return out
	}
	start := len(m.board) - limit
	out := make([]BoardEntry, limit)
	copy(out, m.board[start:])
	return out
}

func (m *Manager) FilterBoard(f BoardFilter) []BoardEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, out := m.filterBoardLocked(f)
	return out
}

func (m *Manager) filterBoardLocked(f BoardFilter) (total int, out []BoardEntry) {
	from := strings.ToLower(strings.TrimSpace(f.From))
	kind := strings.ToLower(strings.TrimSpace(f.Kind))
	query := strings.ToLower(strings.TrimSpace(f.Query))
	total = len(m.board)
	out = make([]BoardEntry, 0, total)
	for _, e := range m.board {
		if from != "" && !strings.EqualFold(e.From, from) && !strings.EqualFold(e.To, from) {
			continue
		}
		if kind != "" && !strings.EqualFold(e.Kind, kind) {
			continue
		}
		if query != "" {
			if !strings.Contains(strings.ToLower(e.From), query) &&
				!strings.Contains(strings.ToLower(e.To), query) &&
				!strings.Contains(strings.ToLower(e.Kind), query) &&
				!strings.Contains(strings.ToLower(e.Content), query) {
				continue
			}
		}
		out = append(out, e)
	}
	if f.Limit > 0 && f.Limit < len(out) {
		out = out[len(out)-f.Limit:]
	}
	return total, out
}

func (m *Manager) ClearBoard() {
	m.mu.Lock()
	m.board = nil
	m.nextSeq = 0
	m.mu.Unlock()
}

func (m *Manager) FormatBoardFiltered(f BoardFilter) string {
	m.mu.Lock()
	total, entries := m.filterBoardLocked(f)
	m.mu.Unlock()
	if total == 0 {
		return "board is empty"
	}
	if len(entries) == 0 {
		return "no board entries match filter"
	}
	var b strings.Builder
	for i, e := range entries {
		if i > 0 {
			b.WriteByte('\n')
		}
		route := e.From
		if e.To != "" {
			route += " -> " + e.To
		}
		ts := e.At.Local().Format("15:04:05")
		fmt.Fprintf(&b, "#%d %s [%s] %s: %s", e.Seq, ts, e.Kind, route, e.Content)
	}
	return b.String()
}

func (m *Manager) FormatBoard(limit int) string {
	entries := m.Board(limit)
	if len(entries) == 0 {
		return "board is empty"
	}
	var b strings.Builder
	for i, e := range entries {
		if i > 0 {
			b.WriteByte('\n')
		}
		route := e.From
		if e.To != "" {
			route += " -> " + e.To
		}
		fmt.Fprintf(&b, "#%d [%s] %s: %s", e.Seq, e.Kind, route, e.Content)
	}
	return b.String()
}

func (m *Manager) matchTargetsLocked(name string) []*worker {
	if name == "all" {
		out := make([]*worker, 0, len(m.order))
		for _, n := range m.order {
			if w := m.workers[n]; w != nil && w.state != WorkerKilled {
				out = append(out, w)
			}
		}
		return out
	}
	if w, ok := m.workers[name]; ok && w.state != WorkerKilled {
		return []*worker{w}
	}
	prefix := name + "-"
	var out []*worker
	for _, n := range m.order {
		if strings.HasPrefix(n, prefix) {
			if w := m.workers[n]; w != nil && w.state != WorkerKilled {
				out = append(out, w)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (m *Manager) runWorkerTurn(ctx, emitParentCtx context.Context, toolCallID string, w *worker, cancel context.CancelFunc, doneCh chan struct{}) {
	var (
		output     string
		errMsg     string
		failed     bool
		semHeld    bool
		llm        ResolvedLLM
		turnUsage  runtime.SubAgentUsage
		cleanupRun func()
		runErr     error
	)
	defer func() {
		// Order: cancel worker ctx -> kill/wait worker Bash jobs (Cleanup) ->
		// release concurrency slot -> report done progress/tracker -> publish
		// terminal worker state + board -> report real OnUsage -> close(doneCh).
		cancel()
		if cleanupRun != nil {
			cleanupRun()
		}
		if semHeld && m.sem != nil {
			<-m.sem
		}
		m.mu.Lock()
		totalTokens := w.usage.InputTokens + w.usage.OutputTokens
		budgetLimited := w.budgetLimited
		killed := w.state == WorkerKilled
		llmModel := w.llm.Model
		budgetReason := ""
		if budgetLimited {
			if _, why := m.budgetExceededLocked(); why != "" {
				budgetReason = why
			} else {
				budgetReason = "swarm token/cost budget exceeded"
			}
		}
		m.mu.Unlock()

		progressID := progressLabel(toolCallID, w.name)
		emitProgressSafe(emitParentCtx, progressID, w.name, llmModel, "", totalTokens, true)
		tracker := subagentstatus.TrackerFromContext(ctx)
		if tracker != nil {
			tracker.Finish(progressID, failed || budgetLimited || killed)
		}

		m.finishWorker(w, output, errMsg, failed, budgetLimited, budgetReason)

		if m.onUsage != nil {
			turnUsage.Provider = llm.ProviderName
			turnUsage.Model = llm.Model
			uCtx, uCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			usageErr := runErr
			if usageErr == nil && (failed || budgetLimited) && errMsg != "" {
				usageErr = errors.New(errMsg)
			}
			m.onUsage(uCtx, progressLabel(toolCallID, w.name), "swarm:"+w.name, turnUsage, usageErr)
			uCancel()
		}
		close(doneCh)
	}()

	tracker := subagentstatus.TrackerFromContext(ctx)
	progressID := progressLabel(toolCallID, w.name)
	m.mu.Lock()
	llm = w.llm
	m.mu.Unlock()

	if tracker != nil {
		tracker.Start(progressID, "swarm", w.name+": "+w.brief)
		if llm.Model != "" {
			tracker.SetModel(progressID, llm.Model)
		}
	}
	emitProgressSafe(ctx, progressID, w.name, llm.Model, "Starting", 0, false)

	if m.sem != nil {
		select {
		case m.sem <- struct{}{}:
			semHeld = true
		case <-ctx.Done():
			failed = true
			errMsg = ctx.Err().Error()
			runErr = ctx.Err()
			return
		}
	}

	var tools []agentcore.AgentTool
	if m.childTools != nil {
		tools = append(tools, m.childTools(w.workDir)...)
	}
	tools = append(tools, NewBoardTool(m, w.name))
	if m.toolFilter != nil {
		tools = m.toolFilter(tools)
	}

	m.mu.Lock()
	w.agentCtx.Tools = tools
	// Mention swarm_board in the system prompt only when it survived policy /
	// SetTools filtering — never instruct the worker to call a missing tool.
	w.agentCtx.SystemPrompt = workerSystemPrompt(w.name, w.workDir, w.workspace, w.branch, hasBoardTool(tools))
	agentCtx := w.agentCtx
	m.mu.Unlock()

	var runCfg runtime.RunConfig
	if m.buildRunCfg != nil {
		runCfg = m.buildRunCfg(w.workDir, llm, tools)
	} else {
		runCfg = defaultWorkerRunConfig(llm, tools)
	}
	cleanupRun = runCfg.Cleanup
	stream := runtime.StartRun(ctx, agentCtx, runCfg)

	// Anthropic protocol reports input_tokens excluding cache read/write; OpenAI
	// reports prompt_tokens INCLUDING cached tokens (so adding CacheReadTokens
	// would double count on OpenAI).
	anthropicCostProtocol := strings.Contains(strings.ToLower(llm.Protocol), "anthropic") ||
		(llm.Protocol == "" && strings.EqualFold(llm.ProviderName, "anthropic"))

	h := runtime.StreamHandler{
		OnEvent: func(ev agentcore.AgentEvent) {
			u, hasUsage, turns := workerUsageEvent(ev)
			act := workerActivityOf(ev)

			m.mu.Lock()
			if hasUsage {
				costDelta := additionalUsageCostUSD(u, llm.Entry, anthropicCostProtocol)
				w.usage.Add(u)
				w.usage.EstimatedCostUSD += costDelta
				if w.usage.Provider == "" {
					w.usage.Provider = llm.ProviderName
					w.usage.Model = llm.Model
				}
				turnUsage.Add(u)
				turnUsage.EstimatedCostUSD += costDelta
			}
			w.usage.Turns += turns
			turnUsage.Turns += turns
			w.tokens = w.usage.InputTokens + w.usage.OutputTokens
			tokensNow := w.tokens
			budgetHit := false
			if w.state != WorkerKilled {
				if exceeded, _ := m.budgetExceededLocked(); exceeded {
					w.budgetLimited = true
					budgetHit = true
				}
			}
			if act != "" {
				w.activity = act
			}
			m.mu.Unlock()

			if budgetHit {
				// Cancel this worker's turn promptly once aggregate budget is hit;
				// future spawns/sends are also rejected by Add/Send prechecks.
				cancel()
				act = "Budget limited"
			}
			if act != "" || budgetHit {
				if tracker != nil {
					tracker.Update(progressID, act, tokensNow)
				}
				emitProgressSafe(ctx, progressID, w.name, llm.Model, act, tokensNow, false)
			}
		},
	}

	var final *agentcore.AssistantMessage
	final, runErr = runtime.DrainStream(ctx, stream, h)
	m.mu.Lock()
	budgetLimited := w.budgetLimited
	m.mu.Unlock()
	if budgetLimited {
		// Report via budget_limited state in the defer; keep runErr for OnUsage.
		return
	}
	if runErr != nil {
		failed = true
		errMsg = runErr.Error()
		return
	}
	text := ""
	if final != nil {
		text = agentcore.ContentToText(final.Content)
	}
	if final != nil && (final.StopReason == agentcore.StopReasonError || final.StopReason == agentcore.StopReasonAborted) {
		msg := text
		if msg == "" {
			msg = final.ErrorMessage
		}
		if msg == "" {
			msg = string(final.StopReason)
		}
		failed = true
		output = text
		errMsg = msg
		runErr = errors.New(msg)
		return
	}
	if text == "" {
		text = fmt.Sprintf("(worker %q produced no text output)", w.name)
	}
	output = text
}

func progressLabel(toolCallID, name string) string {
	if toolCallID != "" {
		return toolCallID + ":" + name
	}
	return name
}

func emitProgressSafe(emitCtx context.Context, progressID, desc, model, activity string, tokens int, done bool) {
	if emitCtx == nil {
		return
	}
	parentEmit := agentcore.ProgressEmitterFromContext(emitCtx)
	if parentEmit == nil {
		return
	}
	_ = parentEmit(emitCtx, agentcore.SubAgentProgressEvent{
		ToolCallID:  progressID,
		Description: desc,
		Model:       model,
		Activity:    activity,
		Tokens:      tokens,
		Done:        done,
	})
}

// additionalUsageCostUSD returns the cost delta to add ON TOP of
// SubAgentUsage.Add(u): 0 when the provider already reported EstimatedCostUSD
// (Add includes it), else an estimate from the model entry's configured
// per-million prices (or the documented default rates). Cache tokens are added
// only for Anthropic-style usage accounting (where InputTokens excludes them);
// OpenAI-style InputTokens already includes cached tokens.
func additionalUsageCostUSD(u agentcore.Usage, entry *pubconfig.ModelEntry, anthropicStyle bool) float64 {
	if u.EstimatedCostUSD > 0 {
		return 0
	}
	inRate, outRate := defaultInputPricePerMillion, defaultOutputPricePerMillion
	if entry != nil {
		if entry.InputPricePerMillion > 0 {
			inRate = entry.InputPricePerMillion
		}
		if entry.OutputPricePerMillion > 0 {
			outRate = entry.OutputPricePerMillion
		}
	}
	inTok := float64(u.InputTokens)
	if anthropicStyle {
		inTok += float64(u.CacheReadTokens + u.CacheWriteTokens)
	}
	return (inTok*inRate + float64(u.OutputTokens)*outRate) / 1_000_000
}

func workerUsageEvent(ev agentcore.AgentEvent) (agentcore.Usage, bool, int) {
	switch e := ev.(type) {
	case agentcore.MessageEndEvent:
		if msg, ok := e.Message.(agentcore.AssistantMessage); ok {
			if msg.Usage != nil {
				return *msg.Usage, true, 1
			}
			return agentcore.Usage{}, false, 1
		}
	case agentcore.CompactionEvent:
		if e.Usage != nil {
			return *e.Usage, true, 0
		}
	}
	return agentcore.Usage{}, false, 0
}

func workerActivityOf(ev agentcore.AgentEvent) string {
	switch e := ev.(type) {
	case agentcore.ToolExecutionStartEvent:
		switch e.ToolName {
		case "read":
			return "Reading"
		case "edit", "write":
			return "Editing"
		case "bash":
			return "Running bash"
		case "grep", "find", "ls":
			return "Searching"
		case "swarm_board":
			return "Checking board"
		case "webfetch":
			return "Fetching"
		default:
			return ""
		}
	case agentcore.TurnStartEvent:
		return "Thinking"
	default:
		return ""
	}
}

func (m *Manager) finishWorker(w *worker, output, errMsg string, failed, budgetLimited bool, budgetReason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w.finishedAt = time.Now()
	w.activity = ""
	if output != "" {
		w.lastOutput = output
	}
	if w.state == WorkerKilled {
		return
	}
	if budgetLimited {
		w.state = WorkerBudgetLimited
		w.errMsg = budgetReason
		m.postBoardLocked(w.name, "coordinator", "error", budgetReason)
		return
	}
	if failed {
		w.state = WorkerFailed
		w.errMsg = errMsg
		m.postBoardLocked(w.name, "coordinator", "error", errMsg)
		return
	}
	w.state = WorkerWaiting
	w.errMsg = ""
	m.postBoardLocked(w.name, "coordinator", "result", output)
}

func (m *Manager) snapshotResult(w *worker) WorkerResult {
	m.mu.Lock()
	res := WorkerResult{
		Name:      w.name,
		State:     w.state,
		Model:     w.llm.Display(),
		Provider:  w.llm.ProviderName,
		Workspace: w.workspace,
		WorkDir:   w.workDir,
		Branch:    w.branch,
		Output:    w.lastOutput,
		Error:     w.errMsg,
		Tokens:    w.usage.InputTokens + w.usage.OutputTokens,
		CostUSD:   w.usage.EstimatedCostUSD,
	}
	if !w.startedAt.IsZero() {
		end := w.finishedAt
		if end.IsZero() {
			end = time.Now()
		}
		res.Elapsed = end.Sub(w.startedAt)
	}
	m.mu.Unlock()

	if res.Workspace == WorkspaceWorktree && res.WorkDir != "" && res.State != WorkerKilled && res.State != WorkerWorking {
		_, summary := m.inspectWorkerWorktree(w)
		res.WorktreeSummary = summary
	}
	return res
}

func defaultWorkerRunConfig(llm ResolvedLLM, tools []agentcore.AgentTool) runtime.RunConfig {
	reg := agenttool.NewToolRegistry()
	for _, t := range tools {
		_ = reg.Register(t)
	}
	var cleanup func()
	if jobs := bashJobsInTools(tools); jobs != nil {
		cleanup = jobs.KillAll
	}
	return runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         llm.Model,
			Provider:      llm.ProviderName,
			ThinkingLevel: llm.ThinkingLevel,
			Stream:        llm.Stream,
			GetAPIKey:     llm.GetAPIKey,
			ContextWindow: llm.ContextWindow,
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg},
		},
		Cleanup: cleanup,
	}
}

func bashJobsInTools(tools []agentcore.AgentTool) *agenttool.BashJobStore {
	for _, t := range tools {
		if bt, ok := t.(*agenttool.BashTool); ok && bt.Jobs != nil {
			return bt.Jobs
		}
	}
	return nil
}

func hasBoardTool(tools []agentcore.AgentTool) bool {
	for _, t := range tools {
		if t.Name() == "swarm_board" {
			return true
		}
	}
	return false
}

func workerSystemPrompt(name, workDir string, ws WorkspaceMode, branch string, hasBoard bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are swarm worker %q collaborating with a coordinator and peer workers.\n", name)
	fmt.Fprintf(&b, "Working directory: %s\n", workDir)
	if ws == WorkspaceWorktree && branch != "" {
		fmt.Fprintf(&b, "Isolation: dedicated git worktree on branch %s (based on a baseline that includes uncommitted changes).\n", branch)
	}
	b.WriteString("You cannot spawn further sub-agents or swarm workers. ")
	if hasBoard {
		b.WriteString("Use swarm_board to read peer updates or share key findings. ")
	}
	b.WriteString("Complete your assigned brief thoroughly and return a concise, self-contained final report.")
	return b.String()
}

// WaitForShutdown joins any workers still unwinding after Close's bounded
// wait, before the caller snapshots or removes the shared worktree.
func (m *Manager) WaitForShutdown(ctx context.Context) error {
	m.mu.Lock()
	var waits []chan struct{}
	for _, w := range m.workers {
		if w.done != nil {
			waits = append(waits, w.done)
		}
	}
	m.mu.Unlock()
	for _, done := range waits {
		select {
		case <-done:
		case <-ctx.Done():
			// Completion takes precedence when both signals are ready.
			select {
			case <-done:
			default:
				return ctx.Err()
			}
		}
	}
	return nil
}
