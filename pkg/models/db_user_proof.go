package models

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

const (
	dbProofWriteLeadWindow = 30 * time.Second
	dbProofMaxEvents       = 100000
	dbProofMaxUsersPerQ    = 64
)

// DBUserProofQuestion identifies one read question as the parser already has it.
type DBUserProofQuestion struct {
	Kind       Kind
	Database   string
	Statement  string
	Collection string
	Params     []string
}

type dbProofKey struct {
	qHash  [32]byte
	u1, u2 string
}

// DBUserViewProof proves per question whether two DB logins see different data:
// both asked the equal question in turn (A, B, A, B), each got its own same
// answer across the write-free span, answers differ beyond dates/times/receipts,
// and no server-reported write lay in that database in [first-30s, last].
type DBUserViewProof struct {
	incomplete bool
	proven     map[dbProofKey]struct{}
}

func (p *DBUserViewProof) Incomplete() bool { return p == nil || p.incomplete }

func (p *DBUserViewProof) UsersSeeDifferentDataOn(q DBUserProofQuestion, userA, userB string) bool {
	u1, u2 := strings.TrimSpace(userA), strings.TrimSpace(userB)
	if p == nil || p.incomplete || len(p.proven) == 0 || u1 == "" || u2 == "" || u1 == u2 {
		return false
	}
	if u1 > u2 {
		u1, u2 = u2, u1
	}
	qh, ok := hashProofQuestion(q)
	_, found := p.proven[dbProofKey{qHash: qh, u1: u1, u2: u2}]
	return ok && found
}

func FormatPGProofParams(binds, literals PostgresV3Cells) []string {
	if len(binds)+len(literals) == 0 {
		return nil
	}
	out := make([]string, 0, len(binds)+len(literals))
	for _, c := range binds {
		out = append(out, fmtParam(c.Value))
	}
	for _, c := range literals {
		out = append(out, "L:"+fmtParam(c.Value))
	}
	return out
}

func FormatMySQLProofParams(params []mysql.Parameter) []string {
	if len(params) == 0 {
		return nil
	}
	out := make([]string, len(params))
	for i, p := range params {
		out[i] = fmtParam(p.Value)
	}
	return out
}

// MongoProofQuestion extracts the canonical DBUserProofQuestion for a Mongo
// read request (find/count/distinct/aggregate), matching the proof builder.
func MongoProofQuestion(reqs []MongoRequest) (DBUserProofQuestion, bool) {
	for _, r := range reqs {
		if doc, cmd, nsDB, rawW := mongoReq(r.Message); !rawW && doc != nil {
			if q, ok := mongoDocQ(doc, cmd, nsDB); ok {
				return q, true
			}
		}
	}
	return DBUserProofQuestion{}, false
}

func mongoDocQ(doc map[string]any, cmd, nsDB string) (DBUserProofQuestion, bool) {
	if !strings.Contains("|find|count|distinct|aggregate|", "|"+cmd+"|") || (cmd == "aggregate" && mongoAggHas(doc, "$out", "$merge", "$sample")) {
		return DBUserProofQuestion{}, false
	}
	db, _ := doc["$db"].(string)
	if db == "" {
		db = nsDB
	}
	coll, _ := doc[cmd].(string)
	if db == "" || coll == "" || db == "admin" || db == "local" || db == "config" || strings.HasPrefix(coll, "system.") {
		return DBUserProofQuestion{}, false
	}
	if cmd == "find" && (doc["limit"] != nil || doc["skip"] != nil || doc["singleBatch"] == true) && doc["sort"] == nil {
		return DBUserProofQuestion{}, false
	}
	if cmd == "aggregate" && mongoAggUnorderedOrClock(doc) {
		return DBUserProofQuestion{}, false
	}
	shape := map[string]any{}
	for k, v := range doc {
		if k == cmd || strings.Contains("|$db|lsid|$clusterTime|$readPreference|readConcern|writeConcern|maxTimeMS|comment|txnNumber|autocommit|startTransaction|batchSize|noCursorTimeout|tailable|awaitData|allowPartialResults|oplogReplay|apiVersion|apiStrict|apiDeprecationErrors|bypassDocumentValidation|", "|"+k+"|") {
			continue
		}
		shape[k] = v
	}
	p := "{}"
	if len(shape) > 0 {
		if raw, err := json.Marshal(shape); err == nil {
			p = string(raw)
		}
	}
	return DBUserProofQuestion{Kind: Mongo, Database: db, Statement: cmd, Collection: coll, Params: []string{p}}, true
}

func canonNumeric(n pgtype.Numeric) string {
	if !n.Valid {
		return "<NULL>"
	}
	if n.NaN {
		return "D:NaN"
	}
	if n.InfinityModifier != pgtype.Finite {
		return fmt.Sprintf("D:Inf:%d", n.InfinityModifier)
	}
	if n.Int == nil {
		return "D:0"
	}
	s := n.Int.String()
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	exp := int(n.Exp)
	for exp < 0 && len(s) > 1 && s[len(s)-1] == '0' {
		s = s[:len(s)-1]
		exp++
	}
	if s == "0" {
		return "D:0"
	}
	if exp > 0 {
		s += strings.Repeat("0", exp)
		exp = 0
	}
	prefix := "D:"
	if neg {
		prefix = "D:-"
	}
	if exp == 0 {
		return prefix + s
	}
	return prefix + s + "e" + strconv.Itoa(exp)
}

