package replayer

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// ownCommands is the index of the open test's own MySQL recordings the
// own-call check reads (integrations.OwnRepeatRead), each filed under its
// command's type (commandType): the matcher never answers a command with a
// recording of another type, so a command reads only the test's recordings
// of its type, never every recording the test owns.
var ownCommands = integrations.NewOwnIndex(models.MySQL, func(mk *models.Mock) (string, bool) {
	if len(mk.Spec.MySQLRequests) == 0 {
		return "", false
	}
	return commandType(mk.Spec.MySQLRequests[0].PacketBundle), true
})

// commandType is a command's type, "" for one with no header.
func commandType(b mysql.PacketBundle) string {
	if b.Header == nil {
		return ""
	}
	return b.Header.Type
}

// ownRepeats are the recordings of own, the open test's own MySQL
// recordings of the command's type, answered or not, that the command
// matches as the matcher judges it under exact serving, in the order the
// matcher finds them, at most limit of them (0: all). The own-call check
// (integrations.OwnRepeatRead) asks for one; a command that then missed with
// the background hidden, one call more than the test recorded, for all of
// them: how often the test recorded it. The match is a dry one
// (matchOptions.probed) on a view that holds only own and the connection's
// recordings (its prepared statements, and a CLOSE it made between tests):
// it consumes nothing, binds no statement id and sends no served event. Each
// own recording it finds is passed over by the next, and the first it finds
// that is not the test's own ends it: the matcher prefers that recording to
// every own one left, so the command is its, not one more of the test's. Any
// recorded CLOSE matches a live one by its header alone, so the test's CLOSE
// of another statement matches a live CLOSE too, below the pool's CLOSE of
// the live statement: that one ends the scan, and the pool answers it.
func ownRepeats(ctx context.Context, req mysql.Request, db integrations.MockMemDb, own []*models.Mock, decodeCtx *wire.DecodeContext, noiseEngine *mocknoise.Engine, userBodyNoise map[string][]string, limit int) []*models.Mock {
	return ownRepeatsWithOpts(ctx, req, db, own, decodeCtx, noiseEngine, userBodyNoise, limit, false)
}

// ownExactRepeats returns only the open test's own recordings that match req
// EXACTLY (never app-made or Unclear look-alikes). A cheap O(1)-per-mock
// prefilter eliminates non-equal candidates before invoking the matcher so
// drifted workloads (e.g. 1,000 INSERTs with fresh UUIDs) pay near-zero cost.
func ownExactRepeats(ctx context.Context, req mysql.Request, db integrations.MockMemDb, own []*models.Mock, decodeCtx *wire.DecodeContext, noiseEngine *mocknoise.Engine, userBodyNoise map[string][]string, limit int) []*models.Mock {
	if len(own) == 0 {
		return nil
	}
	filtered := prefilterExactOwnCandidates(req, own)
	if len(filtered) == 0 {
		return nil
	}
	return ownRepeatsWithOpts(ctx, req, db, filtered, decodeCtx, noiseEngine, userBodyNoise, limit, true)
}

