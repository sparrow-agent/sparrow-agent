package review

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/verification"
	"github.com/sparrow-agent/sparrow-agent/internal/workspace"
)

const (
	defaultGateMaxRetries = 2
	defaultGateTimeout    = 3 * time.Minute
	gatePlanID            = "delivery-gate"
)

// GateConfig configures the automatic DeliveryGate that verifies Go edits when
// an agent attempts to finish a run.
type GateConfig struct {
	// Cwd is the effective tool root where go build/go test execute (the
	// candidate worktree in worktree mode, otherwise the project directory).
	Cwd string
	// Level is minimal, standard, or thorough (default standard).
	Level string
	// Evidence optionally supplies an external evidence store; a fresh store is
	// created when nil.
	Evidence *verification.EvidenceStore
	// MaxRetries bounds model remediation bounces per run (default 2; negative
	// disables bounces).
	MaxRetries int
	// Timeout bounds each individual build/test/race command (default 3m).
	Timeout time.Duration
	// IsTrusted authorizes executing repository code (go build/go test run
	// arbitrary package code). Nil or false always skips verification.
	IsTrusted func() bool
	// OnNotice is called (outside the gate lock) when the gate bounces a failure
	// back to the agent.
	OnNotice func(string)
	// Snap, when non-nil, supplies write/edit/semantic_edit change notifications
	// for evidence invalidation and non-git change tracking. Listeners are
	// additive and never overwrite Snap.OnChange.
	Snap *agenttool.FileSnapshotRecorder
}

// GateOutcome summarizes the final gate evaluation for a run. Ran is true only
// when verification commands actually executed; Skipped marks a deliberate skip
// (such as an untrusted workspace with Go changes).
type GateOutcome struct {
	Ran      bool
	Skipped  bool
	Passed   bool
	Summary  string
	Retries  int
	Packages []string
	Risks    []RiskFlag
}

// DeliveryGate verifies changed Go packages at natural run end via an OnStop
// adapter (see internal/cli/run). It never swallows GetFollowUpMessages, so
// steering and scheduled reminders are consumed before the gate runs.
type DeliveryGate struct {
	mu            sync.Mutex
	cfg           GateConfig
	evidence      *verification.EvidenceStore
	base          *workspace.Baseline
	mutated       map[string]struct{}
	mutationSeq   uint64
	retries       int
	lastCheckedID string
	lastFailCause string
	bouncedActive bool
	lastOutcome   *GateOutcome
	onNotice      func(string)
}

// NewDeliveryGate creates a DeliveryGate with sane defaults.
func NewDeliveryGate(cfg GateConfig) *DeliveryGate {
	if strings.TrimSpace(cfg.Level) == "" {
		cfg.Level = "standard"
	}
	cfg.Level = strings.ToLower(strings.TrimSpace(cfg.Level))
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = defaultGateMaxRetries
	} else if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultGateTimeout
	}
	if cfg.Cwd != "" {
		cfg.Cwd = canonicalPath(filepath.Clean(cfg.Cwd))
	}
	evStore := cfg.Evidence
	if evStore == nil {
		evStore = verification.NewEvidenceStore()
	}
	g := &DeliveryGate{
		cfg:      cfg,
		evidence: evStore,
		mutated:  make(map[string]struct{}),
		onNotice: cfg.OnNotice,
	}
	if cfg.Snap != nil {
		cfg.Snap.AddChangeListener(func(path string) {
			g.RecordMutationPath(path)
			g.evidence.InvalidateAll()
		})
	}
	return g
}

// EvidenceStore returns the store holding recorded verification evidence.
func (g *DeliveryGate) EvidenceStore() *verification.EvidenceStore {
	if g == nil {
		return nil
	}
	return g.evidence
}

// SetOnNotice sets or clears the callback invoked when the gate bounces a
// failure back to the agent.
func (g *DeliveryGate) SetOnNotice(fn func(string)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.onNotice = fn
}

