package dynamicval

const (
	// MaxScalarTokenMemoEntries bounds the number of distinct header values
	// memoized during a single OriginIndexBuilder build. Once the cap is
	// reached, additional distinct values bypass the cache and fall straight
	// through to KnownSet.Add*ScalarAndTokens.
	MaxScalarTokenMemoEntries = 256

	// maxScalarTokenMemoValueLen skips memoizing unusually long header values
	// so the cache stays bounded in bytes as well as entry count.
	maxScalarTokenMemoValueLen = 256
)

type scalarCompactCalEntry struct {
	hash uint64
	tok  compactCalToken
}

type scalarTokenMemoEntry struct {
	hashes      []uint64
	compactCals []scalarCompactCalEntry
	dates       []uint64
	phraseWords []uint64
	recPhrases  []uint64
}

// ScalarTokenMemo caches the pure per-value hash outputs of
// AddRequestScalarAndTokens / AddAnswerScalarAndTokens for up to
// MaxScalarTokenMemoEntries repeated short header values while building an
// origin index. A memo is owned by a single builder (under its lock) or a
// single worker goroutine and is dropped on Freeze/Abort so zero memory is
// retained after indexing completes.
type ScalarTokenMemo struct {
	entries map[string]scalarTokenMemoEntry
	scratch *KnownSet
	bytes   int64
}

// NewScalarTokenMemo returns an empty bounded ScalarTokenMemo.
func NewScalarTokenMemo() *ScalarTokenMemo {
	return &ScalarTokenMemo{}
}

// Len returns the number of cached header values (at most MaxScalarTokenMemoEntries).
func (m *ScalarTokenMemo) Len() int {
	if m == nil {
		return 0
	}
	return len(m.entries)
}

// EstimatedBytes returns the approximate build-time heap bytes held by m.
func (m *ScalarTokenMemo) EstimatedBytes() int64 {
	if m == nil {
		return 0
	}
	return m.bytes
}

// AddRequestScalarAndTokens indexes v into s as a request scalar+tokens value,
// using m to avoid repeatedly tokenizing identical header values.
func (m *ScalarTokenMemo) AddRequestScalarAndTokens(s *KnownSet, v string) {
	m.addScalarAndTokens(s, v, false)
}

// AddAnswerScalarAndTokens indexes v into s as an answer scalar+tokens value,
// using m to avoid repeatedly tokenizing identical header values.
func (m *ScalarTokenMemo) AddAnswerScalarAndTokens(s *KnownSet, v string) {
	m.addScalarAndTokens(s, v, true)
}

func (m *ScalarTokenMemo) addScalarAndTokens(s *KnownSet, v string, isAnswer bool) {
	if s == nil || s.frozen.Load() || v == "" {
		return
	}
	if m == nil || len(v) > maxScalarTokenMemoValueLen {
		s.addScalarAndTokens(v, isAnswer)
		return
	}
	if entry, ok := m.entries[v]; ok {
		if m.applyEntry(s, &entry, isAnswer) {
			return
		}
		// Target KnownSet had a non-zero recordedAt clock; fall back to the
		// full clock-aware path so compact calendar filtering stays identical.
		s.addScalarAndTokens(v, isAnswer)
		return
	}
	if len(m.entries) >= MaxScalarTokenMemoEntries {
		s.addScalarAndTokens(v, isAnswer)
		return
	}
	if m.scratch == nil {
		m.scratch = NewKnownSet()
	} else {
		m.scratch.Reset()
	}
	m.scratch.addScalarAndTokens(v, isAnswer)
	// Never cache any input that triggered a phrase cut; fall back directly.
	if m.scratch.phraseIndexCut || m.scratch.recordedPhraseCut || m.scratch.phraseCutReason != "" {
		m.scratch.Reset()
		s.addScalarAndTokens(v, isAnswer)
		return
	}
	entry := extractScalarMemoEntry(m.scratch, isAnswer)
	m.scratch.Reset()
	if m.entries == nil {
		m.entries = make(map[string]scalarTokenMemoEntry, 32)
	}
	m.entries[v] = entry
	m.bytes += int64(len(v)) + 64 +
		int64(len(entry.hashes)+len(entry.dates)+len(entry.phraseWords)+len(entry.recPhrases))*8 +
		int64(len(entry.compactCals))*24
	if !m.applyEntry(s, &entry, isAnswer) {
		s.addScalarAndTokens(v, isAnswer)
	}
}