func prefilterExactOwnCandidates(req mysql.Request, own []*models.Mock) []*models.Mock {
	if req.Header == nil {
		return own
	}
	var out []*models.Mock
	switch req.Header.Type {
	case "COM_QUERY":
		act, ok := req.Message.(*mysql.QueryPacket)
		if !ok || act == nil {
			return own
		}
		actNorm := sqlStatementIdentity(act.Query)
		for _, mk := range own {
			if mk == nil || len(mk.Spec.MySQLRequests) == 0 {
				continue
			}
			exp, ok := mk.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
			if !ok || exp == nil {
				continue
			}
			if exp.Query == act.Query || sqlStatementIdentity(exp.Query) == actNorm {
				out = append(out, mk)
			}
		}
		return out
	case "COM_STMT_EXECUTE":
		act, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || act == nil {
			return own
		}
		actHasAttrOrLegacy := len(act.LegacyParameters) > 0
		if !actHasAttrOrLegacy {
			for i := range act.Parameters {
				if act.Parameters[i].Name != "" {
					actHasAttrOrLegacy = true
					break
				}
			}
		}
		for _, mk := range own {
			if mk == nil || len(mk.Spec.MySQLRequests) == 0 {
				continue
			}
			exp, ok := mk.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
			if !ok || exp == nil {
				continue
			}
			// Never drop candidates when query attributes (e.g. traceparent) or
			// legacy parameter layouts may be present: let the full exact-only
			// matcher inspect statement parameters accurately.
			if actHasAttrOrLegacy || len(exp.LegacyParameters) > 0 || len(exp.Parameters) != len(act.Parameters) {
				if actHasAttrOrLegacy || len(exp.LegacyParameters) > 0 {
					out = append(out, mk)
					continue
				}
				// Different parameter count with possible trailing query attributes on exp.
				expHasNamed := false
				for i := range exp.Parameters {
					if exp.Parameters[i].Name != "" {
						expHasNamed = true
						break
					}
				}
				if expHasNamed {
					out = append(out, mk)
				}
				continue
			}
			expHasNamed := false
			for i := range exp.Parameters {
				if exp.Parameters[i].Name != "" {
					expHasNamed = true
					break
				}
			}
			if expHasNamed {
				out = append(out, mk)
				continue
			}
			match := true
			for i := range act.Parameters {
				av, ev := act.Parameters[i].Value, exp.Parameters[i].Value
				switch a := av.(type) {
				case string:
					if e, ok := ev.(string); ok && a != e {
						match = false
					}
				case []byte:
					if e, ok := ev.([]byte); ok && !bytes.Equal(a, e) {
						match = false
					}
				case int64:
					if e, ok := ev.(int64); ok && a != e {
						match = false
					}
				case int32:
					if e, ok := ev.(int32); ok && a != e {
						match = false
					}
				case int16:
					if e, ok := ev.(int16); ok && a != e {
						match = false
					}
				case int8:
					if e, ok := ev.(int8); ok && a != e {
						match = false
					}
				case uint64:
					if e, ok := ev.(uint64); ok && a != e {
						match = false
					}
				case uint32:
					if e, ok := ev.(uint32); ok && a != e {
						match = false
					}
				case uint16:
					if e, ok := ev.(uint16); ok && a != e {
						match = false
					}
				case uint8:
					if e, ok := ev.(uint8); ok && a != e {
						match = false
					}
				case float64:
					if e, ok := ev.(float64); ok && a != e {
						match = false
					}
				case float32:
					if e, ok := ev.(float32); ok && a != e {
						match = false
					}
				case bool:
					if e, ok := ev.(bool); ok && a != e {
						match = false
					}
				case int:
					if e, ok := ev.(int); ok && a != e {
						match = false
					}
				}
				if !match {
					break
				}
			}
			if match {
				out = append(out, mk)
			}
		}
		return out
	case "COM_INIT_DB":
		act, ok := req.Message.(*mysql.InitDBPacket)
		if !ok || act == nil {
			return own
		}
		for _, mk := range own {
			if mk == nil || len(mk.Spec.MySQLRequests) == 0 {
				continue
			}
			exp, ok := mk.Spec.MySQLRequests[0].Message.(*mysql.InitDBPacket)
			if ok && exp != nil && exp.Schema == act.Schema {
				out = append(out, mk)
			}
		}
		return out
	case "COM_STMT_PREPARE":
		act, ok := req.Message.(*mysql.StmtPreparePacket)
		if !ok || act == nil {
			return own
		}
		actNorm := sqlStatementIdentity(act.Query)
		for _, mk := range own {
			if mk == nil || len(mk.Spec.MySQLRequests) == 0 {
				continue
			}
			exp, ok := mk.Spec.MySQLRequests[0].Message.(*mysql.StmtPreparePacket)
			if ok && exp != nil && (exp.Query == act.Query || sqlStatementIdentity(exp.Query) == actNorm) {
				out = append(out, mk)
			}
		}
		return out
	case "COM_STMT_SEND_LONG_DATA":
		act, ok := req.Message.(*mysql.StmtSendLongDataPacket)
		if !ok || act == nil {
			return own
		}
		for _, mk := range own {
			if mk == nil || len(mk.Spec.MySQLRequests) == 0 {
				continue
			}
			exp, ok := mk.Spec.MySQLRequests[0].Message.(*mysql.StmtSendLongDataPacket)
			if ok && exp != nil && exp.ParameterID == act.ParameterID && bytes.Equal(exp.Data, act.Data) {
				out = append(out, mk)
			}
		}
		return out
	default:
		return own
	}
}