// BeginRun resets per-run gate state and captures a fresh immutable baseline
// (HEAD plus existing dirty tracked/untracked state, so pre-existing user edits
// are excluded from this run's diff). Call it once at the start of each
// top-level user run before any agent tools execute.
func (g *DeliveryGate) BeginRun(ctx context.Context) {
	if g == nil {
		return
	}
	var base *workspace.Baseline
	if g.cfg.Cwd != "" {
		if b, err := workspace.CaptureBaseline(ctx, g.cfg.Cwd, workspace.BaselineOptions{}); err == nil {
			base = b
		}
	}
	g.evidence.InvalidateAll()
	g.mu.Lock()
	g.base = base
	g.mutated = make(map[string]struct{})
	g.mutationSeq++
	g.retries = 0
	g.lastCheckedID = ""
	g.lastFailCause = ""
	g.bouncedActive = false
	g.lastOutcome = nil
	g.mu.Unlock()
}

// RecordMutationPath records a touched file path (absolute or relative to Cwd).
// Paths outside Cwd are ignored.
func (g *DeliveryGate) RecordMutationPath(path string) {
	if g == nil {
		return
	}
	rel, ok := g.relPathInCwd(path)
	if !ok {
		return
	}
	g.mu.Lock()
	if g.mutated == nil {
		g.mutated = make(map[string]struct{})
	}
	g.mutated[rel] = struct{}{}
	g.mutationSeq++
	g.mu.Unlock()
}

func (g *DeliveryGate) relPathInCwd(path string) (string, bool) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", false
	}
	rel := path
	if filepath.IsAbs(path) {
		if g.cfg.Cwd == "" {
			return "", false
		}
		r, err := filepath.Rel(g.cfg.Cwd, canonicalPath(path))
		if err != nil {
			return "", false
		}
		rel = r
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return rel, true
}

// LastSummary returns the concise summary of the most recent gate evaluation
// in the current run, or "" when no verification was needed (read-only / no Go
// changes).
func (g *DeliveryGate) LastSummary() string {
	out := g.LastOutcome()
	if out == nil {
		return ""
	}
	return out.Summary
}

// LastOutcome returns a copy of the most recent gate outcome, or nil.
func (g *DeliveryGate) LastOutcome() *GateOutcome {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lastOutcome == nil {
		return nil
	}
	cp := *g.lastOutcome
	cp.Packages = append([]string(nil), cp.Packages...)
	cp.Risks = append([]RiskFlag(nil), cp.Risks...)
	return &cp
}