func fmtParam(v any) string {
	switch x := v.(type) {
	case nil:
		return "<NULL>"
	case []byte:
		return "B:" + string(x)
	case string:
		return "S:" + x
	case bool:
		return "BOOL:" + strconv.FormatBool(x)
	case int:
		return "I:" + strconv.FormatInt(int64(x), 10)
	case int8:
		return "I:" + strconv.FormatInt(int64(x), 10)
	case int16:
		return "I:" + strconv.FormatInt(int64(x), 10)
	case int32:
		return "I:" + strconv.FormatInt(int64(x), 10)
	case int64:
		return "I:" + strconv.FormatInt(x, 10)
	case uint:
		return "I:" + strconv.FormatUint(uint64(x), 10)
	case uint8:
		return "I:" + strconv.FormatUint(uint64(x), 10)
	case uint16:
		return "I:" + strconv.FormatUint(uint64(x), 10)
	case uint32:
		return "I:" + strconv.FormatUint(uint64(x), 10)
	case uint64:
		return "I:" + strconv.FormatUint(x, 10)
	case float32:
		return "F:" + strconv.FormatFloat(float64(x), 'g', 6, 32)
	case float64:
		return "F:" + strconv.FormatFloat(x, 'g', -1, 64)
	case pgtype.Numeric:
		return canonNumeric(x)
	case *pgtype.Numeric:
		if x == nil {
			return "<NULL>"
		}
		return canonNumeric(*x)
	case time.Time:
		return "T:" + x.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("%T:%v", v, v)
}

func hashProofQuestion(q DBUserProofQuestion) ([32]byte, bool) {
	db, coll, stmt := strings.TrimSpace(q.Database), strings.TrimSpace(q.Collection), strings.Join(strings.Fields(q.Statement), " ")
	if q.Kind == Mongo {
		stmt = strings.ToLower(stmt)
	} else {
		db = strings.ToLower(db)
	}
	if db == "" || stmt == "" || (q.Kind == Mongo && coll == "") {
		return [32]byte{}, false
	}
	var b bytes.Buffer
	b.WriteString(string(q.Kind) + "\x00" + db + "\x00" + stmt + "\x00" + coll)
	for _, p := range q.Params {
		var v any
		if q.Kind == Mongo && json.Unmarshal([]byte(strings.TrimSpace(p)), &v) == nil {
			if raw, err := json.Marshal(v); err == nil {
				p = string(raw)
			}
		}
		b.WriteString("\x00" + strconv.Itoa(len(p)) + ":" + p)
	}
	return sha256.Sum256(b.Bytes()), true
}

func BuildDBUserViewProof(kind Kind, mocks []*Mock) *DBUserViewProof {
	b := NewDBUserViewProofBuilder(kind)
	for _, m := range mocks {
		b.Add(m)
	}
	return b.Finalize()
}

type dbEvt struct {
	ts, endTS                          time.Time
	seq                                uint64
	op                                 uint8 // 1=read 2=write 3=auth/db 4=authFin 5=prep 6=tx
	connID, user, db, stmt             string
	params                             []string
	stmtID                             uint32
	qHash, ans                         [32]byte
	hasQ, ok, done, setTx, inTx, unkDB bool
}

type DBUserViewProofBuilder struct {
	kind       Kind
	seq        uint64
	incomplete bool
	evts       []dbEvt
	buf        bytes.Buffer
}

func NewDBUserViewProofBuilder(kind Kind) *DBUserViewProofBuilder {
	return &DBUserViewProofBuilder{kind: kind}
}
func (b *DBUserViewProofBuilder) MarkIncomplete()  { b.incomplete = true }
func (b *DBUserViewProofBuilder) Incomplete() bool { return b.incomplete }
func (b *DBUserViewProofBuilder) push(e dbEvt) {
	if len(b.evts) >= dbProofMaxEvents {
		b.incomplete, b.evts = true, nil
		return
	}
	b.evts = append(b.evts, e)
}

func (b *DBUserViewProofBuilder) Add(m *Mock) {
	if b == nil || b.incomplete || m == nil || m.Kind != b.kind {
		return
	}
	reqTS, endTS := m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock
	if endTS.IsZero() || (!reqTS.IsZero() && endTS.Before(reqTS)) {
		endTS = reqTS
	}
	switch b.kind {
	case PostgresV3:
		b.addPG(m, reqTS, endTS)
	case MySQL:
		b.addMySQL(m, reqTS, endTS)
	case Mongo:
		b.addMongo(m, reqTS, endTS)
	}
}

func (b *DBUserViewProofBuilder) addPG(m *Mock, reqTS, endTS time.Time) {
	if m.Spec.PostgresV3 == nil || m.Spec.PostgresV3.Query == nil {
		return
	}
	q, db := m.Spec.PostgresV3.Query, strings.ToLower(strings.TrimSpace(m.Spec.Metadata["database"]))
	b.seq++
	if q.Response == nil {
		b.push(dbEvt{ts: reqTS, endTS: endTS, seq: b.seq, op: 2, db: db})
		return
	}
	if q.Response.Error != nil {
		return
	}
	tag, cls := firstWordUpper(q.Response.CommandComplete), strings.ToUpper(strings.TrimSpace(q.Class))
	if tag == "" || cls == "WRITE" || cls == "DDL" || !strings.Contains("|SELECT|FETCH|SHOW|EXPLAIN|VALUES|BEGIN|START|ROLLBACK|SAVEPOINT|RELEASE|PREPARE|DEALLOCATE|CLOSE|LISTEN|UNLISTEN|SET|RESET|", "|"+tag+"|") || isWithWrite(q.SQLNormalized) {
		b.push(dbEvt{ts: reqTS, endTS: endTS, seq: b.seq, op: 2, db: db})
		return
	}
	tx, user := strings.ToLower(strings.TrimSpace(q.PrecedingTxState)), cleanUser(m.Spec.Metadata["user"], m.Noise)
	if tag != "SELECT" || (tx != "" && tx != "idle" && tx != "i") || user == "" || db == "" || cls == "CATALOG" || cls == "MIGRATION" || cls == "VALIDATION" || isNonProofSQL(q.SQLNormalized) || pgRowsHaveRaw(q.Response.Rows) {
		return
	}
	if qh, ok := hashProofQuestion(DBUserProofQuestion{Kind: PostgresV3, Database: db, Statement: q.SQLNormalized, Params: FormatPGProofParams(q.BindValues, q.Literals)}); ok {
		b.push(dbEvt{ts: reqTS, endTS: endTS, seq: b.seq, op: 1, db: db, user: user, qHash: qh, hasQ: true, ans: hashAnswer(&b.buf, q.Response.Rows)})
	}
}

func (b *DBUserViewProofBuilder) addMySQL(m *Mock, reqTS, endTS time.Time) {
	cid, mu := strings.TrimSpace(m.Spec.Metadata["connID"]), cleanUser(m.Spec.Metadata["user"], m.Noise)
	unkDB := strings.EqualFold(m.Spec.Metadata["databaseUnknown"], "true")
	mdb, metaTx := strings.ToLower(strings.TrimSpace(m.Spec.Metadata["database"])), strings.EqualFold(m.Spec.Metadata["inTx"], "true")
	if unkDB {
		mdb = ""
	}
	resps, hydrated := m.Spec.MySQLResponses, len(m.Spec.MySQLResponses) > 0
	ensureMySQLResps := func() bool {
		if hydrated {
			return true
		}
		hydrated = true
		if m.spilled != nil && m.spilled.hydrate != nil {
			sr, err := m.spilled.hydrate()
			if err != nil {
				b.incomplete = true
				return false
			}
			resps = sr.MySQL
		}
		return true
	}
	hsFinalOK := func() bool {
		if !ensureMySQLResps() || len(resps) == 0 {
			return false
		}
		for _, r := range resps {
			switch r.Message.(type) {
			case *mysql.ERRPacket, mysql.ERRPacket:
				return false
			}
		}
		switch resps[len(resps)-1].Message.(type) {
		case *mysql.OKPacket, mysql.OKPacket:
			return true
		}
		return false
	}
	for i, req := range m.Spec.MySQLRequests {
		if !hydrated && m.spilled != nil && m.spilled.hydrate != nil {
			switch r := req.Message.(type) {
			case *mysql.QueryPacket:
				if r != nil && !isWithWrite(r.Query) {
					if !ensureMySQLResps() {
						return
					}
				}
			case *mysql.StmtExecutePacket:
				if r != nil && !isWithWrite(req.StoredQuery()) {
					if !ensureMySQLResps() {
						return
					}
				}
			case *mysql.InitDBPacket, *mysql.StmtPreparePacket:
				if !ensureMySQLResps() {
					return
				}
			}
		}
		var resp any
		if i < len(resps) {
			resp = resps[i].Message
		}
		b.seq++
		switch resp.(type) {
		case *mysql.ERRPacket, mysql.ERRPacket:
			continue
		}
		var okPkt *mysql.OKPacket
		isOK := false
		switch p := resp.(type) {
		case *mysql.OKPacket:
			okPkt, isOK = p, p != nil
		case mysql.OKPacket:
			cp := p
			okPkt, isOK = &cp, true
		}
		e := dbEvt{ts: reqTS, endTS: endTS, seq: b.seq, connID: cid, user: mu, db: mdb, ok: isOK, inTx: metaTx, unkDB: unkDB}
		switch r := req.Message.(type) {
		case *mysql.HandshakeResponse41Packet:
			if r != nil && cid != "" && hsFinalOK() {
				e.op, e.ok, e.done, e.user, e.db = 3, true, true, cleanUser(r.Username, m.Noise), strings.ToLower(strings.TrimSpace(r.Database))
				b.push(e)
			}
		case mysql.HandshakeResponse41Packet:
			if cid != "" && hsFinalOK() {
				e.op, e.ok, e.done, e.user, e.db = 3, true, true, cleanUser(r.Username, m.Noise), strings.ToLower(strings.TrimSpace(r.Database))
				b.push(e)
			}
		case *mysql.ChangeUserPacket, mysql.ChangeUserPacket:
			if cid != "" {
				e.op, e.ok, e.done, e.user, e.db = 3, false, true, "", ""
				b.push(e)
			}
		case *mysql.InitDBPacket:
			if r != nil && isOK && cid != "" {
				e.op, e.done, e.user, e.db = 3, true, "", strings.ToLower(strings.TrimSpace(r.Schema))
				b.push(e)
			}
		case *mysql.StmtPreparePacket:
			if pok, _ := resp.(*mysql.StmtPrepareOkPacket); r != nil && pok != nil && cid != "" {
				e.op, e.stmtID, e.stmt = 5, pok.StatementID, r.Query
				b.push(e)
			}
		case *mysql.StmtClosePacket:
			if r != nil && cid != "" {
				e.op, e.stmtID = 5, r.StatementID
				b.push(e)
			}
		case *mysql.QueryPacket, *mysql.StmtExecutePacket:
			if qp, ok := r.(*mysql.QueryPacket); ok && qp != nil {
				e.stmt = qp.Query
			} else if ep, ok := r.(*mysql.StmtExecutePacket); ok && ep != nil {
				e.stmtID, e.params = ep.StatementID, FormatMySQLProofParams(ep.Parameters)
				e.stmt = req.StoredQuery()
			}
			if isOK {
				fw := firstWordUpper(e.stmt)
				e.setTx, e.inTx, e.op = true, (okPkt != nil && okPkt.StatusFlags&0x0001 != 0) || fw == "BEGIN" || fw == "START", 2
				if fw == "USE" && okPkt != nil && okPkt.AffectedRows == 0 && cid != "" {
					if f := strings.Fields(stripLeadingSQLComments(e.stmt)); len(f) >= 2 {
						e.op, e.done, e.user, e.db = 3, true, "", strings.ToLower(strings.Trim(f[1], "`;"))
					}
				} else if okPkt != nil && okPkt.AffectedRows == 0 && fw != "" && strings.Contains("|SET|BEGIN|START|ROLLBACK|SAVEPOINT|RELEASE|SHOW|EXPLAIN|DESCRIBE|DESC|", "|"+fw+"|") {
					e.op = 6
				}
			} else if rs, ok := resp.(*mysql.TextResultSet); ok && rs != nil && !isWithWrite(e.stmt) {
				e.op, e.ans = 1, hashAnswer(&b.buf, rs.Rows)
			} else if rs, ok := resp.(*mysql.BinaryProtocolResultSet); ok && rs != nil && !isWithWrite(e.stmt) {
				e.op, e.ans = 1, hashAnswer(&b.buf, rs.Rows)
			} else {
				e.op = 2
			}
			if e.op == 2 {
				e.stmt = ""
			}
			b.push(e)
		}
	}
}

func (b *DBUserViewProofBuilder) addMongo(m *Mock, reqTS, endTS time.Time) {
	cid, mu := strings.TrimSpace(m.Spec.Metadata["connID"]), cleanUser(m.Spec.Metadata["authUser"], m.Noise)
	if mu == "" {
		mu = cleanUser(m.Spec.Metadata["user"], m.Noise)
	}
	resps, hydrated := m.Spec.MongoResponses, len(m.Spec.MongoResponses) > 0
	for i, req := range m.Spec.MongoRequests {
		b.seq++
		doc, cmd, nsDB, rawW := mongoReq(req.Message)
		if rawW {
			if nsDB == "admin" {
				nsDB = ""
			}
			b.push(dbEvt{ts: reqTS, endTS: endTS, seq: b.seq, op: 2, db: nsDB})
			continue
		}
		if doc == nil || cmd == "" {
			continue
		}
		db, _ := doc["$db"].(string)
		if db == "" {
			db = nsDB
		}
		aggW := cmd == "aggregate" && mongoAggHas(doc, "$out", "$merge")
		if !hydrated && !aggW && strings.Contains("|hello|isMaster|ismaster|saslStart|saslContinue|authenticate|find|count|distinct|aggregate|", "|"+cmd+"|") {
			hydrated = true
			if m.spilled != nil && m.spilled.hydrate != nil {
				sr, err := m.spilled.hydrate()
				if err != nil {
					b.incomplete = true
					return
				}
				resps = sr.Mongo
			}
		}
		var resp any
		if i < len(resps) {
			resp = resps[i].Message
		}
		rDoc, _ := mongoDoc(resp)
		rOK := rDoc != nil && mongoNum(rDoc["ok"]) > 0
		e := dbEvt{ts: reqTS, endTS: endTS, seq: b.seq, connID: cid, user: mu, db: db, ok: rOK}
		switch {
		case cmd == "hello" || cmd == "isMaster" || cmd == "ismaster":
			if rOK && cid != "" {
				if sa, _ := doc["speculativeAuthenticate"].(map[string]any); sa != nil {
					if sr, _ := rDoc["speculativeAuthenticate"].(map[string]any); sr != nil {
						if u := scramUser(sa["payload"], m.Noise); u != "" {
							e.op, e.user, e.done = 3, u, sr["done"] == true
							b.push(e)
						}
					}
				}
			}
		case cmd == "saslStart" || cmd == "saslContinue":
			if cid != "" {
				e.op, e.done = 4, rDoc["done"] == true
				if cmd == "saslStart" {
					e.op, e.user = 3, scramUser(doc["payload"], m.Noise)
				}
				b.push(e)
			}
		case cmd == "authenticate" || cmd == "logout":
			if cid != "" {
				u, _ := doc["user"].(string)
				if cmd == "logout" {
					e.op, e.ok, e.done, e.user = 3, false, true, ""
					b.push(e)
				} else if rOK && cleanUser(u, m.Noise) != "" {
					e.op, e.done, e.user = 3, true, cleanUser(u, m.Noise)
					b.push(e)
				}
			}
		case strings.Contains("|ping|buildInfo|buildinfo|getParameter|endSessions|getMore|killCursors|listCollections|listDatabases|whatsmyuri|connectionStatus|serverStatus|replSetGetStatus|hostInfo|features|getCmdLineOpts|getLog|listIndexes|collStats|dbStats|explain|abortTransaction|", "|"+cmd+"|"):
		case (cmd == "find" || cmd == "count" || cmd == "distinct" || cmd == "aggregate") && !aggW:
			if !rOK || doc["txnNumber"] != nil || doc["startTransaction"] == true || doc["autocommit"] == false {
				continue
			}
			if cm, _ := rDoc["cursor"].(map[string]any); cm != nil && mongoNum(cm["id"]) != 0 && ((cmd == "find" && doc["sort"] == nil) || (cmd == "aggregate" && !mongoAggHas(doc, "$sort"))) {
				continue
			}
			if q, ok := mongoDocQ(doc, cmd, nsDB); ok {
				if qh, ok := hashProofQuestion(q); ok {
					e.op, e.qHash, e.hasQ, e.ans = 1, qh, true, hashAnswer(&b.buf, rDoc)
					b.push(e)
				}
			}
		default:
			if db == "admin" {
				db = ""
			}
			e.op, e.db = 2, db
			b.push(e)
		}
	}
}

func (b *DBUserViewProofBuilder) Finalize() *DBUserViewProof {
	if b == nil || b.incomplete {
		return &DBUserViewProof{incomplete: true}
	}
	sort.Slice(b.evts, func(i, j int) bool {
		if !b.evts[i].ts.Equal(b.evts[j].ts) {
			return b.evts[i].ts.Before(b.evts[j].ts)
		}
		return b.evts[i].seq < b.evts[j].seq
	})
	type cs struct {
		user, pending, db string
		inTx              bool
		stmts             map[uint32]string
	}
	type wSpan struct{ start, end, maxEnd time.Time }
	type qg struct {
		qHash [32]byte
		db    string
	}
	conns, byDB, zeroDB, groups := map[string]*cs{}, map[string][]wSpan{}, map[string]bool{}, map[qg][]dbEvt{}
	addW := func(db string, s, e time.Time) {
		if s.IsZero() && e.IsZero() {
			zeroDB[db] = true
		} else {
			byDB[db] = append(byDB[db], wSpan{start: s, end: e})
		}
	}
	for _, e := range b.evts {
		var c *cs
		if e.connID != "" {
			if c = conns[e.connID]; c == nil {
				c = &cs{stmts: map[uint32]string{}}
				conns[e.connID] = c
			}
		}
		if c != nil && e.op <= 2 && b.kind == Mongo && e.ok && c.user == "" && c.pending != "" {
			c.user, c.pending = c.pending, ""
		}
		switch e.op {
		case 3:
			if c == nil {
				continue
			}
			if !e.ok || (b.kind == Mongo && e.user == "") {
				c.user, c.pending = "", ""
				if b.kind == MySQL {
					c.db, c.inTx = "", false
				}
			} else {
				if e.user != "" {
					if e.done {
						c.user, c.pending = e.user, ""
					} else {
						c.user, c.pending = "", e.user
					}
					if b.kind == MySQL {
						c.inTx = false
					}
				}
				if e.db != "" {
					c.db = e.db
				}
			}
		case 4:
			if c != nil && e.ok && e.done && c.pending != "" {
				c.user, c.pending = c.pending, ""
			} else if c != nil && !e.ok {
				c.pending = ""
			}
		case 5:
			if c != nil && e.stmt == "" {
				delete(c.stmts, e.stmtID)
			} else if c != nil {
				c.stmts[e.stmtID] = e.stmt
			}
		case 6:
			if c != nil && e.setTx {
				c.inTx = e.inTx
			}
		case 2:
			if c != nil && !e.unkDB && e.db == "" && b.kind == MySQL {
				e.db = c.db
			}
			if c != nil && e.setTx {
				c.inTx = e.inTx
			}
			addW(e.db, e.ts, e.endTS)
		case 1:
			if e.ts.IsZero() || e.endTS.IsZero() {
				continue
			}
			if c != nil {
				if e.user == "" {
					e.user = c.user
				}
				if !e.unkDB && e.db == "" {
					e.db = c.db
				}
				if e.stmt == "" && e.stmtID != 0 {
					e.stmt = c.stmts[e.stmtID]
				}
				if c.inTx {
					continue
				}
			}
			if e.inTx || e.unkDB {
				continue
			}
			if b.kind == MySQL {
				fw := firstWordUpper(e.stmt)
				if isWithWrite(e.stmt) || strings.Contains("|CALL|INSERT|UPDATE|DELETE|REPLACE|", "|"+fw+"|") {
					addW(e.db, e.ts, e.endTS)
					continue
				}
				if (fw != "SELECT" && fw != "WITH") || isNonProofSQL(e.stmt) {
					continue
				}
			}
			if !e.hasQ {
				qh, ok := hashProofQuestion(DBUserProofQuestion{Kind: b.kind, Database: e.db, Statement: e.stmt, Params: e.params})
				if !ok {
					continue
				}
				e.qHash = qh
			}
			if e.user != "" && e.db != "" {
				groups[qg{e.qHash, e.db}] = append(groups[qg{e.qHash, e.db}], e)
			}
		}
	}
	b.evts = nil
	for _, sp := range byDB {
		var mx time.Time
		for i := range sp {
			if sp[i].end.After(mx) {
				mx = sp[i].end
			}
			sp[i].maxEnd = mx
		}
	}
	hasW := func(db string, lo, hi time.Time) bool {
		if lo.IsZero() || hi.IsZero() {
			return true
		}
		for _, k := range []string{db, ""} {
			if k == "" && db == "" {
				continue
			}
			if zeroDB[k] {
				return true
			}
			sp := byDB[k]
			if len(sp) == 0 {
				continue
			}
			if pos := sort.Search(len(sp), func(i int) bool { return sp[i].start.After(hi) }) - 1; pos >= 0 && !sp[pos].maxEnd.Before(lo) {
				return true
			}
		}
		return false
	}
	var proven map[dbProofKey]struct{}
	for g, rs := range groups {
		if len(rs) < 4 {
			continue
		}
		counts := map[string]int{}
		for _, r := range rs {
			counts[r.user]++
		}
		var users []string
		for u, n := range counts {
			if n >= 2 {
				users = append(users, u)
			}
		}
		if len(users) > dbProofMaxUsersPerQ {
			continue
		}
		sort.Strings(users)
		for i := 0; i < len(users); i++ {
			for j := i + 1; j < len(users); j++ {
				if hasAltProof(rs, g.db, users[i], users[j], hasW) {
					if proven == nil {
						proven = map[dbProofKey]struct{}{}
					}
					proven[dbProofKey{g.qHash, users[i], users[j]}] = struct{}{}
				}
			}
		}
	}
	return &DBUserViewProof{proven: proven}
}

func hasAltProof(rs []dbEvt, db, u1, u2 string, hasW func(string, time.Time, time.Time) bool) bool {
	var ans [2][32]byte
	var seen [2]bool
	var w [4]dbEvt
	var cEnd, lastTS, poisonTS time.Time
	var n int
	var cand, poisoned bool
	for _, r := range rs {
		idx := 0
		if r.user == u2 {
			idx = 1
		} else if r.user != u1 {
			continue
		}
		if r.ts.IsZero() || r.endTS.IsZero() {
			continue
		}
		if cand && hasW(db, cEnd, r.ts) {
			return true
		}
		if poisoned {
			if !hasW(db, poisonTS, r.ts) {
				lastTS = r.ts
				continue
			}
			poisoned, seen, cand, n = false, [2]bool{}, false, 0
		} else if !lastTS.IsZero() && hasW(db, lastTS, r.ts) {
			seen, cand, n = [2]bool{}, false, 0
		}
		lastTS = r.ts
		if seen[idx] && r.ans != ans[idx] {
			poisoned, poisonTS, seen, cand, n = true, r.ts, [2]bool{}, false, 0
			continue
		}
		ans[idx], seen[idx] = r.ans, true
		if seen[0] && seen[1] && ans[0] == ans[1] {
			poisoned, poisonTS, seen, cand, n = true, r.ts, [2]bool{}, false, 0
			continue
		}
		if cand {
			continue
		}
		if n == 0 {
			w[0], n = r, 1
		} else if n == 1 && r.user == w[0].user {
			if w[0].endTS.Before(r.ts) {
				w[0] = r
			}
		} else if r.user != w[n-1].user && w[n-1].endTS.Before(r.ts) {
			if n < 4 {
				w[n], n = r, n+1
			} else {
				w[0], w[1], w[2], w[3] = w[1], w[2], w[3], r
			}
			if n == 4 && !hasW(db, w[0].ts.Add(-dbProofWriteLeadWindow), w[3].endTS) {
				cand, cEnd = true, w[3].endTS
			}
		}
	}
	return cand
}

var nonProofSQLTokens = []string{
	"now(", "current_timestamp", "current_date", "current_time", "localtime", "localtimestamp",
	"clock_timestamp(", "statement_timestamp(", "transaction_timestamp(", "timeofday(",
	"sysdate", "curdate", "curtime", "utc_timestamp", "utc_date", "utc_time", "unix_timestamp",
	"random(", "rand(", "uuid(", "gen_random_uuid(", "nextval(", "currval(", "lastval(", "setval(",
	"current_user", "session_user", "system_user", "current_role", "current_schema", "current_setting(",
	"user(", "database(", "schema(", "last_insert_id(", "found_rows(", "connection_id(", "pg_backend_pid(", "inet_server_addr(", "inet_client_addr(",
	"version(", "pg_is_in_recovery", "pg_try_advisory", "pg_advisory", "@@",
	"has_table_privilege(", "has_schema_privilege(", "has_column_privilege(", "has_sequence_privilege(", "has_database_privilege(", "pg_has_role(",
	"information_schema", "pg_catalog", "performance_schema", "pg_stat_", "pg_settings", "pg_locks", "pg_prepared_xacts",
	"pg_tables", "pg_roles", "pg_user", "pg_class", "pg_namespace", "pg_proc", "pg_views", "pg_indexes", "pg_sequences",
	"mysql.", "sys.", "for update", "for share", "for no key update", "for key share", " into ",
}

func isNonProofSQL(sql string) bool {
	lo := strings.ToLower(strings.Join(strings.Fields(sql), " "))
	lo = strings.ReplaceAll(lo, " (", "(")
	for _, tok := range nonProofSQLTokens {
		if strings.Contains(lo, tok) {
			return true
		}
	}
	hasSlice := strings.Contains(lo, " limit ") || strings.Contains(lo, " offset ") || strings.Contains(lo, " fetch first ") || strings.Contains(lo, " fetch next ")
	return hasSlice && !strings.Contains(lo, " order by ")
}

func stripLeadingSQLComments(s string) string {
	for {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "--") {
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				s = s[i+1:]
				continue
			}
			return ""
		}
		if strings.HasPrefix(s, "/*") {
			if i := strings.Index(s[2:], "*/"); i >= 0 {
				s = s[i+4:]
				continue
			}
			return ""
		}
		return s
	}
}

