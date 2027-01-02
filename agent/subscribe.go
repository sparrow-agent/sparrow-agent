package agent

type eventSubscriber struct {
	id uint64
	fn func(Event)
}

// Subscribe registers fn to receive all public Events emitted by this Session
// (including StreamEvents/StreamContent events, queue updates, approvals,
// compactions, AppendUsage, and AgentSettled). Calling the returned function
// unsubscribes fn idempotently. Safe for concurrent use; callbacks run outside
// Session internal locks so listeners may safely inspect Session state or call
// Abort.
func (s *Session) Subscribe(fn func(Event)) (unsubscribe func()) {
	if fn == nil {
		return func() {}
	}
	s.subMu.Lock()
	s.nextSubID++
	id := s.nextSubID
	s.subs = append(s.subs, eventSubscriber{id: id, fn: fn})
	s.subMu.Unlock()

	return func() {
		s.subMu.Lock()
		defer s.subMu.Unlock()
		for i, sub := range s.subs {
			if sub.id == id {
				s.subs = append(s.subs[:i], s.subs[i+1:]...)
				return
			}
		}
	}
}

func (s *Session) setRunEventListener(fn func(Event)) {
	s.subMu.Lock()
	s.runOnEvent = fn
	s.subMu.Unlock()
}

// takeRunEventListener atomically retrieves and clears the active per-run
// event listener so a settling run never clobbers a subsequent run's listener.
func (s *Session) takeRunEventListener() func(Event) {
	s.subMu.Lock()
	fn := s.runOnEvent
	s.runOnEvent = nil
	s.subMu.Unlock()
	return fn
}

// emitEventWithListener delivers ev to extraFn (if non-nil) and all
// session-level subscribers without touching s.runOnEvent. Events are dropped
// once the session has closed.
func (s *Session) emitEventWithListener(extraFn func(Event), ev Event) {
	if ev == nil || s.isClosed() {
		return
	}
	s.subMu.RLock()
	var listeners []func(Event)
	if len(s.subs) > 0 {
		listeners = make([]func(Event), len(s.subs))
		for i, sub := range s.subs {
			listeners[i] = sub.fn
		}
	}
	s.subMu.RUnlock()

	if extraFn != nil {
		safeInvokeEvent(extraFn, ev)
	}
	for _, fn := range listeners {
		safeInvokeEvent(fn, ev)
	}
}

// emitEvent delivers ev to the active per-run listener (if any) and all
// session-level subscribers, running callbacks outside all Session locks and
// isolating panics so a misbehaving listener cannot disrupt runLoop or drop
// AgentSettled. Events are dropped once the session has closed.
func (s *Session) emitEvent(ev Event) {
	if ev == nil || s.isClosed() {
		return
	}
	s.subMu.RLock()
	runFn := s.runOnEvent
	var listeners []func(Event)
	if len(s.subs) > 0 {
		listeners = make([]func(Event), len(s.subs))
		for i, sub := range s.subs {
			listeners[i] = sub.fn
		}
	}
	s.subMu.RUnlock()

	if runFn != nil {
		safeInvokeEvent(runFn, ev)
	}
	for _, fn := range listeners {
		safeInvokeEvent(fn, ev)
	}
}

func (s *Session) hasEventConsumer() bool {
	s.subMu.RLock()
	has := s.runOnEvent != nil || len(s.subs) > 0
	s.subMu.RUnlock()
	return has
}

func (s *Session) isClosed() bool {
	s.stateMu.Lock()
	closed := s.state == stateClosed
	s.stateMu.Unlock()
	return closed
}

func safeInvokeEvent(fn func(Event), ev Event) {
	defer func() {
		_ = recover()
	}()
	fn(ev)
}
