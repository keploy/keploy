package mocknoise

// MaskedPathTokenCandidate holds one candidate recording whose path differs in
// a single segment.
type MaskedPathTokenCandidate[T any] struct {
	Item         T
	RecordedSeg  string
	LiveSeg      string
	MarkedMasked bool
}

// NoiseMarksPathSegment reports whether mockNoise marks seg as masked.
func NoiseMarksPathSegment(mockNoise []string, seg string) bool {
	return false
}

// FieldNoiseMarksPlace reports whether fieldMarks names place.
func FieldNoiseMarksPlace(fieldMarks []string, place string) bool {
	return false
}

// MaskedPlaceAction is the outcome of EvaluateMaskedPlaceToken.
type MaskedPlaceAction uint8

const (
	// MaskedPlacePassThrough leaves matching behavior unchanged.
	MaskedPlacePassThrough MaskedPlaceAction = iota
	// MaskedPlaceServe selects Item.
	MaskedPlaceServe
	// MaskedPlaceRefuse refuses the candidate.
	MaskedPlaceRefuse
)

// MaskedPlaceCandidate holds one candidate recording at a masked place.
type MaskedPlaceCandidate[T any] struct {
	Item         T
	BindingKey   string
	RecordedSeg  string
	LiveSeg      string
	MarkedMasked bool
}

// MaskedPlaceTokenInput supplies inputs to EvaluateMaskedPlaceToken.
type MaskedPlaceTokenInput[T any] struct {
	TestID               string
	PlaceShapeKey        string
	LiveCredentials      []string
	RecordedCredentials  []string
	LiveInOtherRecording func(liveSeg string) bool
	Candidates           []MaskedPlaceCandidate[T]
	State                *MaskedPlaceBindState
}

// MaskedPlaceDecision is returned by EvaluateMaskedPlaceToken.
type MaskedPlaceDecision[T any] struct {
	Action                 MaskedPlaceAction
	Item                   T
	Reason                 string
	BoundUnverifiedWarning bool
}

// MaskedPlaceBindState holds optional per-session state.
type MaskedPlaceBindState struct{}

// NewMaskedPlaceBindState creates an empty state holder.
func NewMaskedPlaceBindState() *MaskedPlaceBindState {
	return &MaskedPlaceBindState{}
}

// Reset clears any stored state.
func (s *MaskedPlaceBindState) Reset() {}

// ClearTest clears any state associated with testID.
func (s *MaskedPlaceBindState) ClearTest(testID string) {}

// EvaluateMaskedPlaceToken passes through without claiming or refusing.
func EvaluateMaskedPlaceToken[T any](in MaskedPlaceTokenInput[T]) MaskedPlaceDecision[T] {
	return MaskedPlaceDecision[T]{Action: MaskedPlacePassThrough}
}

// MatchMaskedIncomingPathToken passes through without selecting a candidate.
func MatchMaskedIncomingPathToken[T any](
	incomingCredentials []string,
	candidates []MaskedPathTokenCandidate[T],
) (pick T, ok bool) {
	var zero T
	return zero, false
}