func firstWordUpper(s string) string {
	if f := strings.Fields(stripLeadingSQLComments(s)); len(f) > 0 {
		return strings.ToUpper(strings.TrimRight(f[0], ";"))
	}
	return ""
}
func isWithWrite(sql string) bool {
	u := strings.ToUpper(stripLeadingSQLComments(sql))
	return firstWordUpper(u) == "WITH" && (strings.Contains(u, "INSERT") || strings.Contains(u, "UPDATE") || strings.Contains(u, "DELETE") || strings.Contains(u, "MERGE"))
}
func cleanUser(u string, noise []string) string {
	for _, n := range noise {
		if strings.EqualFold(n, "user") || strings.EqualFold(n, "authUser") {
			return ""
		}
	}
	u = strings.TrimSpace(u)
	up := strings.ToUpper(u)
	if u == "" || u == "***" || strings.HasPrefix(up, "[REDACTED") || strings.HasPrefix(up, "<REDACTED") {
		return ""
	}
	return u
}

func pgRowsHaveRaw(rows []PostgresV3Cells) bool {
	for _, r := range rows {
		for _, c := range r {
			switch c.Value.(type) {
			case PostgresV3CellRaw, *PostgresV3CellRaw:
				return true
			}
		}
	}
	return false
}

func hashAnswer(buf *bytes.Buffer, v any) [32]byte {
	ms := func(n int, row func(int)) [32]byte {
		d := make([][32]byte, n)
		for i := 0; i < n; i++ {
			buf.Reset()
			row(i)
			d[i] = sha256.Sum256(buf.Bytes())
		}
		sort.Slice(d, func(i, j int) bool { return bytes.Compare(d[i][:], d[j][:]) < 0 })
		h := sha256.New()
		h.Write([]byte(strconv.Itoa(n) + ":"))
		for i := range d {
			h.Write(d[i][:])
		}
		var out [32]byte
		copy(out[:], h.Sum(nil))
		return out
	}
	switch x := v.(type) {
	case []PostgresV3Cells:
		return ms(len(x), func(i int) {
			for _, c := range x[i] {
				writeCanon(buf, c.Value)
				buf.WriteByte(0)
			}
		})
	case []*mysql.TextRow:
		return ms(len(x), func(i int) {
			if x[i] == nil {
				return
			}
			for _, c := range x[i].Values {
				writeCanon(buf, c.Value)
				buf.WriteByte(0)
			}
		})
	case []*mysql.BinaryRow:
		return ms(len(x), func(i int) {
			if x[i] == nil {
				return
			}
			for _, c := range x[i].Values {
				writeCanon(buf, c.Value)
				buf.WriteByte(0)
			}
		})
	case map[string]any:
		ks := make([]string, 0, len(x))
		for k := range x {
			if !strings.Contains("|$clusterTime|operationTime|topologyVersion|electionId|clusterTime|localTime|waitedMS|$gleStats|lastCommittedOpTime|opTime|ok|", "|"+k+"|") {
				ks = append(ks, k)
			}
		}
		sort.Strings(ks)
		var out bytes.Buffer
		for _, k := range ks {
			out.WriteString(k)
			out.WriteByte('=')
			if k == "cursor" {
				if cm, _ := x[k].(map[string]any); cm != nil {
					if fb, ok := cm["firstBatch"].([]any); ok {
						h := ms(len(fb), func(i int) { writeCanon(buf, fb[i]) })
						out.Write(h[:])
						continue
					}
				}
			}
			if k == "values" {
				if vals, ok := x[k].([]any); ok {
					h := ms(len(vals), func(i int) { writeCanon(buf, vals[i]) })
					out.Write(h[:])
					continue
				}
			}
			writeCanon(&out, x[k])
			out.WriteByte(';')
		}
		return sha256.Sum256(out.Bytes())
	}
	return [32]byte{}
}