func ownRepeatsWithOpts(ctx context.Context, req mysql.Request, db integrations.MockMemDb, own []*models.Mock, decodeCtx *wire.DecodeContext, noiseEngine *mocknoise.Engine, userBodyNoise map[string][]string, limit int, exactOnly bool) []*models.Mock {
	if len(own) == 0 {
		return nil
	}
	view := answeredOnly{MockMemDb: db, mocks: own}
	ownSet := make(map[*models.Mock]struct{}, len(own))
	for _, mk := range own {
		ownSet[mk] = struct{}{}
	}
	opts := matchOptions{
		refused:   make(map[*models.Mock]struct{}),
		exactOnly: exactOnly,
	}
	var out []*models.Mock
	for limit == 0 || len(out) < limit {
		var probed *models.Mock
		opts.probed = &probed
		if _, _, _, err := matchCommandWith(ctx, zap.NewNop(), req, view, decodeCtx, noiseEngine, userBodyNoise, opts); err != nil || probed == nil {
			return out
		}
		// A connection's recording the scan reads too is no recording of
		// the test's, and the matcher prefers it to the own ones left.
		if _, ok := ownSet[probed]; !ok {
			return out
		}
		out = append(out, probed)
		opts.refused[probed] = struct{}{}
	}
	return out
}

// answeredOnly is the store ownRepeats matches a command on: the open test's
// own recordings of its type as its only per-test mocks, under exact
// serving, with the connection's prepared statements read from the store;
// no test window (it reports exact serving, so the matcher zeroes any
// window the store reports), no session, start-up or background recording,
// and no consume (the dry match reaches none).
type answeredOnly struct {
	integrations.MockMemDb
	mocks []*models.Mock
}

func (answeredOnly) ExactServing() bool { return true }

// isProbeMockDb marks answeredOnly as a dry-run probe store so probes never
// consume per-set notice keys or mutate table-pair / masked-pair memory.
func (answeredOnly) isProbeMockDb() bool { return true }

// Keep implements integrations.ParserKeep: the store's, so a parser's data
// kept through the dry match is the store's.
func (a answeredOnly) Keep(slot any, mk func() any) (any, bool) {
	return integrations.Keep(a.MockMemDb, slot, mk)
}

func (a answeredOnly) InFlightIntoOpenTest(m *models.Mock) bool {
	return integrations.InFlightIntoOpenTest(a.MockMemDb, m)
}

func (a answeredOnly) dynamicValSourceDb() integrations.MockMemDb {
	return a.MockMemDb
}

func (a answeredOnly) MockReplaySession() bool {
	return integrations.MockReplaySession(a.MockMemDb)
}

var _ integrations.MockReplaySessionReader = answeredOnly{}

func (a answeredOnly) GetPerTestMocksInWindow() ([]*models.Mock, error)  { return a.mocks, nil }
func (a answeredOnly) GetFilteredMocksInWindow() ([]*models.Mock, error) { return a.mocks, nil }
func (a answeredOnly) GetFilteredMocks() ([]*models.Mock, error)         { return a.mocks, nil }
func (answeredOnly) GetSessionMocks() ([]*models.Mock, error)            { return nil, nil }
func (answeredOnly) GetUnFilteredMocks() ([]*models.Mock, error)         { return nil, nil }
func (answeredOnly) GetStartupMocks() ([]*models.Mock, error)            { return nil, nil }
func (answeredOnly) GetStartupMocksByKind(models.Kind) ([]*models.Mock, error) {
	return nil, nil
}
func (answeredOnly) GetSessionScopedMocks() ([]*models.Mock, error) { return nil, nil }
func (answeredOnly) GetSessionMocksInWindow(time.Time, time.Time) ([]*models.Mock, error) {
	return nil, nil
}
func (answeredOnly) UpdateUnFilteredMock(*models.Mock, *models.Mock) bool { return false }
func (answeredOnly) DeleteFilteredMock(models.Mock) bool                  { return false }
func (answeredOnly) DeleteUnFilteredMock(models.Mock) bool                { return false }
func (answeredOnly) DeleteStartupMock(models.Mock) bool                   { return false }
func (answeredOnly) MarkMockAsUsed(models.Mock) bool                      { return false }

