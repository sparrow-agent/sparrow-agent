// This file makes replDeps satisfy cli.Host: the accessor and mutator methods
// let the /goal, /btw, /status and REPL logic reach the session's collaborators
// and mutable state through the cli.Host contract rather than the concrete
// aggregate. The compile-time assertion below fails the build if replDeps drifts
// out of conformance.
package repl

import (
	"bufio"
	"sync"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/hooks"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
)

var _ cli.Host = (*replDeps)(nil)

func (d *replDeps) Store() *session.Store                      { return d.store }
func (d *replDeps) Header() session.SessionHeader              { return d.header }
func (d *replDeps) AgentCtx() *agentcore.AgentContext          { return d.agentCtx }
func (d *replDeps) Live() *cli.LiveConfig                      { return d.live }
func (d *replDeps) Registry() *agenttool.ToolRegistry          { return d.reg }
func (d *replDeps) Reminders() *runtime.ReminderRegistry       { return d.reminders }
func (d *replDeps) Slash() *runtime.SlashRegistry              { return d.slash }
func (d *replDeps) Creds() *provider.CredentialStore           { return d.creds }
func (d *replDeps) Notifier() *plugin.EventNotifier            { return d.notifier }
func (d *replDeps) NotifierHandle() func(agentcore.AgentEvent) { return d.notifierHandle() }
func (d *replDeps) Trust() *trust.Manager                      { return d.trust }
func (d *replDeps) Goal() *agenttool.GoalState                 { return d.goal }
func (d *replDeps) Telemetry() *cli.TelemetryHolder            { return d.telemetry }
func (d *replDeps) Dispatcher() *hooks.Dispatcher              { return d.dispatcher }
func (d *replDeps) HookDeps() run.HookDeps                     { return d.hookDeps }
func (d *replDeps) Cwd() string                                { return d.cwd }
func (d *replDeps) Input() *bufio.Reader                       { return d.in }
func (d *replDeps) ConfirmMu() *sync.Mutex                     { return d.confirmMu }

func (d *replDeps) CurLeaf() string {
	if d.persistMu != nil {
		d.persistMu.Lock()
		defer d.persistMu.Unlock()
	}
	return d.curLeaf
}

func (d *replDeps) SetCurLeaf(id string) {
	if d.persistMu != nil {
		d.persistMu.Lock()
		defer d.persistMu.Unlock()
	}
	d.curLeaf = id
}

func (d *replDeps) Persisted() int {
	if d.persistMu != nil {
		d.persistMu.Lock()
		defer d.persistMu.Unlock()
	}
	return d.persisted
}

func (d *replDeps) SetPersisted(n int) {
	if d.persistMu != nil {
		d.persistMu.Lock()
		defer d.persistMu.Unlock()
	}
	d.persisted = n
}

func (d *replDeps) MsgEntryIDs() []string {
	if d.persistMu != nil {
		d.persistMu.Lock()
		defer d.persistMu.Unlock()
	}
	return append([]string(nil), d.msgEntryIDs...)
}

func (d *replDeps) SetMsgEntryIDs(ids []string) {
	if d.persistMu != nil {
		d.persistMu.Lock()
		defer d.persistMu.Unlock()
	}
	d.msgEntryIDs = append([]string(nil), ids...)
}

func (d *replDeps) LastBtw() *agentcore.AgentContext       { return d.lastBtw }
func (d *replDeps) SetLastBtw(ctx *agentcore.AgentContext) { d.lastBtw = ctx }
func (d *replDeps) LastBtwBase() int                       { return d.lastBtwBase }
func (d *replDeps) SetLastBtwBase(n int)                   { d.lastBtwBase = n }
