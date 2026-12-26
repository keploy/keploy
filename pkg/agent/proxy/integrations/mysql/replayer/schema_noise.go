package replayer

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	// vitesslog must load before any vitess code logs: see that package.
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/lru"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"vitess.io/vitess/go/vt/sqlparser"
)

// mysqlNoiseAdapter is the MySQL implementation of mocknoise.Adapter, making
// the MySQL parser a client of the same shared schema-noise engine HTTP uses.
// MySQL has no single "request body": the drift-carrying content depends on the
// command packet, so both sides of every comparison are first serialized into a
// canonical JSON document by mysqlRequestBodyJSON and diffed with the shared
// JSON kernel. Field-path vocabulary per packet:
//
//	COM_QUERY               -> body.query.{template,literals.N,comments} [, body.attributes.<name>.* query attributes]
//	COM_STMT_PREPARE        -> body.query.{template,literals.N,comments}
//	COM_STMT_EXECUTE        -> body.parameters.N.{type,value,unsigned} [, body.attributes.<name>.*]
//	COM_STMT_SEND_LONG_DATA -> body.data (field-level body.data.* when the chunk is standalone JSON)
//
// SQL texts are literal-split (see queryBodyValue): inline static values
// resolve to per-position paths (body.query.literals.2) and a plain
// body.query entry still ignores the whole subtree. Unparseable SQL falls
// back to whole-text body.query.
//
// Packets whose payload cannot drift (PING, CLOSE, utility commands) or whose
// drift is neutralized elsewhere (handshake auth, statement ids) serialize to
// ok=false, which short-circuits the engine into a no-op for them.
//
// Like HTTP, MySQL does NOT use Engine.Learn on the match path: detected noise
// is merged onto a fresh copy in updateMock so the shared pooled mock is never
// mutated. SetLearnedNoise is implemented for interface completeness.
type mysqlNoiseAdapter struct {
	mocknoise.JSONDiffer
}

// The strict gate's live body is decoded once for all of a command's
// candidates only through DiffJSONBodies.
var _ mocknoise.JSONBodyDiffer = mysqlNoiseAdapter{}

// DiffJSONBodies is the adapter's Diff (JSONDiffer's, DetectJSONDrift) over
// the bodies as mocknoise.JSONBody, so the strict gate's live body, compared
// with every candidate of a command, is decoded once (strictGate.bodyDocFor).
func (mysqlNoiseAdapter) DiffJSONBodies(_ *models.Mock, recorded, live *mocknoise.JSONBody, known map[string][]string, typeStrict map[string]struct{}, valueChangesOnly bool, valIsNoise func(string) bool) (map[string][]string, bool) {
	return mocknoise.DetectJSONBodyDrift(recorded, live, known, typeStrict, valueChangesOnly, valIsNoise)
}

// NoiseAdapter exposes MySQL's mock-noise adapter so the top-level MySQL parser
// can hand it to the shared engine from its MockNoise() method (the adapter
// type itself stays unexported in this sub-package).
func NoiseAdapter() mocknoise.Adapter { return mysqlNoiseAdapter{} }

// RecordedBody returns the canonical JSON body of the mock's recorded request.
// Command-phase data mocks carry exactly one request; multi-request bundles
// (handshake config mocks) and non-drift-capable commands return ok=false.
func (mysqlNoiseAdapter) RecordedBody(m *models.Mock) ([]byte, bool) {
	if m == nil || len(m.Spec.MySQLRequests) != 1 {
		return nil, false
	}
	bundle := &m.Spec.MySQLRequests[0].PacketBundle
	return mysqlRequestBody(bundle, recordedStatementParams(bundle, nil, bundle.StoredQuery(), "", -1), "")
}

// recordedStatementParams is how many of a recorded COM_STMT_EXECUTE's
// parameters it is compared on: all of them when its statement (q: the query
// it recorded, mysql.MetaQuery, or its PREPARE's) or the live statement
// (liveQuery) reads its attributes (readsQueryAttributes), else as
// recordedAttributesFrom splits it against the live statement's own count
// (liveParams, -1 when not known), its statement being the live one's when q
// is liveQuery.
func recordedStatementParams(recorded *mysql.PacketBundle, live *mysql.StmtExecutePacket, q, liveQuery string, liveParams int) int {
	exec, _ := recorded.Message.(*mysql.StmtExecutePacket)
	if exec == nil {
		return -1
	}
	if readsQueryAttributes(q) || readsQueryAttributes(liveQuery) {
		return len(exec.Parameters)
	}
	e := sqlStatementIdentity(q)
	return recordedAttributesFrom(exec, live, e != "" && strings.EqualFold(e, sqlStatementIdentity(liveQuery)), liveParams)
}

// StoredNoise returns the noise learned on this mock (kind-agnostic
// MockSpec.ReqBodyNoise, same storage as every other parser).
func (mysqlNoiseAdapter) StoredNoise(m *models.Mock) map[string][]string {
	if m == nil {
		return nil
	}
	return m.Spec.ReqBodyNoise
}

// SetLearnedNoise writes merged noise back onto MockSpec.ReqBodyNoise. Unused
// on the MySQL match path (see updateMock's copy-on-learn); present for
// interface completeness.
func (mysqlNoiseAdapter) SetLearnedNoise(m *models.Mock, merged map[string][]string) {
	if m == nil {
		return
	}
	m.Spec.ReqBodyNoise = merged
}

// RecordedValueIsNoise excludes recorded values already covered by the mock's
// value-regex noise (Mock.Noise, e.g. enterprise-obfuscated secrets) so they
// are not re-flagged as schema noise — the same values paramValueEqual already
// waves through via NoiseChecker.IsNoisyValue.
func (mysqlNoiseAdapter) RecordedValueIsNoise(m *models.Mock) func(string) bool {
	if m == nil {
		return nil
	}
	nc := util.NewNoiseChecker(m.Noise)
	if nc == nil {
		return nil
	}
	return func(v string) bool { return nc.IsNoisy(v) }
}

// executeBodyNoise is the request-body noise a recorded COM_STMT_EXECUTE is
// compared with the live one under, for the schema-noise engine: noise, plus
// every parameter's type, unsigned flag and name unless both packets sent
// them (typesSentByBoth). Any other request keeps noise as it is.
func executeBodyNoise(noise map[string][]string, recorded *models.Mock, live *mysql.PacketBundle) map[string][]string {
	return widenedBodyNoise(noise, executeNoiseParams(recorded, live), nil)
}

// executeNoiseParams is how many parameters executeBodyNoise ignores the
// type, unsigned flag and name of when it compares recorded with live: the
// larger parameter count of the two COM_STMT_EXECUTEs, or -1 (none, noise
// kept as it is) when both sent their types or either is not one.
func executeNoiseParams(recorded *models.Mock, live *mysql.PacketBundle) int {
	if recorded == nil || live == nil || len(recorded.Spec.MySQLRequests) != 1 {
		return -1
	}
	act, _ := live.Message.(*mysql.StmtExecutePacket)
	exp, _ := recorded.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
	if act == nil || exp == nil || typesSentByBoth(exp, act) {
		return -1
	}
	return max(len(exp.Parameters), len(act.Parameters))
}

// widenedBodyNoise is noise as it is when n is negative and leftOut is
// empty, else a copy that also ignores the type, unsigned flag and name of
// parameters 0 to n-1 and the paths in leftOut, whatever their values.
func widenedBodyNoise(noise map[string][]string, n int, leftOut []string) map[string][]string {
	if n < 0 && len(leftOut) == 0 {
		return noise
	}
	out := make(map[string][]string, len(noise)+3*max(n, 0)+len(leftOut))
	for k, v := range noise {
		out[k] = v
	}
	for i := 0; i < n; i++ {
		for _, field := range []string{"type", "unsigned", "name"} {
			// An empty list ignores the field whatever its value.
			out["parameters."+strconv.Itoa(i)+"."+field] = []string{}
		}
	}
	for _, p := range leftOut {
		out[p] = []string{}
	}
	return out
}