func writeCanon(buf *bytes.Buffer, v any) {
	switch x := v.(type) {
	case nil:
		buf.WriteString("N;")
	case time.Time, pgtype.Time, pgtype.Interval:
		buf.WriteString("DT;")
	case bool:
		if x {
			buf.WriteString("B:1")
		} else {
			buf.WriteString("B:0")
		}
	case pgtype.Numeric:
		buf.WriteString(canonNumeric(x))
	case *pgtype.Numeric:
		if x == nil {
			buf.WriteString("N;")
		} else {
			buf.WriteString(canonNumeric(*x))
		}
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		buf.WriteString("I:")
		_, _ = fmt.Fprint(buf, x)
	case float32:
		buf.WriteString("I:")
		buf.WriteString(strconv.FormatFloat(float64(x), 'g', 6, 32))
	case float64:
		buf.WriteString("I:")
		if !math.IsNaN(x) && !math.IsInf(x, 0) && math.Trunc(x) == x && x >= -1e15 && x <= 1e15 {
			buf.WriteString(strconv.FormatInt(int64(x), 10))
		} else {
			buf.WriteString(strconv.FormatFloat(x, 'g', -1, 64))
		}
	case []byte:
		writeCanon(buf, string(x))
	case string:
		t := strings.TrimSpace(x)
		if t == "t" || t == "true" || t == "TRUE" {
			buf.WriteString("B:1")
			return
		}
		if t == "f" || t == "false" || t == "FALSE" {
			buf.WriteString("B:0")
			return
		}
		if len(t) >= 10 && len(t) <= 40 && t[0] >= '0' && t[0] <= '9' {
			for _, l := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999", "2006-01-02 15:04:05", "2006-01-02"} {
				if _, err := time.Parse(l, t); err == nil {
					buf.WriteString("DT;")
					return
				}
			}
		}
		if norm, ok := normMySQLTimeString(t); ok {
			buf.WriteString("TM:")
			buf.WriteString(norm)
			return
		}
		if len(t) >= 2 && ((t[0] == '{' && t[len(t)-1] == '}') || (t[0] == '[' && t[len(t)-1] == ']')) {
			var jv any
			if json.Unmarshal([]byte(t), &jv) == nil {
				writeCanon(buf, jv)
				return
			}
		}
		if len(t) > 0 && len(t) <= 24 && (t[0] == '-' || (t[0] >= '0' && t[0] <= '9')) {
			if n, err := strconv.ParseInt(t, 10, 64); err == nil && t == strconv.FormatInt(n, 10) {
				buf.WriteString("I:")
				buf.WriteString(t)
				return
			}
			if strings.ContainsAny(t, ".eE") {
				if f, err := strconv.ParseFloat(t, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
					writeCanon(buf, f)
					return
				}
			}
		}
		buf.WriteString("S:")
		buf.WriteString(strconv.Itoa(len(x)))
		buf.WriteByte(':')
		buf.WriteString(x)
	case map[string]any:
		if len(x) == 1 {
			if x["$date"] != nil || x["$timestamp"] != nil {
				buf.WriteString("DT;")
				return
			}
			for _, nk := range []string{"$numberInt", "$numberLong", "$numberDouble"} {
				if s, ok := x[nk].(string); ok {
					writeCanon(buf, s)
					return
				}
			}
		}
		ks := make([]string, 0, len(x))
		for k := range x {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		buf.WriteByte('{')
		for _, k := range ks {
			buf.WriteString(k)
			buf.WriteByte('=')
			writeCanon(buf, x[k])
			buf.WriteByte(',')
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for _, e := range x {
			writeCanon(buf, e)
			buf.WriteByte(',')
		}
		buf.WriteByte(']')
	default:
		_, _ = fmt.Fprint(buf, v)
	}
}

func normMySQLTimeString(t string) (string, bool) {
	s := t
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	if strings.HasPrefix(s, "0 ") {
		s = strings.TrimSpace(s[2:])
	}
	if len(s) < 8 || len(s) > 20 || s[2] != ':' || s[5] != ':' {
		return "", false
	}
	for _, i := range []int{0, 1, 3, 4, 6, 7} {
		if s[i] < '0' || s[i] > '9' {
			return "", false
		}
	}
	rest := s[8:]
	if rest != "" {
		if rest[0] != '.' || len(rest) == 1 {
			return "", false
		}
		for i := 1; i < len(rest); i++ {
			if rest[i] < '0' || rest[i] > '9' {
				return "", false
			}
		}
		rest = strings.TrimRight(rest, "0")
		if rest == "." {
			rest = ""
		}
	}
	out := s[:8] + rest
	if neg {
		out = "-" + out
	}
	return out, true
}

func mongoReq(msg any) (map[string]any, string, string, bool) {
	switch m := msg.(type) {
	case *MongoOpMessage, MongoOpMessage:
		if doc, cmd := mongoDoc(msg); doc != nil {
			return doc, cmd, "", false
		}
		return nil, "", "", true
	case *MongoOpQuery:
		if m != nil {
			db, coll, _ := strings.Cut(m.FullCollectionName, ".")
			if coll == "$cmd" || strings.HasPrefix(coll, "$cmd.") {
				if doc, cmd := decodeJSON(m.Query); doc != nil {
					return doc, cmd, db, false
				}
				return nil, "", db, true
			}
		}
	case MongoOpQuery:
		return mongoReq(&m)
	case *MongoOpInsert, MongoOpInsert, *MongoOpUpdate, MongoOpUpdate, *MongoOpDelete, MongoOpDelete, *MongoOpCompressed, MongoOpCompressed, *MongoOpUnknown, MongoOpUnknown:
		return nil, "", "", true
	}
	return nil, "", "", false
}

func mongoDoc(msg any) (map[string]any, string) {
	if v, ok := msg.(MongoOpMessage); ok {
		msg = &v
	} else if v, ok := msg.(MongoOpReply); ok {
		msg = &v
	}
	if m, ok := msg.(*MongoOpMessage); ok && m != nil {
		for _, s := range m.Sections {
			i, j := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}')
			if i >= 0 && j > i && strings.HasPrefix(strings.TrimSpace(s), "{ SectionSingle") {
				if k := strings.IndexByte(s[i+1:], '{'); k >= 0 {
					i, j = i+1+k, strings.LastIndexByte(s[:j], '}')
				}
			}
			if i >= 0 && j > i {
				if doc, cmd := decodeJSON(s[i : j+1]); doc != nil {
					return doc, cmd
				}
			}
		}
	} else if m, ok := msg.(*MongoOpReply); ok && m != nil && m.ResponseFlags&(1<<1) == 0 && len(m.Documents) > 0 {
		return decodeJSON(m.Documents[0])
	}
	return nil, ""
}