// ownNoiseMarkedRepeats returns own recordings whose request matches req
// strictly except for fields explicitly marked as noise on the recording
// (ReqBodyNoise) or in userBodyNoise. Used for spent own read fallbacks so
// unmarked changed values remain refused while noise-marked fields stay served.
func ownNoiseMarkedRepeats(req mysql.Request, own []*models.Mock, decodeCtx *wire.DecodeContext, userBodyNoise map[string][]string) []*models.Mock {
	if req.Header == nil || len(own) == 0 {
		return nil
	}
	slotNoisy := func(m *models.Mock, isQuery bool, k int) bool {
		if mysqlMockSlotMarkedNoise(m, isQuery, k) {
			return true
		}
		if len(userBodyNoise) == 0 {
			return false
		}
		idx := strconv.Itoa(k)
		var paths []string
		if isQuery {
			paths = []string{"body.query.literals." + idx, "query.literals." + idx}
		} else {
			paths = []string{"body.params." + idx, "params." + idx, "body.parameters." + idx + ".value", "parameters." + idx + ".value"}
		}
		for _, p := range paths {
			if _, ok := userBodyNoise[p]; ok {
				return true
			}
		}
		return false
	}
	var out []*models.Mock
	switch req.Header.Type {
	case comQuery:
		act, _ := req.Message.(*mysql.QueryPacket)
		if act == nil || act.Query == "" {
			return nil
		}
		liveShape := extractQueryShape(sqlStatementIdentity(act.Query))
		if liveShape == nil || !liveShape.ok {
			return nil
		}
		for _, mk := range own {
			if mk == nil || len(mk.Spec.MySQLRequests) == 0 || (len(mk.Spec.ReqBodyNoise) == 0 && len(userBodyNoise) == 0) {
				continue
			}
			exp, _ := mk.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
			if exp == nil || exp.Query == "" {
				continue
			}
			recShape := extractQueryShape(sqlStatementIdentity(exp.Query))
			if recShape == nil || !recShape.ok || recShape.template != liveShape.template || recShape.comments != liveShape.comments || len(recShape.literals) != len(liveShape.literals) {
				continue
			}
			ok := true
			for k := range liveShape.literals {
				if recShape.literals[k] == liveShape.literals[k] {
					continue
				}
				if !slotNoisy(mk, true, k) {
					ok = false
					break
				}
			}
			if ok {
				out = append(out, mk)
			}
		}
	case comStmtExecute:
		act, _ := req.Message.(*mysql.StmtExecutePacket)
		if act == nil {
			return nil
		}
		liveSQL := ""
		if decodeCtx != nil {
			liveSQL = decodeCtx.StmtIDToQuery[act.StatementID]
		}
		if liveSQL == "" {
			liveSQL = req.StoredQuery()
		}
		liveNorm := sqlStatementIdentity(liveSQL)
		liveParams := executeOwnParameters(act, -1)
		for _, mk := range own {
			if mk == nil || len(mk.Spec.MySQLRequests) == 0 || (len(mk.Spec.ReqBodyNoise) == 0 && len(userBodyNoise) == 0) {
				continue
			}
			exp, _ := mk.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
			if exp == nil {
				continue
			}
			recNorm := sqlStatementIdentity(mk.Spec.MySQLRequests[0].StoredQuery())
			if liveNorm != "" && recNorm != "" && !strings.EqualFold(liveNorm, recNorm) {
				continue
			}
			recParams := exp.Parameters[:recordedAttributesFrom(exp, act, true, len(liveParams))]
			if len(recParams) != len(liveParams) {
				continue
			}
			checkTypes := typesSentByBoth(exp, act)
			ok := true
			for k := range liveParams {
				if sameMySQLParamExact(recParams[k], liveParams[k], checkTypes) {
					continue
				}
				if !slotNoisy(mk, false, k) {
					ok = false
					break
				}
			}
			if ok {
				out = append(out, mk)
			}
		}
	}
	return out
}