// strictGate applies schemaNoiseStrict enforcement while matchCommand scans
// candidate mocks, and accumulates the diagnostics the mismatch report needs.
// Consult allows() before a mock may become a match candidate: under
// schemaNoiseStrict every candidate's recorded request body is value-compared
// against the live one and rejected when a field OUTSIDE the known-noise set
// (user's requestBody noise ∪ the mock's learned req_body_noise) drifted.
// Without strict (or with no diffable live body) it always allows, preserving
// the lenient score/FIFO behaviour so the auto-replay detection path can
// still learn.
type strictGate struct {
	engine        *mocknoise.Engine
	logger        *zap.Logger
	requestType   string
	live          *mysql.PacketBundle
	userBodyNoise map[string][]string

	// liveBody is the live command's canonical JSON body
	// (mysqlRequestBody, with liveParams and liveQuery), liveBodyOK false
	// for a command with no drift-capable body (utility commands,
	// CLOSE/RESET). Only strict enforcement, the rule of exact serving and
	// detection read it, so it is built on first read (liveRequestBody),
	// never for a replay that runs none of them. bodiesBuilt, when set,
	// counts the builds, so a test can check what a command costs without
	// timing it.
	liveBody                 []byte
	liveBodyOK, liveBodyRead bool
	bodiesBuilt              *int

	// compared, when set, counts the candidates compare compared with the
	// live body (its verdicts, each read once), as bodiesBuilt counts the
	// builds.
	compared *int

	// liveQuery and liveParams are a live COM_STMT_EXECUTE's statement and
	// its own parameter count (-1 not known): a recording of that statement
	// is compared on as many of its parameters (recordedStatementParams).
	// queries are the candidates' statements as the matcher resolved them
	// (their recorded query, or their PREPARE's in the pool).
	liveQuery  string
	liveParams int
	queries    map[*models.Mock]string

	// Rejection diagnostics for the mismatch report:
	//   rejected    — how many candidates strict enforcement ruled out.
	//   closestMock — the FIRST strict-rejected candidate; it passed the
	//                 lenient match, so it is the closest mock to name in
	//                 the report.
	//   closestDiff — inputs captured on that first strict-rejected candidate
	//                 so field-level diffs are computed lazily in reportDiffs
	//                 only when no candidate serves (zero diff cost on served
	//                 calls).
	rejected    int
	closestMock string
	// closestPlaces are the places of closestMock's recording the
	// obfuscator redacted (placesOf).
	closestPlaces redactedPlaces
	closestDiff   closestDiffInput

	// exactRejected is how many of rejected the rule of exact serving ruled
	// out (allowsDrift without strict enforcement, allowsLiterals):
	// recordings of the command's statement whose parameters, or inline
	// literals, drifted outside known noise.
	exactRejected int

	// driftEngine compares a candidate for allowsDrift and allowsLiterals as
	// strict enforcement does, when the engine the gate was given does not
	// (driftVerdicts and literalVerdicts keep their answers, as verdicts
	// keeps the engine's).
	driftEngine     *mocknoise.Engine
	driftVerdicts   map[*models.Mock]gateVerdict
	literalVerdicts map[*models.Mock]gateVerdict

	// verdicts keeps StrictReject's answer per candidate. The verdict depends
	// only on the candidate and the live body, both fixed for the command, so a
	// candidate the scan meets again (another of its packets, or the full scan
	// after the in-window pass) is not diffed or logged a second time.
	verdicts map[*models.Mock]gateVerdict

	// legacyBody is the live body as an older keploy read the live packet
	// (mysql.StmtExecutePacket's LegacyParameters, mysql.QueryPacket's
	// LegacyQuery), compared with what such a keploy recorded
	// (legacyRecordedMock); read once, when first needed.
	legacyBody                   []byte
	legacyBodyOK, legacyBodyRead bool

	// liveDoc and legacyDoc are the live body and legacyBody as compare
	// gives them to the engine, made on first use (bodyDocFor); docsMade,
	// when set, collects the ones made, as bodiesBuilt counts the builds.
	liveDoc, legacyDoc *mocknoise.JSONBody
	docsMade           *[]*mocknoise.JSONBody

	// noiseMade keeps the noise sets bodyNoise made for this command's
	// candidates; noiseSetsMade, when set, counts them, as bodiesBuilt
	// counts the builds.
	noiseMade     map[bodyNoiseKey]map[string][]string
	noiseSetsMade *int

	// Cached decoded body maps and parsed JSON container parameters so the
	// live body and its JSON parameters are decoded ONCE per call and
	// recorded bodies are kept across candidates/tiers (Point 25 / M2).
	liveBodyMap     map[string]any
	liveBodyMapOK   bool
	liveBodyMapRead bool
	legacyBodyMap   map[string]any
	legacyBodyMapOK bool
	legacyBodyMapRd bool
	recBodyMaps     map[*models.Mock]map[string]any
	liveJSONCache   map[string]cachedJSONVal
	recJSONLocal    map[recJSONCacheKey]cachedJSONVal
	recJSONCache    *mysqlRecJSONCache

	shapeReqBodyNoise   map[string][]string
	shapeBundles        []*mysql.PacketBundle
	shapeNoiseFn        func() map[string][]string
	shapeNoiseBundlesFn func() (map[string][]string, []*mysql.PacketBundle)
	shapeNoiseLoaded    bool
}

func (g *strictGate) ensureShapeNoiseLoaded() {
	if g == nil || g.shapeNoiseLoaded {
		return
	}
	g.shapeNoiseLoaded = true
	if g.shapeNoiseBundlesFn != nil {
		g.shapeReqBodyNoise, g.shapeBundles = g.shapeNoiseBundlesFn()
	} else if g.shapeNoiseFn != nil {
		g.shapeReqBodyNoise = g.shapeNoiseFn()
	}
}

func (g *strictGate) shapeNoise() map[string][]string {
	if g == nil {
		return nil
	}
	g.ensureShapeNoiseLoaded()
	return g.shapeReqBodyNoise
}

func (g *strictGate) shapeRecordedBundles() []*mysql.PacketBundle {
	if g == nil {
		return nil
	}
	g.ensureShapeNoiseLoaded()
	return g.shapeBundles
}

