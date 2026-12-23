package replayer

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// mysqlLearnedDelta carries noise, clocks, and variables learned during a
// MySQL round-F learn pairing so updateMockWithLearned attaches them to the
// consumed mock copy for persistence.
type mysqlLearnedDelta struct {
	noise     map[string][]string
	clocks    map[string]models.ClockOffset
	variables models.MockVariables
}

// mysqlLearnOpKeyAndShape extracts the exact structural operation key and
// learnable value leaves for a MySQL command packet. Only same-operation
// commands (identical command type and normalized SQL template / statement
// identity + parameter arity) can ever pair during the learn round.
func mysqlLearnOpKeyAndShape(bundle *mysql.PacketBundle, liveQuery string) (string, learn.Shape, bool) {
	if bundle == nil || bundle.Header == nil {
		return "", learn.Shape{}, false
	}
	raw, ok := mysqlRequestBody(bundle, -1, liveQuery)
	if !ok || len(raw) == 0 {
		return "", learn.Shape{}, false
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", learn.Shape{}, false
	}

	var opKey string
	switch bundle.Header.Type {
	case mysql.CommandStatusToString(mysql.COM_QUERY), mysql.CommandStatusToString(mysql.COM_STMT_PREPARE):
		qobj, _ := doc["query"].(map[string]any)
		tmpl, _ := qobj["template"].(string)
		if tmpl == "" {
			// Unparseable SQL has no template; never pair across raw SQL.
			return "", learn.Shape{}, false
		}
		opKey = bundle.Header.Type + "|" + tmpl
	case mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE):
		exec, _ := bundle.Message.(*mysql.StmtExecutePacket)
		if exec == nil {
			return "", learn.Shape{}, false
		}
		stmtID := sqlStatementIdentity(liveQuery)
		if stmtID == "" {
			stmtID = sqlStatementIdentity(bundle.StoredQuery())
		}
		if stmtID == "" {
			return "", learn.Shape{}, false
		}
		opKey = fmt.Sprintf("%s|%s|%d", bundle.Header.Type, strings.ToLower(stmtID), len(exec.Parameters))
	case mysql.CommandStatusToString(mysql.COM_STMT_SEND_LONG_DATA):
		p, _ := bundle.Message.(*mysql.StmtSendLongDataPacket)
		if p == nil {
			return "", learn.Shape{}, false
		}
		opKey = fmt.Sprintf("%s|%d", bundle.Header.Type, p.ParameterID)
	default:
		return "", learn.Shape{}, false
	}

	leaves := make(map[string]learn.Leaf)
	flattenMySQLLeaves(doc, "", leaves)
	if len(leaves) == 0 {
		return "", learn.Shape{}, false
	}
	return opKey, learn.Shape{Leaves: leaves}, true
}

// isMySQLLearnableLeaf reports whether a canonical MySQL request-body field
// path is a learnable dynamic value (literal, bind parameter value, query
// attribute, or long-data payload). Structural fields such as query.template,
// parameters.N.type, and parameters.N.unsigned are NEVER learned.
func isMySQLLearnableLeaf(path string) bool {
	switch {
	case strings.HasPrefix(path, "query.literals."):
		return true
	case strings.HasPrefix(path, "attributes."):
		return true
	case path == "data" || strings.HasPrefix(path, "data."):
		return true
	case strings.HasPrefix(path, "parameters."):
		rest := strings.TrimPrefix(path, "parameters.")
		idx := strings.IndexByte(rest, '.')
		if idx <= 0 {
			return false
		}
		suffix := rest[idx+1:]
		return suffix == "value" || strings.HasPrefix(suffix, "value.")
	default:
		return false
	}
}

