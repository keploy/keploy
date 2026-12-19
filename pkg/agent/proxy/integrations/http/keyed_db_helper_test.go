package http

import (
	"slices"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// keyedMemDb is the test double with the agent's keyed reads
// (integrations.PerTestKeyRanger, integrations.SessionKeyReader), so a call
// with the proven switch off is answered through the keyed passes
// (keyedExactBody, keyedLaxRead). A key holds the double's recordings its
// index files under it, in the double's order; filed, when set, says which
// recordings a key of requestIndex holds instead, as a store whose keys
// collide would. Its first claim is refused (failsFirstClaim). wholeReads
// counts the reads of the whole pool.
type keyedMemDb struct {
	*failsFirstClaim
	filed      func(mk *models.Mock) bool
	keyedReads int
	wholeReads int
}

func (s *keyedMemDb) holds(ix *integrations.MockIndex, key string, mk *models.Mock) bool {
	if ix == requestIndex && s.filed != nil {
		return s.filed(mk)
	}
	return slices.Contains(ix.Keys(mk), key)
}

// The double's recordings are all of the session tier (GetSessionMocks).
func (s *keyedMemDb) RangePerTestMocksWithKey(*integrations.MockIndex, string, func(*models.Mock) bool) error {
	s.keyedReads++
	return nil
}

func (s *keyedMemDb) RangeSessionMocksWithKey(ix *integrations.MockIndex, key string, fn func(*models.Mock) bool) error {
	for _, mk := range s.mocks {
		if s.holds(ix, key, mk) && !fn(mk) {
			return nil
		}
	}
	return nil
}

func (s *keyedMemDb) GetSessionMocks() ([]*models.Mock, error) {
	s.wholeReads++
	return s.failsFirstClaim.GetSessionMocks()
}

func keyedDB(mocks ...*models.Mock) *keyedMemDb {
	return &keyedMemDb{failsFirstClaim: &failsFirstClaim{mockMemDb: &mockMemDb{updateUnFilteredReturn: true, mocks: mocks}}}
}

// A heavy call answered by its own request's recordings keeps the one turn
// it took when its claim is lost to another call: it picks again in that
// turn, asking for none beside it, and gives it back once answered. The
// stateful cursor moves only for the recording served, so the retry serves
// the first of the request's recordings and the next call the second, with
// no read of the whole pool.
type failsFirstClaim struct {
	*mockMemDb
	claims int
}

func (s *failsFirstClaim) UpdateUnFilteredMock(old, updated *models.Mock) bool {
	s.claims++
	return s.claims > 1 && s.mockMemDb.UpdateUnFilteredMock(old, updated)
}

// A heavy call that picks again keeps the turn it has: asking for another
// beside it, with none free, it would wait on itself.