// Check evaluates the current candidate diff at natural run end. It returns
// (guidance, true) to bounce a hard failure back to the agent (at most MaxRetries
// times per run), or ("", false) to let the run settle. It never runs go build
// or go test in an untrusted workspace.
func (g *DeliveryGate) Check(ctx context.Context) (string, bool) {
	if g == nil || ctx.Err() != nil || !hasGoMod(g.cfg.Cwd) {
		return "", false
	}

	ps, candSnapID, pkgs, seqBefore := g.collectCandidate(ctx)
	if len(pkgs) == 0 {
		// The agent may have reverted its own edits back to the run baseline;
		// clear any earlier failure summary so the run is not reported as failed.
		g.mu.Lock()
		if g.lastOutcome != nil && g.lastOutcome.Ran && g.lastCheckedID != candSnapID {
			g.lastCheckedID = candSnapID
			g.lastOutcome = &GateOutcome{
				Passed:  true,
				Summary: "✓ Delivery changes reverted to run baseline; no net changes left to verify",
			}
		}
		g.mu.Unlock()
		return "", false
	}

	g.mu.Lock()
	alreadyChecked := candSnapID == g.lastCheckedID && g.lastOutcome != nil
	bouncedPending := g.bouncedActive
	lastCause := g.lastFailCause
	retriesUsed := g.retries
	isTrusted := g.cfg.IsTrusted
	level := g.cfg.Level
	maxRetries := g.cfg.MaxRetries
	timeout := g.cfg.Timeout
	cwd := g.cfg.Cwd
	g.mu.Unlock()

	if alreadyChecked {
		if bouncedPending {
			summary := fmt.Sprintf("⚠ Delivery gate unresolved after %d fix request(s) (code unchanged since failed check): %s", retriesUsed, lastCause)
			g.mu.Lock()
			g.bouncedActive = false
			g.lastOutcome = &GateOutcome{
				Ran:      true,
				Passed:   false,
				Summary:  summary,
				Retries:  retriesUsed,
				Packages: append([]string(nil), pkgs...),
			}
			g.mu.Unlock()
		}
		return "", false
	}

	if isTrusted == nil || !isTrusted() {
		summary := "⚠ Delivery review skipped: workspace is not trusted, so go build/go test were not run on changed Go packages " + strings.Join(pkgs, ", ") + " (use /trust or restart with --approve to verify)."
		g.recordOutcome(candSnapID, &GateOutcome{
			Ran:      false,
			Skipped:  true,
			Passed:   false,
			Summary:  summary,
			Packages: pkgs,
		})
		return "", false
	}

	baseSnapID := "base-direct"
	patchDig := ""
	if ps != nil {
		baseSnapID = ps.BaselineID
		patchDig = ps.Digest()
	}

	var (
		hardFailures []string
		infraIssues  []string
		softNotes    []string
	)

	runCrit := func(id, title, verifierName string, v verification.Verifier) ([]verification.Evidence, bool) {
		vctx, cancel := context.WithTimeout(ctx, timeout)
		evs, runErr := v.Run(vctx, verification.VerifyRequest{
			BaseSnapshotID:      baseSnapID,
			CandidateSnapshotID: candSnapID,
			PatchDigest:         patchDig,
			ValidationPlanID:    gatePlanID,
			WorkingDir:          cwd,
			// ArtifactDir intentionally empty: keep digests/summaries only and
			// never leak log files onto disk.
			Criterion: verification.Criterion{
				ID:       id,
				Title:    title,
				Verifier: verifierName,
				Args:     pkgs,
				Required: true,
			},
		})
		timedOut := errors.Is(vctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancel()
		g.evidence.RecordAll(evs...)
		if runErr != nil {
			infraIssues = append(infraIssues, fmt.Sprintf("%s verifier error: %v", verifierName, runErr))
			return evs, false
		}
		ok := len(evs) > 0
		for _, ev := range evs {
			switch {
			case timedOut || ev.Status == verification.StatusCancelled || ev.Status == verification.StatusInfrastructureError:
				ok = false
				infraIssues = append(infraIssues, fmt.Sprintf("%s (%s): %s", id, statusLabel(timedOut, ev.Status), evSummary(ev)))
			case ev.Status == verification.StatusFailed:
				ok = false
				hardFailures = append(hardFailures, fmt.Sprintf("%s %s: %s", verifierName, strings.Join(pkgs, " "), evSummary(ev)))
			case ev.Status == verification.StatusInconclusive || ev.Status == verification.StatusSkipped:
				softNotes = append(softNotes, id+": "+evSummary(ev))
			}
			if !ev.IsEffectivePass(candSnapID) && ev.Status == verification.StatusPassed {
				ok = false
				infraIssues = append(infraIssues, fmt.Sprintf("%s evidence did not match current candidate snapshot", id))
			}
		}
		return evs, ok
	}

	buildOK := false
	_, buildOK = runCrit("build", "go build "+strings.Join(pkgs, " "), "build", verification.BuildVerifier{})

	testOK := false
	testEffectivePass := false
	if buildOK && ctx.Err() == nil && level != "minimal" {
		testOK = true
		_, testOK = runCrit("go_test", "go test -json -count=1 "+strings.Join(pkgs, " "), "go_test", verification.GoTestVerifier{})
		testEffectivePass = testOK && g.evidence.HasEffectivePass(candSnapID, "go_test")
	}

	raceOK := false
	raceEffectivePass := false
	raceSkippedNote := false
	if buildOK && testOK && level == "thorough" && ctx.Err() == nil {
		if supported, why := raceSupported(); !supported {
			raceSkippedNote = true
			softNotes = append(softNotes, "race not run: "+why)
		} else {
			raceOK = true
			_, raceOK = runCrit("race", "go test -race -json -count=1 "+strings.Join(pkgs, " "), "race", verification.GoTestVerifier{Race: true})
			raceEffectivePass = raceOK && g.evidence.HasEffectivePass(candSnapID, "race")
		}
	}

	risks := AnalyzeRisks(ps, raceEffectivePass)
	var riskKinds []string
	seenRisk := map[string]bool{}
	for _, rf := range risks {
		switch rf.Kind {
		case "test_weakened":
			hardFailures = append(hardFailures, fmt.Sprintf("test_weakened (%s): %s", rf.Location, rf.Message))
		case "test_metrics_changed":
			softNotes = append(softNotes, rf.Location+": "+rf.Message)
		default:
			if (rf.Severity == "high" || rf.Severity == "medium") && !seenRisk[rf.Kind] {
				seenRisk[rf.Kind] = true
				riskKinds = append(riskKinds, rf.Kind)
			}
		}
	}
	softNotes = uniqueStrings(softNotes)
	sort.Strings(riskKinds)

	if ctx.Err() != nil {
		return "", false
	}

	// Detect concurrent edits (including Bash writes) that happened while checks
	// were running: their evidence must not be treated as current.
	_, afterSnapID, _, seqAfter := g.collectCandidate(ctx)
	changedDuringCheck := seqAfter != seqBefore || afterSnapID != candSnapID
	if changedDuringCheck {
		g.evidence.InvalidateCandidate(candSnapID)
	}

	retries, notice, summary, block, guidance := func() (int, string, string, bool, string) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.lastCheckedID = candSnapID
		g.bouncedActive = false
		retries := g.retries

		switch {
		case changedDuringCheck:
			return retries, "", "⚠ Delivery verification inconclusive: files changed during verification, so prior evidence was marked stale (not bounced).", false, ""
		case len(infraIssues) > 0:
			reason := firstShortReason(infraIssues)
			return retries, "", fmt.Sprintf("⚠ Delivery verification could not complete (timeout/environment issue, not bounced to agent): %s", reason), false, ""
		case len(hardFailures) > 0 && g.retries < maxRetries:
			g.retries++
			attempt := g.retries
			reason := firstShortReason(hardFailures)
			g.bouncedActive = true
			g.lastFailCause = strings.Join(hardFailures, "; ")
			s := fmt.Sprintf("⚠ Delivery gate failed — asking agent to fix (%d/%d): %s", attempt, maxRetries, reason)
			return attempt, s, "", true, formatGateRemediationPrompt(pkgs, hardFailures, risks)
		case len(hardFailures) > 0:
			s := fmt.Sprintf("⚠ Delivery gate unresolved after %d retries: %s", retries, firstShortReason(hardFailures))
			return retries, "", s, false, ""
		}

		var checks string
		if level == "minimal" {
			checks = "go build"
		} else if testEffectivePass {
			checks = "go build & go test"
		} else {
			checks = "go build (go test inconclusive/skipped)"
		}
		if level == "thorough" {
			if raceEffectivePass {
				checks += " & -race"
			} else if raceSkippedNote {
				checks += " (race unavailable)"
			}
		}
		s := fmt.Sprintf("✓ Verified: %s PASS (%d pkg)", checks, len(pkgs))
		if !testEffectivePass && level != "minimal" {
			s = fmt.Sprintf("✓ Build verified (go test had no effective pass — no tests or all skipped; %d pkg)", len(pkgs))
		}
		if len(softNotes) > 0 {
			s += " · " + strings.Join(shortList(softNotes, 3), "; ")
		}
		if len(riskKinds) > 0 {
			s += " · risks: " + strings.Join(riskKinds, ", ")
		}
		return retries, "", s, false, ""
	}()

	// Persist the outcome for non-bounce paths and for bounce paths alike so
	// LastSummary always reflects the latest verification state.
	outcomePassed := block == false && len(hardFailures) == 0 && len(infraIssues) == 0 && !changedDuringCheck
	g.mu.Lock()
	switch {
	case summary != "":
		g.lastOutcome = &GateOutcome{Ran: true, Passed: outcomePassed, Summary: summary, Retries: retries, Packages: append([]string(nil), pkgs...), Risks: risks}
	case notice != "":
		g.lastOutcome = &GateOutcome{Ran: true, Passed: false, Summary: notice, Retries: retries, Packages: append([]string(nil), pkgs...), Risks: risks}
	}
	g.mu.Unlock()

	if block {
		g.mu.Lock()
		cb := g.onNotice
		g.mu.Unlock()
		if cb != nil {
			cb(notice)
		}
		return guidance, true
	}
	return "", false
}

