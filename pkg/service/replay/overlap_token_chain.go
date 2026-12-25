package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func init() {
	overlapTokenChainResolver = resolveOverlapTokenChain
}

const (
	overlapTokenMinLen            = 8
	overlapTokenMaxComponentCalls = 8192
	overlapTokenPayloadBatch      = 64
	overlapTokenMaxBytesPerMock   = 256 * 1024
	overlapTokenMaxComponentBytes = 16 * 1024 * 1024
	overlapTokenMaxTokensPerMock  = 2048
	overlapTokenMaxWorkSteps      = 500_000
)

// resolveOverlapTokenChain implements Step (2b) of overlapping-test attribution:
// an open call A belongs to test T if A's recorded answer returns a value v
// (>= 8 chars) that stands as a whole token in the recorded REQUEST of a later
// call B whose owner is already fixed to T, subject to every strict guard:
//   - B began strictly after A was answered (B.ReqAt > A.ResAt);
//   - len(v) >= 8 and v appears as a whole token (never a substring);
//   - v is not a date, timestamp, boolean/null, or status/boilerplate word;
//   - exactly ONE call of the overlap component returned v;
//   - EVERY call of the component (other than A) whose request carries v began
//     after A was answered, is already fixed, and has the SAME owner T;
//   - v does NOT stand in the inbound request of any test of the component;
//   - A lies inside T's recorded window (T in A.FitTestIdxs);
//   - two eligible values of A pointing to different tests cancel out (no pick).
//
// Payloads parked on disk (LeavePayloadOnDisk) are loaded once for the
// component via models.WithPayloads and released before returning, keeping zero
// response/request bodies resident in memory.
func resolveOverlapTokenChain(
	openCalls []OverlapOpenCall,
	fixedCalls []OverlapFixedCall,
	componentTests []*models.TestCase,
) map[int32]int {
	nOpen := len(openCalls)
	nFixed := len(fixedCalls)
	if nOpen == 0 || nFixed == 0 {
		return nil
	}
	totalCalls := nOpen + nFixed
	if totalCalls > overlapTokenMaxComponentCalls {
		return nil
	}

	workLeft := overlapTokenMaxWorkSteps
	compBytesLeft := overlapTokenMaxComponentBytes

	// Collect whole tokens from every test's inbound request so values that
	// originated from any inbound test request are excluded. Missing test
	// metadata or truncated/undecodable inbound payloads mean incomplete
	// knowledge -> bail out conservatively for the component.
	testReqTokens := make(map[string]struct{}, len(componentTests)*8)
	for _, tc := range componentTests {
		workLeft--
		if workLeft <= 0 {
			return nil
		}
		if tc == nil || extractInboundTestRequestTokens(tc, testReqTokens, &compBytesLeft) {
			return nil
		}
	}

	// Per-call metadata, answer token sets (for uniqueness count across ALL
	// calls in the component), and request token inverted index (token -> list
	// of call slots carrying that token in their request).
	type callSlot struct {
		mockIdx int32
		reqAt   int64
		resAt   int64
		owner   int // -1 for open, >= 0 for fixed
		fitIdxs []int
		noLend  bool
	}
	slots := make([]callSlot, totalCalls)
	openAnsTokens := make([][]string, nOpen)
	returnCount := make(map[string]int, totalCalls*4)
	reqCarriers := make(map[string][]int, totalCalls*4)
	seenScratch := make(map[string]struct{}, 64)

	// Hydrate parked-on-disk payloads in small batches so peak memory stays
	// bounded even for large components, and release each batch immediately.
	batchRaw := make([]*models.Mock, 0, overlapTokenPayloadBatch)
	for batchStart := 0; batchStart < totalCalls; batchStart += overlapTokenPayloadBatch {
		batchEnd := batchStart + overlapTokenPayloadBatch
		if batchEnd > totalCalls {
			batchEnd = totalCalls
		}
		batchRaw = batchRaw[:0]
		for i := batchStart; i < batchEnd; i++ {
			if i < nOpen {
				batchRaw = append(batchRaw, openCalls[i].Mock)
			} else {
				batchRaw = append(batchRaw, fixedCalls[i-nOpen].Mock)
			}
		}
		resolved, _, err := models.WithPayloads(context.Background(), batchRaw)
		if err != nil || len(resolved) != len(batchRaw) {
			return nil
		}

		for offset, mk := range resolved {
			i := batchStart + offset
			workLeft--
			if workLeft <= 0 {
				return nil
			}
			if mk == nil || mk.PayloadOnDisk() {
				return nil
			}
			var slot callSlot
			if i < nOpen {
				slot = callSlot{
					mockIdx: openCalls[i].MockIdx,
					owner:   -1,
					fitIdxs: openCalls[i].FitTestIdxs,
					noLend:  models.IsMessageDelivery(mk) || models.IsAnswerPlaced(mk),
				}
			} else {
				fc := fixedCalls[i-nOpen]
				slot = callSlot{
					mockIdx: fc.MockIdx,
					owner:   fc.TestIdx,
				}
			}
			slot.reqAt, slot.resAt = overlapMockReqResNano(mk)
			slots[i] = slot

			// Extract answer tokens (deduplicated per call).
			clear(seenScratch)
			if extractMockAnswerTokens(mk, seenScratch, &compBytesLeft) {
				return nil
			}
			workLeft -= len(seenScratch)
			if workLeft <= 0 {
				return nil
			}
			if i < nOpen && len(seenScratch) > 0 {
				toks := make([]string, 0, len(seenScratch))
				for tok := range seenScratch {
					returnCount[tok]++
					toks = append(toks, tok)
				}
				sort.Strings(toks)
				openAnsTokens[i] = toks
			} else {
				for tok := range seenScratch {
					returnCount[tok]++
				}
			}

			// Extract request tokens (deduplicated per call) into carrier index.
			clear(seenScratch)
			if extractMockRequestTokens(mk, seenScratch, &compBytesLeft) {
				return nil
			}
			workLeft -= len(seenScratch)
			if workLeft <= 0 {
				return nil
			}
			for tok := range seenScratch {
				reqCarriers[tok] = append(reqCarriers[tok], i)
			}
		}
	}

	var out map[int32]int
	for i := 0; i < nOpen; i++ {
		a := slots[i]
		if a.noLend || len(a.fitIdxs) == 0 || len(openAnsTokens[i]) == 0 || a.resAt <= 0 {
			continue
		}
		candOwner := -1
		conflict := false
		for _, tok := range openAnsTokens[i] {
			workLeft--
			if workLeft <= 0 {
				return nil
			}
			if returnCount[tok] != 1 {
				continue
			}
			if _, inInbound := testReqTokens[tok]; inInbound {
				continue
			}
			if isOverlapTokenExcluded(tok) {
				continue
			}
			carriers := reqCarriers[tok]
			if len(carriers) == 0 {
				continue
			}
			tokOwner := -1
			valid := true
			laterCount := 0
			for _, bSlotIdx := range carriers {
				workLeft--
				if workLeft <= 0 {
					return nil
				}
				if bSlotIdx == i {
					// Token already present in A's own request -> not created by A.
					valid = false
					break
				}
				b := slots[bSlotIdx]
				// B must begin strictly after A was answered (both timestamps present).
				if b.reqAt <= 0 || b.reqAt <= a.resAt {
					valid = false
					break
				}
				// Every later call carrying tok must already be fixed and share the same owner.
				if b.owner < 0 {
					valid = false
					break
				}
				if tokOwner < 0 {
					tokOwner = b.owner
				} else if tokOwner != b.owner {
					valid = false
					break
				}
				laterCount++
			}
			if !valid || laterCount == 0 || tokOwner < 0 {
				continue
			}
			// A must lie inside tokOwner's recorded window (and have remaining cap).
			if !intSliceContains(a.fitIdxs, tokOwner) {
				continue
			}
			if candOwner < 0 {
				candOwner = tokOwner
			} else if candOwner != tokOwner {
				conflict = true
				break
			}
		}
		if !conflict && candOwner >= 0 {
			if out == nil {
				out = make(map[int32]int)
			}
			out[a.mockIdx] = candOwner
		}
	}
	return out
}