func extractScalarMemoEntry(src *KnownSet, isAnswer bool) scalarTokenMemoEntry {
	var e scalarTokenMemoEntry
	if len(src.flags) > 0 {
		e.hashes = make([]uint64, 0, len(src.flags))
		for h := range src.flags {
			e.hashes = append(e.hashes, h)
		}
	}
	if len(src.compactCal) > 0 {
		e.compactCals = make([]scalarCompactCalEntry, 0, len(src.compactCal))
		for h, tok := range src.compactCal {
			e.compactCals = append(e.compactCals, scalarCompactCalEntry{hash: h, tok: tok})
		}
	}
	var srcDates map[uint64]struct{}
	if isAnswer {
		srcDates = src.answerDates
	} else {
		srcDates = src.reqDates
	}
	if len(srcDates) > 0 {
		e.dates = make([]uint64, 0, len(srcDates))
		for h := range srcDates {
			e.dates = append(e.dates, h)
		}
	}
	if len(src.phraseWordFlags) > 0 {
		e.phraseWords = make([]uint64, 0, len(src.phraseWordFlags))
		for h := range src.phraseWordFlags {
			e.phraseWords = append(e.phraseWords, h)
		}
	}
	if len(src.recordedPhrases) > 0 {
		e.recPhrases = make([]uint64, 0, len(src.recordedPhrases))
		for h := range src.recordedPhrases {
			e.recPhrases = append(e.recPhrases, h)
		}
	}
	return e
}

func (m *ScalarTokenMemo) applyEntry(s *KnownSet, e *scalarTokenMemoEntry, isAnswer bool) bool {
	bit := originBitRecorded
	if isAnswer {
		bit = originBitOutside | originBitRecorded
	}
	s.mu.Lock()
	if s.frozen.Load() {
		s.mu.Unlock()
		return true
	}
	if !s.recordedAt.IsZero() && len(e.compactCals) > 0 {
		s.mu.Unlock()
		return false
	}
	if len(e.hashes) > 0 {
		if s.flags == nil {
			s.flags = make(map[uint64]uint8, len(e.hashes))
		}
		for _, h := range e.hashes {
			s.flags[h] |= bit
		}
	}
	if len(e.compactCals) > 0 {
		if s.compactCal == nil {
			s.compactCal = make(map[uint64]compactCalToken, len(e.compactCals))
		}
		for _, cc := range e.compactCals {
			s.compactCal[cc.hash] = cc.tok
		}
	}
	if len(e.dates) > 0 {
		if isAnswer {
			if s.answerDates == nil {
				s.answerDates = make(map[uint64]struct{}, len(e.dates))
			}
			for _, h := range e.dates {
				s.answerDates[h] = struct{}{}
			}
		} else {
			if s.reqDates == nil {
				s.reqDates = make(map[uint64]struct{}, len(e.dates))
			}
			for _, h := range e.dates {
				s.reqDates[h] = struct{}{}
			}
		}
	}
	if len(e.phraseWords) > 0 {
		if s.phraseWordFlags == nil {
			s.phraseWordFlags = make(map[uint64]uint8, len(e.phraseWords))
		}
		for _, h := range e.phraseWords {
			s.phraseWordFlags[h] |= bit
		}
	}
	if len(e.recPhrases) > 0 {
		if s.recordedPhrases == nil {
			s.recordedPhrases = make(map[uint64]struct{}, len(e.recPhrases))
		}
		for _, h := range e.recPhrases {
			s.recordedPhrases[h] = struct{}{}
		}
	}
	s.mu.Unlock()
	return true
}