func flattenMySQLLeaves(v any, prefix string, out map[string]learn.Leaf) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			flattenMySQLLeaves(child, next, out)
		}
	case []any:
		for i, child := range x {
			next := strconv.Itoa(i)
			if prefix != "" {
				next = prefix + "." + next
			}
			flattenMySQLLeaves(child, next, out)
		}
	case string:
		if isMySQLLearnableLeaf(prefix) {
			out["body."+prefix] = learn.Leaf{Path: "body." + prefix, Noise: prefix, Type: learn.String, Value: x}
		}
	case float64:
		if isMySQLLearnableLeaf(prefix) {
			out["body."+prefix] = learn.Leaf{Path: "body." + prefix, Noise: prefix, Type: learn.Number, Value: strconv.FormatFloat(x, 'f', -1, 64)}
		}
	case bool:
		if isMySQLLearnableLeaf(prefix) {
			out["body."+prefix] = learn.Leaf{Path: "body." + prefix, Noise: prefix, Type: learn.Bool, Value: strconv.FormatBool(x)}
		}
	case nil:
		if isMySQLLearnableLeaf(prefix) {
			out["body."+prefix] = learn.Leaf{Path: "body." + prefix, Noise: prefix, Type: learn.Null, Value: "null"}
		}
	}
}