func overlapMockReqResNano(mk *models.Mock) (reqAt, resAt int64) {
	if mk == nil {
		return 0, 0
	}
	reqT := mk.Spec.ReqTimestampMock
	if reqT.IsZero() {
		reqT = models.PlaceOf(mk)
	}
	if !reqT.IsZero() {
		reqAt = reqT.UnixNano()
	}
	if !mk.Spec.ResTimestampMock.IsZero() {
		resAt = mk.Spec.ResTimestampMock.UnixNano()
		if reqAt > resAt {
			resAt = reqAt
		}
	}
	return reqAt, resAt
}

func isOverlapCompressedBinaryBody(headers map[string]string, body string) bool {
	if body == "" {
		return false
	}
	if !utf8.ValidString(body) || strings.IndexByte(body, 0) >= 0 {
		return true
	}
	if len(body) >= 2 && body[0] == 0x1f && body[1] == 0x8b {
		return true
	}
	for k, v := range headers {
		if strings.EqualFold(k, "Content-Encoding") {
			enc := strings.ToLower(strings.TrimSpace(v))
			if enc != "" && enc != "identity" {
				// Non-identity encoded body stored raw rather than decoded:
				// if it does not look like plain JSON/text, treat as undecodable.
				trimmed := strings.TrimSpace(body)
				if len(trimmed) > 0 && trimmed[0] != '{' && trimmed[0] != '[' && trimmed[0] != '<' {
					return true
				}
			}
			break
		}
	}
	return false
}