func (g *DeliveryGate) recordOutcome(checkedID string, out *GateOutcome) {
	g.mu.Lock()
	g.lastCheckedID = checkedID
	g.lastOutcome = out
	g.mu.Unlock()
}

// collectCandidate returns the cwd-scoped PatchSet since run start (nil outside
// git), the deterministic content-derived CandidateSnapshotID, the affected Go
// package patterns relative to cwd, and the mutation sequence number.
func (g *DeliveryGate) collectCandidate(ctx context.Context) (*workspace.PatchSet, string, []string, uint64) {
	cwd := g.cfg.Cwd
	g.mu.Lock()
	base := g.base
	mutatedCopy := make([]string, 0, len(g.mutated))
	for p := range g.mutated {
		mutatedCopy = append(mutatedCopy, p)
	}
	seq := g.mutationSeq
	g.mu.Unlock()

	pathSet := make(map[string]struct{}, len(mutatedCopy))
	for _, p := range mutatedCopy {
		pathSet[p] = struct{}{}
	}

	var scopedPS *workspace.PatchSet
	if base != nil {
		if diffPS, err := workspace.DiffAgainstBaseline(ctx, base, base.RepoRoot, "candidate"); err == nil {
			var changes []workspace.FileChange
			for _, ch := range diffPS.Changes {
				abs := filepath.Join(base.RepoRoot, filepath.FromSlash(ch.Path))
				relToCwd, rerr := filepath.Rel(cwd, abs)
				if rerr != nil || relToCwd == ".." || strings.HasPrefix(relToCwd, ".."+string(filepath.Separator)) {
					continue
				}
				ch.Path = filepath.ToSlash(relToCwd)
				if ch.OldPath != "" {
					oldAbs := filepath.Join(base.RepoRoot, filepath.FromSlash(ch.OldPath))
					if oldRel, oerr := filepath.Rel(cwd, oldAbs); oerr == nil {
						ch.OldPath = filepath.ToSlash(oldRel)
					}
				}
				changes = append(changes, ch)
				pathSet[ch.Path] = struct{}{}
			}
			scopedPS = &workspace.PatchSet{BaselineID: base.ID, CandidateID: "candidate", Changes: changes}
		}
	}

	allPaths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		allPaths = append(allPaths, p)
	}
	sort.Strings(allPaths)

	pkgs := affectedGoPackages(cwd, allPaths)

	if base == nil {
		var changes []workspace.FileChange
		for _, p := range allPaths {
			data, err := os.ReadFile(filepath.Join(cwd, filepath.FromSlash(p)))
			if err != nil {
				continue
			}
			changes = append(changes, workspace.FileChange{
				Kind: workspace.ChangeModify, Path: p,
				BeforeBytes: data, AfterBytes: data,
			})
		}
		if len(changes) > 0 {
			scopedPS = &workspace.PatchSet{BaselineID: "non-git", CandidateID: "candidate", Changes: changes}
		}
	}

	// Deterministic content digest: never time.Now() based. Two evaluations over
	// identical content produce the same CandidateSnapshotID.
	h := sha256.New()
	baseID := "non-git"
	if base != nil {
		baseID = base.ID
	}
	fmt.Fprintf(h, "%s\n", baseID)
	for _, p := range allPaths {
		fmt.Fprintf(h, "%s\x00", p)
		data, err := os.ReadFile(filepath.Join(cwd, filepath.FromSlash(p)))
		if err != nil {
			h.Write([]byte("<missing>"))
		} else {
			h.Write(data)
		}
		h.Write([]byte{0})
	}
	candSnapID := "cand-" + hex.EncodeToString(h.Sum(nil))[:16]
	return scopedPS, candSnapID, pkgs, seq
}

func canonicalPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err == nil {
		return filepath.Join(parent, filepath.Base(p))
	}
	return p
}

func hasGoMod(cwd string) bool {
	if cwd == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(cwd, "go.mod"))
	return err == nil && st.Mode().IsRegular()
}

func affectedGoPackages(cwd string, relPaths []string) []string {
	if len(relPaths) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var pkgs []string
	for _, p := range relPaths {
		slash := filepath.ToSlash(filepath.Clean(p))
		base := filepath.Base(slash)
		if base == "go.mod" || base == "go.sum" {
			return []string{"./..."}
		}
		if !strings.HasSuffix(slash, ".go") {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(slash))
		pkg := "./" + dir
		if dir == "." || dir == "" {
			pkg = "."
		}
		if cwd != "" {
			if info, err := os.Stat(filepath.Join(cwd, filepath.FromSlash(dir))); err != nil || !info.IsDir() {
				continue
			}
		}
		if !seen[pkg] {
			seen[pkg] = true
			pkgs = append(pkgs, pkg)
		}
	}
	sort.Strings(pkgs)
	return pkgs
}

func raceSupported() (bool, string) {
	if runtime.GOOS == "windows" {
		return false, "race detector is not supported on Windows"
	}
	if os.Getenv("CGO_ENABLED") == "0" {
		return false, "CGO_ENABLED=0 disables the race detector"
	}
	return true, ""
}