// tryMySQLLearn attempts round-F pairing via learn.Tracker when exact MySQL
// matching missed on dynamic values (timestamps, UUIDs, request IDs). It
// pairs ONLY candidates with the exact same structural operation key and
// classifies every drifted value leaf with learn.ClassifyFollowing; any
// unaccounted leaf refuses the candidate (fail closed).
func tryMySQLLearn(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	pool []*models.Mock,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	userBodyNoise map[string][]string,
	testsOwn func(*models.Mock) bool,
	resolveQuery func(*models.Mock) string,
	arrived time.Time,
) (*models.Mock, *mysql.Response, mysqlLearnedDelta) {
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, mysqlLearnedDelta{}
	}
	tracker := learn.TrackerFrom(ctx)
	if tracker == nil || tracker.LearnEnded() || len(pool) == 0 {
		return nil, nil, mysqlLearnedDelta{}
	}
	liveQuery := ""
	if exec, ok := req.Message.(*mysql.StmtExecutePacket); ok && exec != nil && decodeCtx != nil {
		liveQuery = decodeCtx.StmtIDToQuery[exec.StatementID]
	}
	liveOp, liveShape, ok := mysqlLearnOpKeyAndShape(&req.PacketBundle, liveQuery)
	if !ok {
		return nil, nil, mysqlLearnedDelta{}
	}

	// Prefer the open test's own unconsumed recordings first, then pool.
	// Deduplicate by pointer and name because pool merges perTest, session,
	// and connection tiers which can contain the same mock twice during learn.
	var ownCands, otherCands []*models.Mock
	seenPtr := make(map[*models.Mock]struct{}, len(pool))
	seenName := make(map[string]struct{}, len(pool))
	for _, m := range pool {
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 || len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		if _, dup := seenPtr[m]; dup {
			continue
		}
		seenPtr[m] = struct{}{}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				continue
			}
			seenName[m.Name] = struct{}{}
		}
		if m.Spec.MySQLRequests[0].Header == nil || m.Spec.MySQLRequests[0].Header.Type != req.Header.Type {
			continue
		}
		if testsOwn != nil && testsOwn(m) {
			ownCands = append(ownCands, m)
		} else {
			otherCands = append(otherCands, m)
		}
	}
	if len(ownCands)+len(otherCands) == 0 {
		return nil, nil, mysqlLearnedDelta{}
	}

	if arrived.IsZero() {
		arrived = time.Now()
	}
	var staged []*models.Mock
	if sr, ok := mockDb.(integrations.StagedReader); ok && sr != nil {
		staged = sr.StagedMocks()
	}
	windows, _ := mockDb.(integrations.TestWindows)
	_, earlier, _, _, _ := tracker.Places()
	dc := tracker.DriftsOf(ctx)

	// Pre-index data-plane recordings from staged ∪ pool sorted by request time
	// once so windowFor finds each candidate's previous call in O(log N) instead
	// of scanning staged+pool linearly per candidate (O(N^2)).
	var prevEvents []*models.Mock
	prevEventsBuilt := false
	buildPrevEvents := func() {
		if prevEventsBuilt {
			return
		}
		prevEventsBuilt = true
		prevEvents = make([]*models.Mock, 0, len(staged)+len(pool))
		for _, s := range staged {
			if s != nil && !s.Spec.ReqTimestampMock.IsZero() && !s.IsProtocolPhase() {
				prevEvents = append(prevEvents, s)
			}
		}
		for _, s := range pool {
			if s != nil && !s.Spec.ReqTimestampMock.IsZero() && !s.IsProtocolPhase() {
				prevEvents = append(prevEvents, s)
			}
		}
		sort.Slice(prevEvents, func(i, j int) bool {
			return prevEvents[i].Spec.ReqTimestampMock.Before(prevEvents[j].Spec.ReqTimestampMock)
		})
	}

	windowFor := func(cand *models.Mock, isOwn bool) *learn.Window {
		buildPrevEvents()
		to := cand.Spec.ReqTimestampMock
		idx := 0
		if !to.IsZero() {
			idx = sort.Search(len(prevEvents), func(i int) bool {
				return !prevEvents[i].Spec.ReqTimestampMock.Before(to)
			})
		}
		if isOwn && !tracker.ClientTests() {
			if oc := tracker.NewOwnCall(cand, nil, windows); oc != nil {
				for j := idx - 1; j >= 0; j-- {
					if j&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
						return nil
					}
					oc.See(prevEvents[j])
					if !oc.At().IsZero() {
						break
					}
				}
				return oc.Window(arrived)
			}
		}
		prev := learn.NewPreviousCall(cand)
		for j := idx - 1; j >= 0; j-- {
			if j&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
				return nil
			}
			prev.See(prevEvents[j])
			if !prev.At().IsZero() {
				break
			}
		}
		return tracker.CallWindowFrom(prev.At(), cand, arrived)
	}

	type matchedCand struct {
		mock    *models.Mock
		delta   mysqlLearnedDelta
		drifted []string
	}
	evalTier := func(tier []*models.Mock, isOwn bool) (matchedCand, int, []string) {
		var found matchedCand
		var names []string
		count := 0
		bestDrift := 0
		for idx, cand := range tier {
			if idx&0x3ff == 0 && ctx != nil && ctx.Err() != nil {
				return matchedCand{}, 0, nil
			}
			candBundle := &cand.Spec.MySQLRequests[0].PacketBundle
			candQuery := candBundle.StoredQuery()
			if candQuery == "" && resolveQuery != nil {
				candQuery = resolveQuery(cand)
			}
			candOp, candShape, ok := mysqlLearnOpKeyAndShape(candBundle, candQuery)
			if !ok || candOp != liveOp {
				continue
			}
			// Must have the exact same set of leaf keys and compatible leaf types.
			if len(candShape.Leaves) != len(liveShape.Leaves) {
				continue
			}
			nc := util.NewNoiseChecker(cand.Noise)
			var drifted []string
			structuralMismatch := false
			for path, recLeaf := range candShape.Leaves {
				liveLeaf, exists := liveShape.Leaves[path]
				if !exists || liveLeaf.Type != recLeaf.Type {
					structuralMismatch = true
					break
				}
				if liveLeaf.Value == recLeaf.Value {
					continue
				}
				// Skip fields already excused by user noise, learned noise, or mock redaction.
				noiseKey := strings.ToLower(recLeaf.Noise)
				if _, covered := userBodyNoise[noiseKey]; covered {
					continue
				}
				if _, covered := cand.Spec.ReqBodyNoise[noiseKey]; covered {
					continue
				}
				if nc != nil && nc.IsNoisy(recLeaf.Value) {
					continue
				}
				drifted = append(drifted, path)
			}
			if structuralMismatch || len(drifted) == 0 {
				continue
			}
			sort.Strings(drifted)

			win := windowFor(cand, isOwn)
			if ctx != nil && ctx.Err() != nil {
				return matchedCand{}, 0, nil
			}
			classified := learn.ClassifyFollowing(dc, drifted, liveShape, candShape, cand.Spec.ReqTimestampMock, earlier, nil, nil, win, nil)
			if len(classified) != len(drifted) {
				continue
			}

			var delta mysqlLearnedDelta
			allAllowed := true
			for _, item := range classified {
				path := item.Recorded.Path
				noiseKey := item.Recorded.Noise
				if noiseKey == "" {
					noiseKey = strings.TrimPrefix(path, "body.")
				}
				switch item.Kind {
				case learn.KindNoise, learn.KindEcho:
					if delta.noise == nil {
						delta.noise = make(map[string][]string)
					}
					delta.noise[noiseKey] = nil
				case learn.KindClockOffset:
					if item.Offset != nil {
						if delta.clocks == nil {
							delta.clocks = make(map[string]models.ClockOffset)
						}
						delta.clocks[path] = *item.Offset
					} else {
						allAllowed = false
					}
				case learn.KindClockRead:
					if item.Read != nil {
						if delta.clocks == nil {
							delta.clocks = make(map[string]models.ClockOffset)
						}
						delta.clocks[path] = *item.Read
					} else {
						allAllowed = false
					}
				case learn.KindVariable:
					if delta.variables == nil {
						delta.variables = make(models.MockVariables)
					}
					varName := "var_" + strings.ReplaceAll(noiseKey, ".", "_")
					delta.variables[varName] = models.MockVariable{
						Recorded: item.Recorded.Value,
						Use:      []string{path},
					}
				default:
					allAllowed = false
				}
				if !allAllowed {
					break
				}
			}
			if !allAllowed {
				if logger != nil {
					reasons := make([]string, 0, len(classified))
					for _, item := range classified {
						reasons = append(reasons, fmt.Sprintf("%s=%s(%s)", item.Recorded.Path, item.Kind, item.Why))
					}
					logger.Debug("MySQL learn round refused candidate drift classification",
						zap.String("mock", cand.Name),
						zap.Strings("drifted", drifted),
						zap.Strings("classified", reasons),
						zap.Bool("has_window", win != nil))
				}
				continue
			}
			// Prefer the strictly minimal-drift candidate (matching learn.Pair):
			// a recording that differs only in updated_at (1 field) beats a
			// sibling row differing in key+url+end_time+updated_at (4 fields),
			// while ties at the minimum drift count are strictly refused.
			if count == 0 || len(drifted) < bestDrift {
				bestDrift = len(drifted)
				count = 1
				names = []string{cand.Name}
				found = matchedCand{mock: cand, delta: delta, drifted: drifted}
			} else if len(drifted) == bestDrift {
				count++
				names = append(names, cand.Name)
			}
		}
		if ctx != nil && ctx.Err() != nil {
			return matchedCand{}, 0, nil
		}
		return found, count, names
	}

	// Evaluate the open test's own candidates first, then the pool only if no
	// own candidate paired. Within either tier, refuse whenever >1 candidate
	// classifies so two recordings differing in key+timestamp can never pair
	// crosswise and learn the key as noise.
	for _, tc := range []struct {
		tier  []*models.Mock
		isOwn bool
	}{
		{tier: ownCands, isOwn: true},
		{tier: otherCands, isOwn: false},
	} {
		if len(tc.tier) == 0 {
			continue
		}
		found, count, names := evalTier(tc.tier, tc.isOwn)
		if count > 1 {
			if logger != nil {
				logger.Debug("MySQL learn round refused ambiguous pairing",
					zap.String("op", liveOp),
					zap.Strings("candidates", names))
			}
			return nil, nil, mysqlLearnedDelta{}
		}
		if count == 1 {
			if logger != nil {
				logger.Debug("MySQL learn round paired drifted command",
					zap.String("mock", found.mock.Name),
					zap.String("op", liveOp),
					zap.Strings("drifted", found.drifted))
			}
			return found.mock, &found.mock.Spec.MySQLResponses[0], found.delta
		}
	}

	return nil, nil, mysqlLearnedDelta{}
}

// applyMySQLLearnedDelta merges learned clocks and variables onto spec copy.
func applyMySQLLearnedDelta(spec *models.MockSpec, delta mysqlLearnedDelta) {
	if len(delta.clocks) > 0 {
		merged := make(map[string]models.ClockOffset, len(spec.Clocks)+len(delta.clocks))
		maps.Copy(merged, spec.Clocks)
		maps.Copy(merged, delta.clocks)
		spec.Clocks = merged
	}
	if len(delta.variables) > 0 {
		merged := make(models.MockVariables, len(spec.Variables)+len(delta.variables))
		maps.Copy(merged, spec.Variables)
		maps.Copy(merged, delta.variables)
		spec.Variables = merged
	}
}