func hasOverlapJSONContentType(headers map[string]string) bool {
	for k, v := range headers {
		if strings.EqualFold(k, "Content-Type") {
			return strings.Contains(strings.ToLower(v), "json")
		}
	}
	return false
}

func scanTextWithDecoding(s string, dst map[string]struct{}, maxTokens int, allowJSONDecode bool) (truncated bool) {
	if scanWholeTokens(s, dst, maxTokens) {
		return true
	}
	if strings.IndexByte(s, '%') >= 0 {
		if unesc, err := url.QueryUnescape(s); err == nil && unesc != s {
			if scanWholeTokens(unesc, dst, maxTokens) {
				return true
			}
		}
	}
	if allowJSONDecode {
		trimmed := strings.TrimSpace(s)
		if len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
			if _, trunc := scanJSONAllTokens(trimmed, dst, maxTokens); trunc {
				return true
			}
		}
	}
	return false
}

// extractInboundTestRequestTokens collects all whole tokens (>= 8 chars) from
// a test case's inbound HTTP/gRPC request. Returns true if knowledge is
// incomplete (truncated or undecodable payload).
func extractInboundTestRequestTokens(tc *models.TestCase, dst map[string]struct{}, compBytesLeft *int) bool {
	if tc == nil {
		return true
	}
	if isOverlapCompressedBinaryBody(tc.HTTPReq.Header, tc.HTTPReq.Body) {
		return true
	}
	budget := overlapTokenMaxBytesPerMock
	incomplete := false
	scan := func(s string, allowJSON bool) {
		if s == "" || incomplete {
			return
		}
		if len(s) > budget || len(s) > *compBytesLeft {
			incomplete = true
			return
		}
		budget -= len(s)
		*compBytesLeft -= len(s)
		if scanTextWithDecoding(s, dst, 0, allowJSON) {
			incomplete = true
		}
	}
	scan(tc.HTTPReq.URL, false)
	for k, v := range tc.HTTPReq.URLParams {
		scan(k, false)
		scan(v, false)
	}
	for k, v := range tc.HTTPReq.Header {
		scan(k, false)
		scan(v, false)
	}
	scan(tc.HTTPReq.Body, true)
	for _, f := range tc.HTTPReq.Form {
		scan(f.Key, false)
		for _, v := range f.Values {
			scan(v, true)
		}
		for _, p := range f.Paths {
			scan(p, false)
		}
	}
	if tc.GrpcReq.Headers.PseudoHeaders != nil {
		for k, v := range tc.GrpcReq.Headers.PseudoHeaders {
			scan(k, false)
			scan(v, false)
		}
	}
	if tc.GrpcReq.Headers.OrdinaryHeaders != nil {
		for k, v := range tc.GrpcReq.Headers.OrdinaryHeaders {
			scan(k, false)
			scan(v, false)
		}
	}
	scan(tc.GrpcReq.Body.DecodedData, true)
	for _, extra := range tc.GrpcReq.AdditionalMessages {
		scan(extra.DecodedData, true)
	}
	return incomplete
}