func mysqlNoiseValueIsSmallNumber(encoded string) bool {
	s := encoded
	if strings.HasPrefix(s, "S:") {
		s = s[2:]
	} else if strings.HasPrefix(s, "L:") {
		s = unquoteSQLLiteral(s[2:])
	} else {
		return false
	}
	if len(s) == 0 || len(s) > 4 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func mysqlNoisePathIsMarked(effective map[string][]string, normPath string) bool {
	if _, ok := effective["body."+normPath]; ok {
		return true
	}
	if _, ok := effective[normPath]; ok {
		return true
	}
	return false
}

func mysqlNoiseBundleAgreesOnUnmarked(live, other *mysql.PacketBundle, effective map[string][]string) bool {
	if live == nil || other == nil || live.Header == nil || other.Header == nil || live.Header.Type != other.Header.Type {
		return false
	}
	switch live.Header.Type {
	case comStmtExecute:
		lep, lOK := live.Message.(*mysql.StmtExecutePacket)
		oep, oOK := other.Message.(*mysql.StmtExecutePacket)
		if !lOK || !oOK || lep == nil || oep == nil || len(lep.Parameters) != len(oep.Parameters) {
			return false
		}
		for i := range lep.Parameters {
			np := "parameters." + strconv.Itoa(i) + ".value"
			if mysqlNoisePathIsMarked(effective, np) {
				continue
			}
			lv, lok := mysqlNoiseFieldPathValue(live, np)
			ov, ook := mysqlNoiseFieldPathValue(other, np)
			if !lok || !ook || lv != ov {
				return false
			}
		}
		return true
	case comQuery:
		lqp, lOK := live.Message.(*mysql.QueryPacket)
		oqp, oOK := other.Message.(*mysql.QueryPacket)
		if !lOK || !oOK || lqp == nil || oqp == nil {
			return false
		}
		lsh := extractQueryShape(lqp.Query)
		osh := extractQueryShape(oqp.Query)
		if lsh == nil || !lsh.ok || osh == nil || !osh.ok || len(lsh.literals) != len(osh.literals) {
			return false
		}
		for i := range lsh.literals {
			np := "query.literals." + strconv.Itoa(i)
			if mysqlNoisePathIsMarked(effective, np) {
				continue
			}
			if lsh.literals[i] != osh.literals[i] {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (g *strictGate) mockWithShapeNoise(mock *models.Mock) *models.Mock {
	if mock == nil {
		return nil
	}
	shapeNoise := g.shapeNoise()
	bundles := g.shapeRecordedBundles()
	effective := mock.Spec.ReqBodyNoise
	copied := false
	if len(shapeNoise) > 0 {
		if len(mock.Spec.ReqBodyNoise) == 0 {
			effective = shapeNoise
		} else {
			needsMerge := false
			for k, pats := range shapeNoise {
				existing, ok := mock.Spec.ReqBodyNoise[k]
				if !ok {
					needsMerge = true
					break
				}
				if len(existing) == 0 {
					continue
				}
				if len(pats) == 0 {
					needsMerge = true
					break
				}
				for _, p := range pats {
					found := false
					for _, ep := range existing {
						if ep == p {
							found = true
							break
						}
					}
					if !found {
						needsMerge = true
						break
					}
				}
				if needsMerge {
					break
				}
			}
			if needsMerge {
				merged := make(map[string][]string, len(mock.Spec.ReqBodyNoise)+len(shapeNoise))
				mergeMySQLReqBodyNoise(merged, mock.Spec.ReqBodyNoise)
				mergeMySQLReqBodyNoise(merged, shapeNoise)
				effective = merged
				copied = true
			}
		}
	}
	if len(effective) == 0 {
		return mock
	}
	// Narrow noise marks (both unioned and per-recording): a mark on a field
	// never excuses a candidate whose recorded value differs from a live value
	// that stands at the same leaf path in another recording of this statement
	// shape agreeing on all unmarked fields (small plain numbers never veto).
	if len(bundles) > 0 && g.live != nil {
		var blocked []string
		for path := range effective {
			norm := strings.TrimPrefix(path, "body.")
			liveVal, lOK := mysqlNoiseFieldPathValue(g.live, norm)
			if !lOK || mysqlNoiseValueIsSmallNumber(liveVal) {
				continue
			}
			recVal, rOK := mysqlNoiseFieldPathValueFromMock(mock, norm)
			if rOK && recVal == liveVal {
				continue
			}
			knownInMatchingRow := false
			for _, other := range bundles {
				if ov, ok := mysqlNoiseFieldPathValue(other, norm); ok && ov == liveVal &&
					mysqlNoiseBundleAgreesOnUnmarked(g.live, other, effective) {
					knownInMatchingRow = true
					break
				}
			}
			if knownInMatchingRow {
				blocked = append(blocked, path)
			}
		}
		if len(blocked) > 0 {
			filtered := make(map[string][]string, len(effective)-len(blocked))
			for k, v := range effective {
				skip := false
				for _, b := range blocked {
					if b == k {
						skip = true
						break
					}
				}
				if !skip {
					filtered[k] = v
				}
			}
			cp := *mock
			cp.Spec.ReqBodyNoise = filtered
			return &cp
		}
	}
	if !copied && len(shapeNoise) > 0 && len(mock.Spec.ReqBodyNoise) == 0 {
		cp := *mock
		cp.Spec.ReqBodyNoise = effective
		return &cp
	}
	if !copied {
		return mock
	}
	cp := *mock
	cp.Spec.ReqBodyNoise = effective
	return &cp
}

func (g *strictGate) liveBodyMapFor(mock *models.Mock) (map[string]any, bool) {
	if g.comparesLegacy(mock) {
		if !g.legacyBodyMapRd {
			g.legacyBodyMapRd = true
			if g.legacyBodyOK {
				g.legacyBodyMap, g.legacyBodyMapOK = decodeJSONBodyMap(g.legacyBody)
			}
		}
		return g.legacyBodyMap, g.legacyBodyMapOK
	}
	if !g.liveBodyMapRead {
		g.liveBodyMapRead = true
		if b, ok := g.liveRequestBody(); ok {
			g.liveBodyMap, g.liveBodyMapOK = decodeJSONBodyMap(b)
		}
	}
	return g.liveBodyMap, g.liveBodyMapOK
}

func (g *strictGate) recBodyMapFor(mock *models.Mock) (map[string]any, bool) {
	if mock == nil {
		return nil, false
	}
	if g.recBodyMaps != nil {
		if m, ok := g.recBodyMaps[mock]; ok {
			return m, m != nil
		}
	}
	if g.recJSONCache != nil {
		if m, found := g.recJSONCache.getBodyMap(mock); found {
			if g.recBodyMaps == nil {
				g.recBodyMaps = make(map[*models.Mock]map[string]any, 4)
			}
			g.recBodyMaps[mock] = m
			return m, m != nil
		}
	}
	recBytes, recOK := g.recordedBody(mock)
	var m map[string]any
	if recOK {
		m, _ = decodeJSONBodyMap(recBytes)
	}
	if g.recBodyMaps == nil {
		g.recBodyMaps = make(map[*models.Mock]map[string]any, 4)
	}
	g.recBodyMaps[mock] = m
	if g.recJSONCache != nil && m != nil {
		g.recJSONCache.setBodyMap(mock, m)
	}
	return m, m != nil
}

func (g *strictGate) cachedLiveJSON(path, raw string) (any, bool) {
	if g.liveJSONCache != nil {
		if v, ok := g.liveJSONCache[path]; ok {
			return v.parsed, v.ok
		}
	}
	parsed, ok := decodeStrictJSONContainer(raw)
	if g.liveJSONCache == nil {
		g.liveJSONCache = make(map[string]cachedJSONVal, 2)
	}
	g.liveJSONCache[path] = cachedJSONVal{parsed: parsed, ok: ok}
	return parsed, ok
}

func (g *strictGate) cachedRecJSON(mock *models.Mock, path, raw string) (any, bool) {
	key := recJSONCacheKey{mock: mock, path: path}
	if g.recJSONLocal != nil {
		if v, ok := g.recJSONLocal[key]; ok {
			return v.parsed, v.ok
		}
	}
	if g.recJSONCache != nil {
		if v, found := g.recJSONCache.getJSON(key); found {
			if g.recJSONLocal == nil {
				g.recJSONLocal = make(map[recJSONCacheKey]cachedJSONVal, 4)
			}
			g.recJSONLocal[key] = v
			return v.parsed, v.ok
		}
	}
	parsed, ok := decodeStrictJSONContainer(raw)
	v := cachedJSONVal{parsed: parsed, ok: ok}
	if g.recJSONLocal == nil {
		g.recJSONLocal = make(map[recJSONCacheKey]cachedJSONVal, 4)
	}
	g.recJSONLocal[key] = v
	if g.recJSONCache != nil {
		g.recJSONCache.setJSON(key, v)
	}
	return parsed, ok
}

// bodyFor is the live request body mock's recorded one is compared with: the
// live packet as an older keploy read it when that keploy recorded mock
// (legacyRecordedMock), else as this one reads it.
func (g *strictGate) bodyFor(mock *models.Mock) ([]byte, bool) {
	if g.comparesLegacy(mock) {
		return g.legacyBody, true
	}
	return g.liveRequestBody()
}

// bodyDocFor is bodyFor's body as compare gives it to the engine: one
// mocknoise.JSONBody for the live body and one for legacyBody, so each is
// decoded once however many candidates the command compares it with.
// docsMade, when set, collects the ones made.
func (g *strictGate) bodyDocFor(mock *models.Mock) *mocknoise.JSONBody {
	doc := &g.liveDoc
	if g.comparesLegacy(mock) {
		doc = &g.legacyDoc
	}
	if *doc == nil {
		body, _ := g.bodyFor(mock)
		*doc = mocknoise.NewJSONBody(body)
		if g.docsMade != nil {
			*g.docsMade = append(*g.docsMade, *doc)
		}
	}
	return *doc
}

// comparesLegacy reports whether mock's recorded body is compared with the live
// packet as an older keploy read it (legacyBody): mock was recorded by such a
// keploy (legacyRecordedMock) and the live packet has that reading.
func (g *strictGate) comparesLegacy(mock *models.Mock) bool {
	if !legacyRecordedMock(mock) {
		return false
	}
	if !g.legacyBodyRead {
		g.legacyBodyRead = true
		if g.live != nil {
			switch act := g.live.Message.(type) {
			case *mysql.StmtExecutePacket:
				if act != nil && act.LegacyParameters != nil {
					read := *act
					read.Parameters = act.LegacyParameters
					bundle := *g.live
					bundle.Message = &read
					g.legacyBody, g.legacyBodyOK = mysqlRequestBodyJSON(&bundle)
				}
			case *mysql.QueryPacket:
				if readsLegacy(act) {
					read := *act
					read.Query, read.Parameters = act.LegacyQuery, act.LegacyParameters
					bundle := *g.live
					bundle.Message = &read
					g.legacyBody, g.legacyBodyOK = mysqlRequestBodyJSON(&bundle)
				}
			}
		}
	}
	return g.legacyBodyOK
}

// liveRequestBody is the live command's body (liveBody), built on its first
// read.
func (g *strictGate) liveRequestBody() ([]byte, bool) {
	if !g.liveBodyRead {
		g.liveBodyRead = true
		g.liveBody, g.liveBodyOK = mysqlRequestBody(g.live, g.liveParams, g.liveQuery)
		if g.bodiesBuilt != nil {
			*g.bodiesBuilt++
		}
	}
	return g.liveBody, g.liveBodyOK
}

// hasLiveBody reports whether the live command has a drift-capable body.
func (g *strictGate) hasLiveBody() bool {
	_, ok := g.liveRequestBody()
	return ok
}

type closestDiffInput struct {
	mock   *models.Mock
	engine *mocknoise.Engine
	live   *mocknoise.JSONBody
	noise  map[string][]string
}

type gateVerdict struct {
	allowed bool
	drift   map[string][]string
}

// newStrictGate is the gate for the live command live. liveParams and
// liveQuery are a live COM_STMT_EXECUTE's own parameter count (-1 not known)
// and statement ("" not known), as mysqlRequestBody reads them.
func newStrictGate(engine *mocknoise.Engine, logger *zap.Logger, requestType string, live *mysql.PacketBundle, liveParams int, liveQuery string, userBodyNoise map[string][]string) *strictGate {
	return &strictGate{
		engine:        engine,
		logger:        logger,
		requestType:   requestType,
		live:          live,
		userBodyNoise: userBodyNoise,
		liveQuery:     liveQuery,
		liveParams:    liveParams,
	}
}

// recordedQuery tells the gate the statement the matcher resolved for a
// candidate COM_STMT_EXECUTE (empty: none), before it asks allows.
func (g *strictGate) recordedQuery(mock *models.Mock, q string) {
	if q == "" {
		return
	}
	if g.queries == nil {
		g.queries = make(map[*models.Mock]string)
	}
	g.queries[mock] = q
}

// recordedBody is mock's recorded request body as compared with the live one
// (recordedStatementParams).
func (g *strictGate) recordedBody(mock *models.Mock) ([]byte, bool) {
	bundle, statementParams, query, ok := g.recordedReading(mock)
	if !ok {
		return nil, false
	}
	return mysqlRequestBody(bundle, statementParams, query)
}

// recordedJSONBody is recordedBody as compare gives it to the engine
// (mysqlRequestJSONBody): decoded as it is built, not encoded to be decoded
// again, when its values allow it.
func (g *strictGate) recordedJSONBody(mock *models.Mock) (*mocknoise.JSONBody, bool) {
	bundle, statementParams, query, ok := g.recordedReading(mock)
	if !ok {
		return mocknoise.NewJSONBody(nil), false
	}
	return mysqlRequestJSONBody(bundle, statementParams, query)
}

// recordedReading is how recordedBody reads mock's recorded request: its
// bundle, and the statement parameter count and statement mysqlRequestBody
// reads it with. ok is false for a mock that is not one request.
func (g *strictGate) recordedReading(mock *models.Mock) (bundle *mysql.PacketBundle, statementParams int, query string, ok bool) {
	if mock == nil || len(mock.Spec.MySQLRequests) != 1 {
		return nil, 0, "", false
	}
	bundle = &mock.Spec.MySQLRequests[0].PacketBundle
	q := bundle.StoredQuery()
	if q == "" {
		q = g.queries[mock]
	}
	var live *mysql.StmtExecutePacket
	if g.live != nil {
		live, _ = g.live.Message.(*mysql.StmtExecutePacket)
	}
	// A recording of the live statement, when that reads its query
	// attributes, holds the ones it reads by name, as the live body does
	// (executeBodyParameters): split by the live statement's count.
	if e := sqlStatementIdentity(q); live != nil && g.liveParams >= 0 && readsQueryAttributes(g.liveQuery) && e != "" && strings.EqualFold(e, sqlStatementIdentity(g.liveQuery)) {
		return bundle, g.liveParams, g.liveQuery, true
	}
	return bundle, recordedStatementParams(bundle, live, q, g.liveQuery, g.liveParams), "", true
}

// mysqlZeroNoiseQuickExecParamMismatch reports whether a COM_STMT_EXECUTE
// recording is guaranteed to differ from g.live on at least one own bound
// parameter value with zero noise rules configured, avoiding JSON marshaling
// and noise-index evaluation across hundreds of non-matching candidates.
func (g *strictGate) mysqlZeroNoiseQuickExecParamMismatch(mock *models.Mock) bool {
	if g.closestMock == "" || mock == nil ||
		len(mock.Noise) > 0 || len(mock.Spec.ReqBodyNoise) > 0 ||
		len(g.userBodyNoise) > 0 || len(g.shapeNoise()) > 0 || len(mock.Spec.Clocks) > 0 || len(mock.Spec.Variables) > 0 ||
		g.comparesLegacy(mock) || g.live == nil || len(mock.Spec.MySQLRequests) != 1 {
		return false
	}
	liveEP, lOK := g.live.Message.(*mysql.StmtExecutePacket)
	recEP, rOK := mock.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
	if !lOK || liveEP == nil || !rOK || recEP == nil {
		return false
	}
	recBundle := &mock.Spec.MySQLRequests[0].PacketBundle
	recQ := recBundle.StoredQuery()
	if recQ == "" {
		recQ = g.queries[mock]
	}
	if readsQueryAttributes(g.liveQuery) || readsQueryAttributes(recQ) {
		return false
	}
	expCount := recordedStatementParams(recBundle, liveEP, recQ, g.liveQuery, g.liveParams)
	expParams := recEP.Parameters
	if expCount >= 0 && expCount < len(expParams) {
		expParams = expParams[:expCount]
	}
	actParams := executeOwnParameters(liveEP, g.liveParams)
	if len(expParams) != len(actParams) {
		return true
	}
	for i := range expParams {
		ev, av := expParams[i].Value, actParams[i].Value
		switch e := ev.(type) {
		case string:
			a, ok := av.(string)
			if ok && e != a {
				return true
			}
		case int64:
			a, ok := av.(int64)
			if ok && e != a {
				return true
			}
		case int:
			a, ok := av.(int)
			if ok && e != a {
				return true
			}
		case uint64:
			a, ok := av.(uint64)
			if ok && e != a {
				return true
			}
		case bool:
			a, ok := av.(bool)
			if ok && e != a {
				return true
			}
		}
	}
	return false
}

// allows reports whether the candidate mock survives strict enforcement,
// recording rejection diagnostics for the mismatch report when it doesn't.
func (g *strictGate) allows(mock *models.Mock) bool {
	if !g.engine.StrictEnabled() || !g.hasLiveBody() {
		return true
	}
	return g.compare(g.engine, &g.verdicts, mock)
}

// allowsDrift is the rule, under exact serving, for a recording of a live
// COM_STMT_EXECUTE's statement whose parameters are not all equal (the FIFO
// candidate): it answers only when every parameter that differs is noise,
// configured (test.globalNoise.requestBody) or learned on the recording
// (req_body_noise), compared as strict enforcement compares, whether or
// not strict enforcement is on. A MySQL recording that declares variables
// never reaches the matcher there (the agent's followable: the MySQL parser
// follows none). Served with another parameter, the recording answered the
// command with the rows of another call: a read of order 5 got order 7's.
// A command with no diffable body cannot show its drift is noise: no.
func (g *strictGate) allowsDrift(mock *models.Mock) bool {
	if g.engine.StrictEnabled() {
		return g.allows(mock)
	}
	if !g.hasLiveBody() {
		return false
	}
	if g.compared == nil && g.mysqlZeroNoiseQuickExecParamMismatch(mock) {
		g.rejected++
		g.exactRejected++
		return false
	}
	if g.compare(g.strictEngine(), &g.driftVerdicts, mock) {
		return true
	}
	g.exactRejected++
	return false
}

// literalsLeftOut are the paths of a COM_QUERY's body allowsLiterals does
// not compare: the statement's comments (computeQueryShape keeps a comment
// after the statement's keyword there; the parser drops the others).
var literalsLeftOut = []string{"query.comments"}

// allowsLiterals is the rule, under exact serving, for a recording of a live
// COM_QUERY's statement made with other inline literals (matchQueryLive's
// literal tiers: the same text once its literals are masked): it answers
// only when every literal that differs, compared by position
// (body.query.literals.N), is noise, configured
// (test.globalNoise.requestBody) or learned on the recording
// (req_body_noise), compared as strict enforcement compares, whether or not
// strict enforcement is on. A COM_QUERY's literals are its parameters:
// served with another one, the recording answered the command with the rows
// of another call (a read of id 5 got id 7's). So are the query attributes
// the statement reads, by name (readAttributes: only those are in its body,
// whatever others the client sends with it).
// The statement's comments are left out (a traceparent changes on every
// run). A statement that does not parse is compared whole (body.query).
// mysqlZeroNoiseQuickLiteralMismatch reports whether recSQL and liveSQL are
// guaranteed to differ in at least one inline SQL literal (string or numeric)
// at the exact same token position, with no SQL comments present on either
// side. When a recording has zero noise rules (Noise, ReqBodyNoise,
// userBodyNoise, Clocks, Variables), allowsLiterals is guaranteed false
// without building or diffing JSON request bodies.
func mysqlZeroNoiseQuickLiteralMismatch(recSQL, liveSQL string) bool {
	if recSQL == "" || liveSQL == "" || recSQL == liveSQL {
		return false
	}
	if strings.Contains(recSQL, "/*") || strings.Contains(liveSQL, "/*") ||
		strings.Contains(recSQL, "--") || strings.Contains(liveSQL, "--") ||
		strings.Contains(recSQL, "//") || strings.Contains(liveSQL, "//") ||
		strings.ContainsAny(recSQL, "#\\\"`") || strings.ContainsAny(liveSQL, "#\\\"`") {
		return false
	}
	n := len(recSQL)
	if len(liveSQL) < n {
		n = len(liveSQL)
	}
	inQuote := false
	i := 0
	for i < n && recSQL[i] == liveSQL[i] {
		if recSQL[i] == '\'' {
			inQuote = !inQuote
		}
		i++
	}
	if i == n {
		return false
	}
	if inQuote {
		return true
	}
	rc, lc := recSQL[i], liveSQL[i]
	if rc >= '0' && rc <= '9' && lc >= '0' && lc <= '9' {
		j := i - 1
		for j >= 0 && recSQL[j] >= '0' && recSQL[j] <= '9' {
			j--
		}
		if j < 0 {
			return true
		}
		prev := recSQL[j]
		if prev == ' ' || prev == '\t' || prev == '=' || prev == ',' || prev == '(' {
			return true
		}
	}
	return false
}

func (g *strictGate) allowsLiterals(mock *models.Mock) bool {
	if !g.hasLiveBody() {
		return false
	}
	// Fast zero-alloc reject when mock has no noise rules, a closest mock is
	// already recorded (so miss diagnostics stay intact), and recSQL vs liveSQL
	// differ directly inside an inline SQL literal.
	if g.closestMock != "" && mock != nil &&
		len(mock.Noise) == 0 && len(mock.Spec.ReqBodyNoise) == 0 &&
		len(g.userBodyNoise) == 0 && len(g.shapeNoise()) == 0 && len(mock.Spec.Clocks) == 0 && len(mock.Spec.Variables) == 0 &&
		!g.comparesLegacy(mock) && g.live != nil && len(mock.Spec.MySQLRequests) == 1 {
		if recQP, rOK := mock.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); rOK && recQP != nil {
			if liveQP, lOK := g.live.Message.(*mysql.QueryPacket); lOK && liveQP != nil {
				if mysqlZeroNoiseQuickLiteralMismatch(recQP.Query, liveQP.Query) {
					g.rejected++
					g.exactRejected++
					return false
				}
			}
		}
	}
	if g.compare(g.strictEngine(), &g.literalVerdicts, mock, literalsLeftOut...) {
		return true
	}
	g.exactRejected++
	return false
}

// strictEngine is the engine allowsDrift and allowsLiterals compare with:
// one that compares as strict enforcement does, made on first use.
func (g *strictGate) strictEngine() *mocknoise.Engine {
	if g.driftEngine == nil {
		g.driftEngine = mocknoise.New(mysqlNoiseAdapter{}, false, true)
	}
	return g.driftEngine
}

// compare is strict enforcement's verdict on mock by engine, cached in
// verdicts, recording the rejection diagnostics when it is no. The paths in
// leftOut are not compared, whatever their values.
func (g *strictGate) compare(engine *mocknoise.Engine, verdicts *map[*models.Mock]gateVerdict, mock *models.Mock, leftOut ...string) bool {
	v, seen := (*verdicts)[mock]
	if seen && v.allowed {
		return true
	}
	noise := g.bodyNoise(mock, leftOut)
	body := g.bodyDocFor(mock)
	if !seen {
		recorded, recordedOK := g.recordedJSONBody(mock)
		v.allowed, v.drift = engine.StrictRejectRecordedJSONBody(g.mockWithShapeNoise(mock), recorded, recordedOK, body, noise)
		if g.compared != nil {
			*g.compared++
		}
		if *verdicts == nil {
			*verdicts = make(map[*models.Mock]gateVerdict)
		}
		(*verdicts)[mock] = v
	}
	if v.allowed {
		return true
	}
	g.rejected++
	if g.closestMock == "" {
		g.closestMock = mock.Name
		g.closestPlaces = placesOf(mock)
		// Defer field-diff computation until reportDiffs so served calls pay
		// zero diff/serialization overhead when an earlier candidate is refused.
		g.closestDiff = closestDiffInput{
			mock:   mock,
			engine: engine,
			live:   body,
			noise:  noise,
		}
	}
	if ce := g.logger.Check(zap.DebugLevel, "schema-noise strict: rejected candidate mock (non-noise request field drifted)"); ce != nil && !seen {
		paths := make([]string, 0, len(v.drift))
		for p := range v.drift {
			paths = append(paths, p)
		}
		ce.Write(zap.String("mock", mock.Name),
			zap.String("request_type", g.requestType),
			zap.Strings("drifted_fields", paths))
	}
	return false
}

// bodyNoise is the noise compare compares mock under: executeBodyNoise's,
// with the paths in leftOut ignored too. It depends on mock only through
// executeNoiseParams, so it is made once a gate for each parameter count and
// leftOut, not once a candidate: the engine and its adapters only read it.
func (g *strictGate) bodyNoise(mock *models.Mock, leftOut []string) map[string][]string {
	n := executeNoiseParams(mock, g.live)
	if n < 0 && len(leftOut) == 0 {
		return g.userBodyNoise
	}
	key := bodyNoiseKey{params: n, leftOut: strings.Join(leftOut, "\x00")}
	if noise, ok := g.noiseMade[key]; ok {
		return noise
	}
	noise := widenedBodyNoise(g.userBodyNoise, n, leftOut)
	if g.noiseMade == nil {
		g.noiseMade = make(map[bodyNoiseKey]map[string][]string)
	}
	g.noiseMade[key] = noise
	if g.noiseSetsMade != nil {
		*g.noiseSetsMade++
	}
	return noise
}

// bodyNoiseKey names a noise set bodyNoise made: its parameter count and its
// leftOut paths, joined by NUL (no path holds one).
type bodyNoiseKey struct {
	params  int
	leftOut string
}

// rawFieldDiffs computes the unredacted field-level diffs against the first
// strict-rejected candidate on demand (only when a miss report is built).
func (g *strictGate) rawFieldDiffs() []models.MockFieldDiff {
	in := g.closestDiff
	if in.mock == nil || in.live == nil {
		return nil
	}
	recorded, recordedOK := g.recordedBody(in.mock)
	if !recordedOK {
		return nil
	}
	// Use the same (known, typeStrict) pair as StrictRejectRecordedJSONBody
	// so learned noise tolerates value drift while still reporting missing
	// fields and JSON type changes.
	known, typeStrict := in.engine.StrictNoise(in.mock, in.noise)
	return maskAttributeDiffs(matcher.JSONFieldDiffsWithTypeStrict(string(recorded), string(in.live.Raw()), known, typeStrict, "body.", 96), in.mock, g.live)
}

// reportDiffs computes the miss report's field diffs against closestMock and
// redacts both values of each diff at a place of places (closestPlaces among
// them).
func (g *strictGate) reportDiffs(places redactedPlaces) []models.MockFieldDiff {
	return places.fieldDiffs(g.rawFieldDiffs(), liveStatementOf(g.live, g.liveQuery))
}

// resetDiagnostics clears the rejection diagnostics for a scan that starts over
// on the same command, keeping the verdicts: they still hold.
func (g *strictGate) resetDiagnostics() {
	g.rejected, g.closestMock, g.closestPlaces, g.closestDiff, g.exactRejected = 0, "", redactedPlaces{}, closestDiffInput{}, 0
}

// queryShape is the literal-split view of a SQL text: the query with every
// inline literal replaced by a positional placeholder (template), the
// extracted literal values in syntactic order, and any statement comments
// pulled out of the template. ok=false means vitess could not parse the SQL
// and callers must fall back to whole-text comparison.
type queryShape struct {
	template string
	literals []string
	comments string
	ok       bool
}

// queryShapeCacheSize bounds queryShapeCache. Same reasoning as match.go's
// querySigCacheSize: the key is the raw SQL text (unbounded once a client
// inlines literals) while the value is a pure memo of a deterministic parse,
// so an eviction costs one re-parse and can never change a match verdict. Kept
// equal to querySigCacheSize because both caches are fed from exactly the same
// SQL texts on the same code paths.
const queryShapeCacheSize = querySigCacheSize

// bytes is about what s holds beside the statement it was read from: its
// template and comments, and its literals' values and headers.
func (s *queryShape) bytes() int {
	n := len(s.template) + len(s.comments) + int(unsafe.Sizeof(""))*cap(s.literals)
	for _, v := range s.literals {
		n += len(v)
	}
	return n
}

// queryShapeCache memoizes extractQueryShape per SQL text — the same query is
// re-canonicalized for every candidate mock during a pool scan, and mock-side
// texts repeat across commands. Sibling of match.go's querySigCache, 2Q for
// the same scan-resistance reason documented on newQuerySigCache.
var queryShapeCache = newQueryShapeCache()

func newQueryShapeCache() *lru.TwoQueue[string, *queryShape] {
	c, err := lru.New2Q[string, *queryShape](queryShapeCacheSize)
	if err != nil {
		// Unreachable: New2Q only errors on a non-positive size. Fail loudly
		// rather than leave a nil cache that panics on the first lookup.
		panic(fmt.Sprintf("mysql replayer: invalid queryShapeCacheSize %d: %v", queryShapeCacheSize, err))
	}
	return c
}

// extractQueryShape parses sql with the vitess parser (the one the matcher
// already uses for AST-structure signatures) and splits it into template +
// literals + comments — the MySQL equivalent of the "give it a query, get its
// fields" helper the Postgres integration uses. Results are memoized, those
// memoKeeps keeps.
func extractQueryShape(sql string) *queryShape {
	if v, ok := queryShapeCache.Get(sql); ok {
		return v
	}
	shape := computeQueryShape(sql)
	if memoKeeps(sql, shape.bytes()) {
		queryShapeCache.Add(sql, shape)
	}
	return shape
}

func computeQueryShape(sql string) (shape *queryShape) {
	// The rewriter panics on AST slots it cannot replace; treat any such SQL
	// as unparseable so the caller falls back to whole-text comparison
	// instead of taking the proxy down.
	shape = &queryShape{}
	defer func() {
		if r := recover(); r != nil {
			shape = &queryShape{}
		}
	}()

	parser, err := sqlparser.New(sqlparser.Options{})
	if err != nil {
		return shape
	}
	stmt, err := parser.Parse(sql)
	if err != nil {
		return shape
	}

	// Pull statement comments out of the template so a per-request trace
	// comment (/* traceparent=... */) drifts on its own field instead of
	// polluting the whole template.
	var comments []string
	if c, isCommented := stmt.(sqlparser.Commented); isCommented {
		if pc := c.GetParsedComments(); pc != nil {
			comments = append(comments, pc.GetComments()...)
		}
		c.SetComments(nil)
	}

	// Replace every inline literal with a positional argument, collecting the
	// values in walk order. Walk order is syntactic, so two queries that
	// already passed the matcher's AST-structure gate enumerate their
	// literals at identical positions. The replacement name is prefixed
	// "kp_lit_" so it can NEVER collide with vitess's own `?`-placeholder
	// arguments (named v1, v2, …) — without the distinct prefix,
	// `WHERE a = ? AND b = 5` and `WHERE a = 5 AND b = ?` would both render
	// as `a = :v1 and b = :v1` and false-match as the same template.
	var literals []string
	out := sqlparser.Rewrite(stmt, func(cursor *sqlparser.Cursor) bool {
		if lit, isLit := cursor.Node().(*sqlparser.Literal); isLit {
			literals = append(literals, lit.Val)
			cursor.Replace(sqlparser.NewArgument("kp_lit_" + strconv.Itoa(len(literals))))
		}
		return true
	}, nil)

	rendered := strings.Clone(sqlparser.String(out))
	// Vitess prints "AST node missing for <Type> type" for statements it can
	// parse into a placeholder node (such as LOAD DATA) without formatting
	// their clauses/literals. Fall back to raw text comparison so differing
	// LOAD DATA filenames/options are never collapsed into an equal template.
	if strings.Contains(rendered, "AST node missing") {
		return &queryShape{}
	}
	return &queryShape{
		// The rendering's buffer may be up to twice its length: a copy
		// holds what the cache counts (queryShape.bytes).
		template: rendered,
		literals: literals,
		comments: strings.TrimSpace(strings.Join(comments, " ")),
		ok:       true,
	}
}

// queryBodyValue returns the canonical JSON value for a SQL text. Parseable
// SQL becomes a shape object — template, index-keyed literals, comments — so
// drift resolves to per-literal noise paths (body.query.literals.2) instead
// of the whole text; a learned/user "body.query" entry still covers the whole
// subtree (the JSON differ's noise index ignores prefixed children), so
// whole-query noise keeps working. Unparseable SQL stays a plain string,
// where any drift is the single body.query field.
func queryBodyValue(sql string) any {
	shape := extractQueryShape(sql)
	if !shape.ok {
		return sql
	}
	q := map[string]any{"template": shape.template}
	if len(shape.literals) > 0 {
		lits := make(map[string]string, len(shape.literals))
		for i, v := range shape.literals {
			lits[strconv.Itoa(i)] = v
		}
		q["literals"] = lits
	}
	if shape.comments != "" {
		q["comments"] = shape.comments
	}
	return q
}

// maskAttributeDiffs masks, in a mismatch report's field diffs, the recorded
// and live values of a query attribute (a parameter sent with a name on
// either side): its name, not its value's shape, may make it a secret
// (executeForLog).
func maskAttributeDiffs(diffs []models.MockFieldDiff, mock *models.Mock, live *mysql.PacketBundle) []models.MockFieldDiff {
	named := func(b *mysql.PacketBundle, i int) bool {
		if b == nil {
			return false
		}
		var ps []mysql.Parameter
		switch m := b.Message.(type) {
		case *mysql.StmtExecutePacket:
			if m != nil {
				ps = m.Parameters
			}
		case *mysql.QueryPacket:
			if m != nil {
				ps = m.Parameters
			}
		}
		return i < len(ps) && ps[i].Name != ""
	}
	var recorded *mysql.PacketBundle
	if mock != nil && len(mock.Spec.MySQLRequests) == 1 {
		recorded = &mock.Spec.MySQLRequests[0].PacketBundle
	}
	for i := range diffs {
		var attribute bool
		if p := diffs[i].Path; p == "body.attributes" || strings.HasPrefix(p, "body.attributes.") {
			// Every one is an attribute (readAttributes), keyed by its
			// name, which may hold dots: all but a change of its type are
			// masked (one side without it holds it whole, its value too).
			field := p[strings.LastIndexByte(p, '.')+1:]
			attribute = diffs[i].Kind != models.DiffKindValueChanged || (field != "type" && field != "unsigned")
		} else if rest, ok := strings.CutPrefix(diffs[i].Path, "body.parameters."); ok {
			idx, field, _ := strings.Cut(rest, ".")
			n, err := strconv.Atoi(idx)
			// Everything else under the parameter is its value, an
			// enveloped one ($bin, $ts) included.
			attribute = err == nil && field != "name" && field != "type" && field != "unsigned" && (named(live, n) || named(recorded, n))
		}
		if attribute {
			// The side the field is absent from stays empty.
			if diffs[i].Kind != models.DiffKindMissingInMock {
				diffs[i].Expected = maskedAttributeValue
			}
			if diffs[i].Kind != models.DiffKindMissingInLive {
				diffs[i].Actual = maskedAttributeValue
			}
		}
	}
	return diffs
}

// mysqlRequestBodyJSON serializes the drift-carrying content of a command
// packet into a canonical JSON document for the schema-noise engine. ok=false
// means the packet has no drift-capable body (utility commands, statement-id
// only packets, handshake elements) and the engine must no-op.
//
// Parameters are keyed by index as an OBJECT ("0", "1", …), not an array: the
// JSON differ collapses array elements to a single "[]" path, which would
// merge all params into one bucket — an object keeps per-position paths
// (parameters.0.value) so noise on the uuid param never excuses drift on the
// customer param. Parameter's custom MarshalJSON preserves value types
// ($bin/$ts envelopes), so a type flip surfaces as drift, not a false match.
//
// Deliberately EXCLUDED fields: StatementID (unstable across runs, remapped
// query-aware by the matcher), Status/Flags/IterationCount/NullBitmap
// (protocol plumbing already scored by matchStmtExecutePacketQueryAware, not
// user data), and a COM_QUERY's or COM_STMT_EXECUTE's query attributes
// (executeAttributesFrom) unless the statement reads one
// (readsQueryAttributes), and then only the ones it reads, by name
// (readAttributes): an EXECUTE's packet does not name its statement, so
// matchCommand and strictGate.recordedBody give the count of its parameters
// to keep, and its statement (mysqlRequestBody, recordedStatementParams).
func mysqlRequestBodyJSON(bundle *mysql.PacketBundle) ([]byte, bool) {
	return mysqlRequestBody(bundle, -1, "")
}

// mysqlRequestBody is mysqlRequestBodyJSON with a COM_STMT_EXECUTE's
// statement's own parameter count when known (a live packet's), -1 when not
// (executeAttributesFrom), and its statement (query, empty when not known):
// when that reads its attributes and the count is known, the body holds
// the statement's own parameters, by position, and the attributes it
// reads, by name (body.attributes, executeBodyParameters).
func mysqlRequestBody(bundle *mysql.PacketBundle, statementParams int, query string) ([]byte, bool) {
	doc, ok := mysqlRequestDoc(bundle, statementParams, query)
	if !ok {
		return nil, false
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, false
	}
	return out, true
}

// mysqlRequestJSONBody is mysqlRequestBody as a mocknoise.JSONBody. When
// every value in the body decodes as it is (decodedRequestValue), the body
// is made decoded, as json.Unmarshal would decode mysqlRequestBody's bytes,
// and those bytes are made only if the engine reads them: a recording a
// replay compares with many commands is then not encoded and decoded again
// for each. Any other body is mysqlRequestBody's bytes, decoded by the
// engine as before.
func mysqlRequestJSONBody(bundle *mysql.PacketBundle, statementParams int, query string) (*mocknoise.JSONBody, bool) {
	doc, ok := mysqlRequestDoc(bundle, statementParams, query)
	if !ok {
		return mocknoise.NewJSONBody(nil), false
	}
	if value, plain := decodedRequestValue(doc); plain {
		if check := decodedBodyCheck; check != nil {
			check(bundle.Message, statementParams, query, doc, value)
		}
		return mocknoise.NewDecodedJSONBody(value, func() []byte {
			out, _ := json.Marshal(doc)
			return out
		}), true
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return mocknoise.NewJSONBody(nil), false
	}
	return mocknoise.NewJSONBody(out), true
}

// decodedBodyCheck, when set (by the package's tests), is given each body
// mysqlRequestJSONBody makes decoded, with the request's message and
// reading it was made from, so a test can check it is what json.Unmarshal
// makes of mysqlRequestBody's bytes. Nil on the replay path.
var decodedBodyCheck func(message any, statementParams int, query string, doc map[string]any, decoded any)

// decodedRequestValue is v, a value of a mysqlRequestDoc, as json.Unmarshal
// decodes json.Marshal's encoding of it into an interface{}, made without
// either: plain is false for a value whose encoding is not that plain (a
// string or name that is not UTF-8, which json.Marshal rewrites; a float32,
// encoded at its own precision; a NaN or infinity, which json.Marshal
// refuses; []byte, time.Time and json.RawMessage, encoded as other values;
// any other type). The caller then encodes and decodes it.
func decodedRequestValue(v any) (decoded any, plain bool) {
	switch x := v.(type) {
	case nil, bool:
		return x, true
	case string:
		return x, utf8.ValidString(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			d, ok := decodedRequestValue(e)
			if !ok || !utf8.ValidString(k) {
				return nil, false
			}
			out[k] = d
		}
		return out, true
	case map[string]string:
		out := make(map[string]any, len(x))
		for k, e := range x {
			if !utf8.ValidString(k) || !utf8.ValidString(e) {
				return nil, false
			}
			out[k] = e
		}
		return out, true
	case map[string]mysql.Parameter:
		out := make(map[string]any, len(x))
		for k, p := range x {
			d, ok := decodedParameter(p)
			if !ok || !utf8.ValidString(k) {
				return nil, false
			}
			out[k] = d
		}
		return out, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, false
		}
		return jsonNumberFromFloat64(x), true
	case int:
		return json.Number(strconv.FormatInt(int64(x), 10)), true
	case int8:
		return json.Number(strconv.FormatInt(int64(x), 10)), true
	case int16:
		return json.Number(strconv.FormatInt(int64(x), 10)), true
	case int32:
		return json.Number(strconv.FormatInt(int64(x), 10)), true
	case int64:
		return json.Number(strconv.FormatInt(x, 10)), true
	case uint:
		return json.Number(strconv.FormatUint(uint64(x), 10)), true
	case uint8:
		return json.Number(strconv.FormatUint(uint64(x), 10)), true
	case uint16:
		return json.Number(strconv.FormatUint(uint64(x), 10)), true
	case uint32:
		return json.Number(strconv.FormatUint(uint64(x), 10)), true
	case uint64:
		return json.Number(strconv.FormatUint(x, 10)), true
	}
	return nil, false
}

// jsonNumberFromFloat64 formats a finite float64 into the exact json.Number
// text encoding/json.Marshal produces (matching matcher.UnmarshallJSON).
func jsonNumberFromFloat64(f float64) json.Number {
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtByte = 'e'
	}
	b := strconv.AppendFloat(make([]byte, 0, 24), f, fmtByte, -1, 64)
	if fmtByte == 'e' {
		n := len(b)
		if n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
			b[n-2] = b[n-1]
			b = b[:n-1]
		}
	}
	return json.Number(b)
}

// decodedParameter is a parameter as decodedRequestValue decodes it: the
// object mysql.Parameter's MarshalJSON writes (its name only when it has
// one).
func decodedParameter(p mysql.Parameter) (any, bool) {
	value, ok := decodedRequestValue(p.Value)
	if !ok || !utf8.ValidString(p.Name) {
		return nil, false
	}
	out := map[string]any{"type": json.Number(strconv.FormatUint(uint64(p.Type), 10)), "unsigned": p.Unsigned, "value": value}
	if p.Name != "" {
		out["name"] = p.Name
	}
	return out, true
}

// mysqlRequestDoc is the document mysqlRequestBody encodes.
func mysqlRequestDoc(bundle *mysql.PacketBundle, statementParams int, query string) (map[string]any, bool) {
	if bundle == nil || bundle.Header == nil {
		return nil, false
	}
	var doc map[string]any
	switch msg := bundle.Message.(type) {
	case *mysql.QueryPacket:
		if msg == nil {
			return nil, false
		}
		doc = map[string]any{"query": queryBodyValue(msg.Query)}
		if readsQueryAttributes(msg.Query) {
			// A COM_QUERY's parameters are all query attributes.
			if names, ok := attributesRead(msg.Query); ok {
				doc["attributes"] = readAttributes(msg.Parameters, names)
			} else if len(msg.Parameters) > 0 {
				doc["parameters"] = parametersByIndex(msg.Parameters)
			}
		}
	case *mysql.StmtPreparePacket:
		if msg == nil {
			return nil, false
		}
		doc = map[string]any{"query": queryBodyValue(msg.Query)}
	case *mysql.StmtExecutePacket:
		if msg == nil {
			return nil, false
		}
		params, attrs := executeBodyParameters(msg, statementParams, query)
		doc = map[string]any{"parameters": parametersByIndex(params)}
		if attrs != nil {
			doc["attributes"] = attrs
		}
	case *mysql.StmtSendLongDataPacket:
		if msg == nil {
			return nil, false
		}
		// A standalone-JSON chunk is embedded raw so drift resolves to
		// field-level paths (body.data.updated_at); anything else (binary,
		// or a JSON document split across chunks) becomes a base64 string,
		// where any drift is the whole body.data field.
		if json.Valid(msg.Data) {
			doc = map[string]any{"data": json.RawMessage(msg.Data)}
		} else {
			doc = map[string]any{"data": base64.StdEncoding.EncodeToString(msg.Data)}
		}
	default:
		return nil, false
	}
	return doc, true
}

// readsQueryAttributes reports whether a COM_QUERY's statement reads its query
// attributes: the server answers with them only through
// mysql_query_attribute_string(). Any other statement's answer is the same
// whatever attributes it carries, and a client sends ones that differ on
// every call: Connector/J 8.1+ sends the caller's OpenTelemetry trace
// (traceparent) with every statement. So they are compared, and drift as a
// request field, only for a statement that reads one; for any other they
// would make every call drift, and be learned as noise. A statement that
// reads one without naming the function is not seen: a stored procedure
// (CALL) or function (SELECT f()), a view, a trigger, or EXECUTE of a
// statement prepared from a variable.
func readsQueryAttributes(query string) bool {
	n := len(attributeFunction)
	if len(query) < n {
		return false
	}
	// Stream rune-by-rune with zero heap allocations even on multi-MiB UTF-8
	// queries: matches strings.Contains(strings.ToLower(query), attributeFunction)
	// exactly, including non-ASCII runes whose unicode.ToLower is ASCII.
	for i := 0; i < len(query); {
		var r rune
		var w int
		if query[i] < utf8.RuneSelf {
			c := query[i]
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			r, w = rune(c), 1
		} else {
			r, w = utf8.DecodeRuneInString(query[i:])
			r = unicode.ToLower(r)
		}
		if r == rune(attributeFunction[0]) {
			pos := i + w
			j := 1
			for j < n && pos < len(query) {
				var nr rune
				var nw int
				if query[pos] < utf8.RuneSelf {
					c := query[pos]
					if 'A' <= c && c <= 'Z' {
						c += 'a' - 'A'
					}
					nr, nw = rune(c), 1
				} else {
					nr, nw = utf8.DecodeRuneInString(query[pos:])
					nr = unicode.ToLower(nr)
				}
				if nr != rune(attributeFunction[j]) {
					break
				}
				pos += nw
				j++
			}
			if j == n {
				return true
			}
		}
		i += w
	}
	return false
}

const attributeFunction = "mysql_query_attribute_string"

// attributeCall is a call of mysql_query_attribute_string with a string
// literal for its argument: the name of the attribute it reads.
var attributeCall = regexp.MustCompile(`(?i)mysql_query_attribute_string\s*\(\s*(?:'((?:[^'\\]|\\.|'')*)'|"((?:[^"\\]|\\.|"")*)")\s*\)`)

// attributesRead is the names of the query attributes a statement reads
// (readsQueryAttributes), in the order it first names them. ok is false when
// it reads one whose name it does not spell as a string literal
// (mysql_query_attribute_string(@name)): then which it reads is not known,
// and every attribute sent with it is compared.
func attributesRead(query string) (names []string, ok bool) {
	calls := attributeCall.FindAllStringSubmatchIndex(query, -1)
	if len(calls) != strings.Count(strings.ToLower(query), attributeFunction) {
		return nil, false
	}
	seen := make(map[string]bool, len(calls))
	for _, c := range calls {
		// c[2:4] is a single-quoted name, c[4:6] a double-quoted one.
		var name string
		if c[2] >= 0 {
			name = unquoteSQLString(query[c[2]:c[3]], "'")
		} else {
			name = unquoteSQLString(query[c[4]:c[5]], `"`)
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names, true
}

// unquoteSQLString is the value of a SQL string literal's body s, quoted
// with quote: a doubled quote and a backslash escape stand for the
// character.
func unquoteSQLString(s, quote string) string {
	if !strings.ContainsAny(s, `\`+quote) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s):
			i++
		case s[i] == quote[0] && i+1 < len(s) && s[i+1] == quote[0]:
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// readAttributes is, of the query attributes a client sent (attrs), the
// ones a statement reads (names, attributesRead), keyed by name
// (body.attributes.<name>.value, the name in lower case). MySQL looks a
// name up in the connection's collation, and the first attribute sent with
// it wins. Under its default collations (utf8mb4_0900_ai_ci,
// latin1_swedish_ci; checked on 8.4) that is case-insensitive: a statement
// reading 'tenant' reads one sent as 'Tenant' or 'TENANT', and under
// utf8mb4 one sent as 'ténant'. So for each name it reads, the first one
// sent whose name is the same but for case, or, when none is, a NULL
// (mysql_query_attribute_string reads NULL then); and, under its own name,
// each one sent whose name keploy compares whatever the statement reads
// (foldableAttributeName). Compared with those, an attribute the statement
// does not read can make a call miss, never another tenant's rows answer
// it. The others are left out: a client sends ones that differ on every
// call (Connector/J 8.1+, the caller's OpenTelemetry traceparent), and
// compared, a statement that reads only 'tenant' never matched its
// recording. Keyed by name, the order the client sends them in moves no
// field, and noise written on the layout older versions compared
// (body.parameters.N: every attribute sent, by position, a traceparent sent
// first at 0) unchecks none of them.
//
// A stated limit: under a case-sensitive connection collation (_bin, _cs)
// MySQL reads only the attribute sent with the exact name, while this
// takes the first one sent whose name is the same but for case. So a call
// that sends two case-variants of a read name (Tenant=a, tenant=b), or
// spells it in another case than its recording did, can be answered with
// another value's rows. When every call sends the name once, spelled the
// same, keploy is only stricter than MySQL.
func readAttributes(attrs []mysql.Parameter, names []string) map[string]mysql.Parameter {
	out := make(map[string]mysql.Parameter, len(names))
	for _, name := range names {
		key := strings.ToLower(name)
		if _, dup := out[key]; dup {
			continue
		}
		read := mysql.Parameter{Type: uint16(mysql.FieldTypeNULL)}
		for _, a := range attrs {
			if strings.EqualFold(a.Name, name) {
				read = a
				break
			}
		}
		// The key names it: sent as Tenant or tenant, it is the same read.
		read.Name = key
		out[key] = read
	}
	for _, a := range attrs {
		key := strings.ToLower(a.Name)
		if _, seen := out[key]; seen || !foldableAttributeName(a.Name) {
			continue
		}
		a.Name = key
		out[key] = a
	}
	return out
}

// foldableAttributeName reports whether keploy compares an attribute sent
// as name whatever names the statement reads: one with a byte outside
// printable ASCII, which a collation may make equal to a name it differs
// from in more than case (an accent, which utf8mb4_0900_ai_ci ignores; a
// control character, which the Unicode collations ignore), or one that
// ends in a space. MySQL 8.4's lookup does not ignore a trailing space
// (checked under latin1_swedish_ci); such a name is compared only to be
// safe, since comparing an attribute can only make a call miss.
func foldableAttributeName(name string) bool {
	if strings.HasSuffix(name, " ") {
		return true
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] > 0x7e {
			return true
		}
	}
	return false
}

// executeBodyParameters is the parameters of a COM_STMT_EXECUTE (p) its body
// holds: its statement's own (executeOwnParameters), and when the statement
// (query) reads its query attributes, the ones it reads, by name (attrs,
// readAttributes). That needs where its own end, its statement's count
// (statementParams), and the names it reads (attributesRead), and a packet
// sent with its types (the one that sends their names); without them every
// one of its parameters is held, by position, and attrs is nil.
func executeBodyParameters(p *mysql.StmtExecutePacket, statementParams int, query string) (params []mysql.Parameter, attrs map[string]mysql.Parameter) {
	own := executeOwnParameters(p, statementParams)
	if !readsQueryAttributes(query) {
		return own, nil
	}
	names, ok := attributesRead(query)
	if !ok || statementParams < 0 || p.NewParamsBindFlag != 1 {
		return p.Parameters, nil
	}
	return own, readAttributes(p.Parameters[len(own):], names)
}

// parametersByIndex converts a parameter slice to an index-keyed map (see
// mysqlRequestBodyJSON for why an object beats an array here).
func parametersByIndex(params []mysql.Parameter) map[string]mysql.Parameter {
	out := make(map[string]mysql.Parameter, len(params))
	for i, p := range params {
		out[strconv.Itoa(i)] = p
	}
	return out
}