func statusLabel(timedOut bool, s verification.Status) string {
	if timedOut {
		return "timeout"
	}
	return string(s)
}

func evSummary(ev verification.Evidence) string {
	s := strings.TrimSpace(ev.Summary)
	if s == "" && ev.Ledger != nil && len(ev.Ledger.FailedTests) > 0 {
		s = "failed tests: " + strings.Join(ev.Ledger.FailedTests, ", ")
	}
	if s == "" {
		s = fmt.Sprintf("exit code %d", ev.ExitCode)
	}
	if len(s) > 500 {
		s = s[:500] + "…"
	}
	return s
}

func firstShortReason(items []string) string {
	if len(items) == 0 {
		return ""
	}
	r := strings.Join(strings.Fields(items[0]), " ")
	if len(r) > 160 {
		r = r[:160] + "…"
	}
	return r
}

func formatGateRemediationPrompt(pkgs []string, failures []string, risks []RiskFlag) string {
	var b strings.Builder
	b.WriteString("Automatic delivery verification gate failed for changed Go package(s): [")
	b.WriteString(strings.Join(pkgs, ", "))
	b.WriteString("].\nFix the root cause below before finishing (do not skip tests or delete coverage just to pass):\n")
	for _, f := range failures {
		fmt.Fprintf(&b, "- %s\n", f)
	}
	seenWeaken := false
	for _, rf := range risks {
		if rf.Kind == "test_weakened" && !seenWeaken {
			seenWeaken = true
			fmt.Fprintf(&b, "- Do not weaken existing tests (%s: %s). Restore coverage and fix the underlying behavior.\n", rf.Location, rf.Message)
		}
	}
	out := b.String()
	if len(out) > 4000 {
		out = out[:4000] + "\n…(truncated)\n"
	}
	return out
}

func shortList(in []string, max int) []string {
	if len(in) <= max {
		return in
	}
	out := append([]string(nil), in[:max]...)
	out = append(out, fmt.Sprintf("+%d more", len(in)-max))
	return out
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