// extractMockAnswerTokens collects candidate returned values (>= 8 chars) from
// a recorded dependency call's response across all supported protocols. Returns
// true if knowledge is incomplete (truncated or undecodable payload).
func extractMockAnswerTokens(mk *models.Mock, dst map[string]struct{}, compBytesLeft *int) bool {
	if mk == nil {
		return true
	}
	budget := overlapTokenMaxBytesPerMock
	incomplete := false
	addText := func(s string, preferJSON bool, expectJSON bool) {
		if s == "" || incomplete {
			return
		}
		if len(s) > budget || len(s) > *compBytesLeft {
			incomplete = true
			return
		}
		budget -= len(s)
		*compBytesLeft -= len(s)
		if preferJSON {
			decoded, trunc := scanJSONLeafValues(s, dst, overlapTokenMaxTokensPerMock)
			if trunc {
				incomplete = true
				return
			}
			if decoded {
				return
			}
			trimmed := strings.TrimSpace(s)
			if expectJSON || (len(trimmed) > 0 && trimmed[0] == '{') {
				incomplete = true
				return
			}
		}
		if scanWholeTokens(s, dst, overlapTokenMaxTokensPerMock) {
			incomplete = true
		}
	}

	if resp := mk.Spec.HTTPResp; resp != nil {
		if isOverlapCompressedBinaryBody(resp.Header, resp.Body) {
			return true
		}
		addText(resp.Body, true, hasOverlapJSONContentType(resp.Header))
		for k, v := range resp.Header {
			if isOverlapRespBoilerplateHeader(k) {
				continue
			}
			addText(v, false, false)
		}
	}
	if resp := mk.Spec.HTTP2Resp; resp != nil {
		if isOverlapCompressedBinaryBody(resp.Headers, resp.Body) {
			return true
		}
		addText(resp.Body, true, hasOverlapJSONContentType(resp.Headers))
		for k, v := range resp.Headers {
			if isOverlapRespBoilerplateHeader(k) {
				continue
			}
			addText(v, false, false)
		}
	}
	if resp := mk.Spec.GRPCResp; resp != nil {
		if resp.OmittedMessages > 0 {
			return true
		}
		addText(resp.Body.DecodedData, true, false)
		for _, extra := range resp.AdditionalMessages {
			addText(extra.DecodedData, true, false)
		}
		for k, v := range resp.Headers.OrdinaryHeaders {
			if isOverlapRespBoilerplateHeader(k) {
				continue
			}
			addText(v, false, false)
		}
	}
	if pg := mk.Spec.PostgresV3; pg != nil && pg.Query != nil && pg.Query.Response != nil {
		for _, row := range pg.Query.Response.Rows {
			for _, cell := range row {
				if cell.IsNull() {
					continue
				}
				if s := formatOverlapAnyScalar(cell.Value); s != "" {
					addText(s, true, false)
				}
			}
		}
	}
	for _, r := range mk.Spec.MySQLResponses {
		switch msg := r.Message.(type) {
		case *mysql.TextResultSet:
			if msg == nil {
				continue
			}
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				for _, col := range row.Values {
					if s := formatOverlapAnyScalar(col.Value); s != "" {
						addText(s, true, false)
					}
				}
			}
		case *mysql.BinaryProtocolResultSet:
			if msg == nil {
				continue
			}
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				for _, col := range row.Values {
					if s := formatOverlapAnyScalar(col.Value); s != "" {
						addText(s, true, false)
					}
				}
			}
		case *mysql.OKPacket:
			if msg != nil && msg.LastInsertID > 0 {
				addText(strconv.FormatUint(msg.LastInsertID, 10), false, false)
			}
		}
	}
	for _, r := range mk.Spec.MongoResponses {
		switch msg := r.Message.(type) {
		case *models.MongoOpMessage:
			if msg == nil {
				continue
			}
			for _, sec := range msg.Sections {
				addText(sec, true, false)
			}
		case *models.MongoOpReply:
			if msg == nil {
				continue
			}
			for _, doc := range msg.Documents {
				addText(doc, true, false)
			}
		}
	}
	for _, p := range mk.Spec.GenericResponses {
		for _, m := range p.Message {
			addText(m.Data, true, false)
		}
	}
	return incomplete
}