func decodeJSON(raw string) (map[string]any, string) {
	var doc map[string]any
	if raw == "" || json.Unmarshal([]byte(raw), &doc) != nil || len(doc) == 0 {
		return nil, ""
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, ""
	}
	tok, _ := dec.Token()
	cmd, _ := tok.(string)
	return doc, cmd
}

func mongoNum(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case map[string]any:
		for _, k := range []string{"$numberInt", "$numberLong", "$numberDouble"} {
			if s, ok := n[k].(string); ok {
				if f, err := strconv.ParseFloat(s, 64); err == nil {
					return f
				}
			}
		}
	}
	return 0
}

func mongoAggHas(doc map[string]any, ops ...string) bool {
	arr, _ := doc["pipeline"].([]any)
	for _, st := range arr {
		if m, _ := st.(map[string]any); m != nil {
			for _, op := range ops {
				if m[op] != nil {
					return true
				}
			}
		}
	}
	return false
}

func mongoAggUnorderedOrClock(doc map[string]any) bool {
	arr, _ := doc["pipeline"].([]any)
	if raw, err := json.Marshal(arr); err == nil {
		s := string(raw)
		if strings.Contains(s, "$$NOW") || strings.Contains(s, "$$CLUSTER_TIME") {
			return true
		}
	}
	sorted := false
	for _, st := range arr {
		m, _ := st.(map[string]any)
		if m == nil {
			continue
		}
		if m["$sort"] != nil {
			sorted = true
		}
		if (m["$limit"] != nil || m["$skip"] != nil) && !sorted {
			return true
		}
	}
	return false
}

func scramUser(payload any, noise []string) string {
	b64, _ := payload.(string)
	if m, _ := payload.(map[string]any); m != nil {
		if bin, _ := m["$binary"].(map[string]any); bin != nil {
			b64, _ = bin["base64"].(string)
		} else {
			b64, _ = m["$binary"].(string)
		}
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return ""
	}
	for _, part := range strings.Split(string(raw), ",") {
		if strings.HasPrefix(part, "n=") {
			return cleanUser(strings.ReplaceAll(strings.ReplaceAll(part[2:], "=2C", ","), "=3D", "="), noise)
		}
	}
	return ""
}
