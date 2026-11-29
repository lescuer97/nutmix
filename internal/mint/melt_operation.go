package mint

// Nonzero-sized identity objects cannot alias while an older operation retains
// them. No persisted generation or permanent per-quote cache is needed.
type meltIdentity byte

type meltOperationEntry struct {
	reservation *meltIdentity
	fence       *meltIdentity
	refs        int
}

type meltOperation struct {
	entry       *meltOperationEntry
	reservation *meltIdentity
	fence       *meltIdentity
	quote       string
}

func (m *Mint) beginMeltOperation(quote string) *meltOperation {
	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	if m.meltOperations == nil {
		m.meltOperations = make(map[string]*meltOperationEntry)
	}
	entry := m.meltOperations[quote]
	if entry == nil {
		entry = &meltOperationEntry{reservation: new(meltIdentity), fence: new(meltIdentity), refs: 0}
		m.meltOperations[quote] = entry
	}
	entry.refs++
	return &meltOperation{entry: entry, reservation: entry.reservation, fence: entry.fence, quote: quote}
}

func (m *Mint) endMeltOperation(op *meltOperation) {
	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	op.entry.refs--
	if op.entry.refs == 0 {
		delete(m.meltOperations, op.quote)
		if len(m.meltOperations) == 0 {
			m.meltOperations = nil
		}
	}
}

// All methods below require transitionMu. Capture immediately before the
// initial transaction so a reservation between pin creation and reading cannot
// associate the read with an older generation.
func (op *meltOperation) captureLocked() {
	op.reservation = op.entry.reservation
	op.fence = op.entry.fence
}

func (op *meltOperation) currentLocked() bool {
	return op.reservation == op.entry.reservation && op.fence == op.entry.fence
}

func (op *meltOperation) reservedLocked() {
	op.entry.reservation = new(meltIdentity)
	op.captureLocked()
}

// A failed commit whose rollback cannot establish failure may have installed a
// new reservation. Fence outstanding operations without claiming a successful
// reservation generation. Newly pinned readers establish state afresh.
func (op *meltOperation) fenceLocked() {
	op.entry.fence = new(meltIdentity)
}