// extractMockRequestTokens collects all whole tokens (>= 8 chars) from a
// recorded dependency call's request across all supported protocols. Returns
// true if knowledge is incomplete (truncated or undecodable payload).
func extractMockRequestTokens(mk *models.Mock, dst map[string]struct{}, compBytesLeft *int) bool {
	if mk == nil {
		return true
	}
	budget := overlapTokenMaxBytesPerMock
	incomplete := false
	addText := func(s string, allowJSON bool) {
		if s == "" || incomplete {
			return
		}
		if len(s) > budget || len(s) > *compBytesLeft {
			incomplete = true
			return
		}
		budget -= len(s)
		*compBytesLeft -= len(s)
		if scanTextWithDecoding(s, dst, overlapTokenMaxTokensPerMock, allowJSON) {
			incomplete = true
		}
	}

	if req := mk.Spec.HTTPReq; req != nil {
		if isOverlapCompressedBinaryBody(req.Header, req.Body) {
			return true
		}
		addText(req.URL, false)
		for k, v := range req.URLParams {
			addText(k, false)
			addText(v, false)
		}
		for _, v := range req.Header {
			addText(v, false)
		}
		addText(req.Body, true)
		for _, f := range req.Form {
			addText(f.Key, false)
			for _, v := range f.Values {
				addText(v, true)
			}
			for _, p := range f.Paths {
				addText(p, false)
			}
		}
	}
	if req := mk.Spec.HTTP2Req; req != nil {
		if isOverlapCompressedBinaryBody(req.Headers, req.Body) {
			return true
		}
		addText(req.URL, false)
		for _, v := range req.Headers {
			addText(v, false)
		}
		addText(req.Body, true)
	}
	if req := mk.Spec.GRPCReq; req != nil {
		for _, v := range req.Headers.PseudoHeaders {
			addText(v, false)
		}
		for _, v := range req.Headers.OrdinaryHeaders {
			addText(v, false)
		}
		addText(req.Body.DecodedData, true)
		for _, extra := range req.AdditionalMessages {
			addText(extra.DecodedData, true)
		}
	}
	if pg := mk.Spec.PostgresV3; pg != nil && pg.Query != nil {
		addText(pg.Query.SQLNormalized, false)
		for _, cell := range pg.Query.BindValues {
			if !cell.IsNull() {
				addText(formatOverlapAnyScalar(cell.Value), true)
			}
		}
		for _, cell := range pg.Query.Literals {
			if !cell.IsNull() {
				addText(formatOverlapAnyScalar(cell.Value), true)
			}
		}
	}
	for _, r := range mk.Spec.MySQLRequests {
		switch msg := r.Message.(type) {
		case *mysql.QueryPacket:
			if msg != nil {
				addText(msg.Query, false)
			}
		case *mysql.StmtExecutePacket:
			if msg != nil {
				for _, param := range msg.Parameters {
					addText(formatOverlapAnyScalar(param.Value), true)
				}
			}
		}
	}
	for _, r := range mk.Spec.MongoRequests {
		switch msg := r.Message.(type) {
		case *models.MongoOpMessage:
			if msg == nil {
				continue
			}
			for _, sec := range msg.Sections {
				addText(sec, true)
			}
		case *models.MongoOpQuery:
			if msg != nil {
				addText(msg.Query, true)
			}
		case *models.MongoOpUpdate:
			if msg != nil {
				addText(msg.Selector, true)
				addText(msg.Update, true)
			}
		case *models.MongoOpInsert:
			if msg != nil {
				for _, doc := range msg.Documents {
					addText(doc, true)
				}
			}
		}
	}
	for _, p := range mk.Spec.GenericRequests {
		for _, m := range p.Message {
			addText(m.Data, true)
		}
	}
	return incomplete
}

func formatOverlapAnyScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case int:
		return strconv.Itoa(x)
	case int16:
		return strconv.FormatInt(int64(x), 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint32:
		return strconv.FormatUint(uint64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case bool:
		return ""
	case time.Time:
		return ""
	default:
		return fmt.Sprint(x)
	}
}

// scanJSONLeafValues parses s as JSON and emits leaf string/number values (never
// JSON object keys) into dst. Returns (decoded, truncated).
func scanJSONLeafValues(s string, dst map[string]struct{}, maxTokens int) (decoded bool, truncated bool) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false, false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return false, false
	}
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if truncated {
			return
		}
		if depth > 16 {
			truncated = true
			return
		}
		switch x := v.(type) {
		case map[string]any:
			for _, val := range x {
				walk(val, depth+1)
				if truncated {
					return
				}
			}
		case []any:
			for _, elem := range x {
				walk(elem, depth+1)
				if truncated {
					return
				}
			}
		case string:
			if isOverlapDateOrTimestamp(strings.TrimSpace(x)) {
				return
			}
			if scanWholeTokens(x, dst, maxTokens) {
				truncated = true
			}
		case json.Number:
			ns := x.String()
			if len(ns) >= overlapTokenMinLen {
				if _, exists := dst[ns]; !exists {
					if maxTokens > 0 && len(dst) >= maxTokens {
						truncated = true
						return
					}
					dst[ns] = struct{}{}
				}
			}
		}
	}
	walk(root, 0)
	return true, truncated
}

// scanJSONAllTokens parses s as JSON and emits whole tokens from both keys and
// decoded string/number values so JSON-escaped tokens (\uXXXX, \/) in requests
// are always indexed.
func scanJSONAllTokens(s string, dst map[string]struct{}, maxTokens int) (decoded bool, truncated bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return false, false
	}
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if truncated {
			return
		}
		if depth > 16 {
			truncated = true
			return
		}
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if scanWholeTokens(k, dst, maxTokens) {
					truncated = true
					return
				}
				walk(val, depth+1)
				if truncated {
					return
				}
			}
		case []any:
			for _, elem := range x {
				walk(elem, depth+1)
				if truncated {
					return
				}
			}
		case string:
			if scanWholeTokens(x, dst, maxTokens) {
				truncated = true
			}
		case json.Number:
			ns := x.String()
			if len(ns) >= overlapTokenMinLen {
				if _, exists := dst[ns]; !exists {
					if maxTokens > 0 && len(dst) >= maxTokens {
						truncated = true
						return
					}
					dst[ns] = struct{}{}
				}
			}
		}
	}
	walk(root, 0)
	return true, truncated
}

// scanWholeTokens extracts maximal contiguous runs of [0-9A-Za-z._-] (trimming
// leading/trailing '.' or '-') of length >= overlapTokenMinLen into dst.
// Returns true if maxTokens was exceeded (incomplete scan).
func scanWholeTokens(s string, dst map[string]struct{}, maxTokens int) bool {
	n := len(s)
	i := 0
	for i < n {
		for i < n && !isOverlapTokenChar(s[i]) {
			i++
		}
		start := i
		for i < n && isOverlapTokenChar(s[i]) {
			i++
		}
		if i-start < overlapTokenMinLen {
			continue
		}
		tok := strings.Trim(s[start:i], ".-")
		if len(tok) >= overlapTokenMinLen {
			if _, exists := dst[tok]; !exists {
				if maxTokens > 0 && len(dst) >= maxTokens {
					return true
				}
				dst[tok] = struct{}{}
			}
		}
	}
	return false
}

func isOverlapTokenChar(c byte) bool {
	return (c >= '0' && c <= '9') ||
		(c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		c == '_' || c == '-' || c == '.'
}

func isOverlapRespBoilerplateHeader(name string) bool {
	lk := strings.ToLower(strings.TrimSpace(name))
	switch lk {
	case "date", "expires", "last-modified", "content-type", "content-length",
		"server", "connection", "keep-alive", "cache-control", "vary",
		"transfer-encoding", "content-encoding", "accept-ranges",
		"strict-transport-security", "x-content-type-options", "x-frame-options",
		"x-xss-protection", "referrer-policy", "content-security-policy",
		"alt-svc", "via", "age", "pragma", "trailer", "upgrade",
		"grpc-status", "grpc-message", "grpc-encoding", "grpc-accept-encoding":
		return true
	}
	return strings.HasPrefix(lk, "access-control-")
}

// isOverlapTokenExcluded enforces the token exclusion list: length < 8, dates
// and times, booleans/null, status/boilerplate words, and trivial
// repeated-character strings.
func isOverlapTokenExcluded(tok string) bool {
	if len(tok) < overlapTokenMinLen {
		return true
	}
	if isOverlapRepeatedChar(tok) {
		return true
	}
	low := strings.ToLower(tok)
	if overlapExcludedWords[low] {
		return true
	}
	if isOverlapDateOrTimestamp(tok) {
		return true
	}
	return false
}

func isOverlapRepeatedChar(s string) bool {
	c0 := s[0]
	for i := 1; i < len(s); i++ {
		if s[i] != c0 {
			return false
		}
	}
	return true
}

// isOverlapDateOrTimestamp rejects ISO-8601 dates/timestamps, compact
// YYYYMMDD[HHMMSS] timestamps, slash/dot dates, and plausible Unix epoch
// seconds/milliseconds/microseconds/nanoseconds (1970..2100).
func isOverlapDateOrTimestamp(s string) bool {
	n := len(s)
	// ISO date prefix YYYY-MM-DD or YYYY.MM.DD (optionally followed by time).
	if n >= 10 && isAllDigits(s[0:4]) && (s[4] == '-' || s[4] == '.') &&
		isAllDigits(s[5:7]) && s[7] == s[4] && isAllDigits(s[8:10]) {
		yr, _ := strconv.Atoi(s[0:4])
		mo, _ := strconv.Atoi(s[5:7])
		dy, _ := strconv.Atoi(s[8:10])
		if yr >= 1970 && yr <= 2100 && mo >= 1 && mo <= 12 && dy >= 1 && dy <= 31 {
			if n == 10 || s[10] == 'T' || s[10] == 't' || s[10] == '_' || s[10] == '-' {
				return true
			}
		}
	}
	// Pure digits: check compact YYYYMMDD / YYYYMMDDHHMMSS or Unix epoch.
	if isAllDigits(s) {
		if n == 8 || n == 14 {
			yr, _ := strconv.Atoi(s[0:4])
			mo, _ := strconv.Atoi(s[4:6])
			dy, _ := strconv.Atoi(s[6:8])
			if yr >= 1970 && yr <= 2100 && mo >= 1 && mo <= 12 && dy >= 1 && dy <= 31 {
				return true
			}
		}
		// Unix epoch: 10 digits (seconds 1e9..4e9, ~2001..2096), 13 digits (ms),
		// 16 digits (us), 19 digits (ns).
		if n == 10 || n == 13 || n == 16 || n == 19 {
			if sec, err := strconv.ParseInt(s[:10], 10, 64); err == nil && sec >= 946684800 && sec <= 4102444800 {
				return true
			}
		}
	}
	// Fractional-second tail split from an ISO timestamp (e.g. "00.123456789Z").
	if n >= 8 && isAllDigits(s[0:2]) && s[2] == '.' {
		tail := strings.TrimSuffix(strings.TrimSuffix(s[3:], "Z"), "z")
		if len(tail) >= 3 && isAllDigits(tail) {
			return true
		}
	}
	// Standard Go time layouts as fallback for RFC3339 / RFC1123 variants.
	for _, layout := range []string{time.RFC3339, time.RFC3339Nano, "2006-01-02T15:04:05"} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

var overlapExcludedWords = map[string]bool{
	"accepted":            true,
	"application":         true,
	"approved":            true,
	"authorized":          true,
	"available":           true,
	"bad_gateway":         true,
	"bad-gateway":         true,
	"bad_request":         true,
	"bad-request":         true,
	"canceled":            true,
	"cancelled":           true,
	"complete":            true,
	"completed":           true,
	"confirmed":           true,
	"conflict":            true,
	"connected":           true,
	"continue":            true,
	"declined":            true,
	"deferred":            true,
	"delivered":           true,
	"disabled":            true,
	"duplicate":           true,
	"encoding":            true,
	"finished":            true,
	"forbidden":           true,
	"inactive":            true,
	"in_progress":         true,
	"in-progress":         true,
	"internal":            true,
	"keep-alive":          true,
	"keep_alive":          true,
	"localhost":           true,
	"modified":            true,
	"multipart":           true,
	"no-cache":            true,
	"no_cache":            true,
	"no-store":            true,
	"no_store":            true,
	"not_found":           true,
	"not-found":           true,
	"not_modified":        true,
	"not-modified":        true,
	"partially":           true,
	"permanent":           true,
	"processing":          true,
	"protocol":            true,
	"published":           true,
	"received":            true,
	"redirect":            true,
	"rejected":            true,
	"released":            true,
	"replaced":            true,
	"request":             true,
	"required":            true,
	"resolved":            true,
	"response":            true,
	"retrying":            true,
	"rollback":            true,
	"scheduled":           true,
	"selected":            true,
	"service_unavailable": true,
	"service-unavailable": true,
	"standard":            true,
	"succeeded":           true,
	"successful":          true,
	"suspended":           true,
	"temporary":           true,
	"timed_out":           true,
	"timed-out":           true,
	"unauthorized":        true,
	"unavailable":         true,
	"undefined":           true,
	"unhealthy":           true,
	"unprocessable":       true,
	"unverified":          true,
	"validated":           true,
	"verified":            true,
	"127.0.0.1":           true,
}
