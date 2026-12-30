package generic

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type genericMaskedFallbackStubDB struct {
	integrations.MockMemDb
	fakes      *mocknoise.DeliveredFakes
	mocks      []*models.Mock
	session    []*models.Mock
	sessionErr error
	own        map[string]bool
	mapped     map[string]bool
	spent      map[string]bool
	notices    []models.UncertainAnswerNotice
}

func (d *genericMaskedFallbackStubDB) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	return d.fakes
}
func (d *genericMaskedFallbackStubDB) ExactMatchingArmed() bool      { return true }
func (d *genericMaskedFallbackStubDB) IsTestWindowActive() bool      { return true }
func (d *genericMaskedFallbackStubDB) IsOutsideTest() bool           { return false }
func (d *genericMaskedFallbackStubDB) OutsideTestView() (bool, bool) { return false, true }
func (d *genericMaskedFallbackStubDB) OwnedByOpenTest(m *models.Mock) bool {
	return m != nil && d.own[m.Name]
}
func (d *genericMaskedFallbackStubDB) MappedToOtherTest(name string) bool { return d.mapped[name] }
func (d *genericMaskedFallbackStubDB) Spent(m *models.Mock) bool          { return m != nil && d.spent[m.Name] }
func (d *genericMaskedFallbackStubDB) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return d.mocks, nil
}
func (d *genericMaskedFallbackStubDB) GetStartupMocks() ([]*models.Mock, error) {
	return nil, nil
}
func (d *genericMaskedFallbackStubDB) GetSessionScopedMocks() ([]*models.Mock, error) {
	if d.sessionErr != nil {
		return nil, d.sessionErr
	}
	return d.session, nil
}
func (d *genericMaskedFallbackStubDB) GetSessionMocks() ([]*models.Mock, error) {
	return d.session, nil
}
func (d *genericMaskedFallbackStubDB) unspentMocks() []*models.Mock {
	out := make([]*models.Mock, 0, len(d.mocks))
	for _, m := range d.mocks {
		if m != nil && !d.spent[m.Name] {
			out = append(out, m)
		}
	}
	return out
}
func (d *genericMaskedFallbackStubDB) GetFilteredMocksInWindow() ([]*models.Mock, error) {
	return d.unspentMocks(), nil
}
func (d *genericMaskedFallbackStubDB) GetFilteredMocks() ([]*models.Mock, error) {
	return d.unspentMocks(), nil
}
func (d *genericMaskedFallbackStubDB) GetUnFilteredMocks() ([]*models.Mock, error) {
	return nil, nil
}
func (d *genericMaskedFallbackStubDB) DeleteFilteredMock(m models.Mock) bool {
	if d.spent[m.Name] {
		return false
	}
	d.spent[m.Name] = true
	return true
}
func (d *genericMaskedFallbackStubDB) UpdateUnFilteredMock(old, _ *models.Mock) bool {
	if old == nil || d.spent[old.Name] {
		return false
	}
	d.spent[old.Name] = true
	return true
}
func (d *genericMaskedFallbackStubDB) RecordUncertainAnswer(n models.UncertainAnswerNotice) {
	d.notices = append(d.notices, n)
}

func mkTDSBatchPacket(sql string) []byte {
	u16 := utf16.Encode([]rune(sql))
	body := make([]byte, 4+len(u16)*2)
	binary.LittleEndian.PutUint32(body[:4], 4) // ALL_HEADERS total len = 4
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(body[4+i*2:], c)
	}
	pkt := make([]byte, 8+len(body))
	pkt[0] = 0x01 // SQL Batch
	pkt[1] = 0x01 // EOM
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	copy(pkt[8:], body)
	return pkt
}

func mkGenericMock(name string, reqBytes []byte, resp string) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.GENERIC,
		TestModeInfo: models.TestModeInfo{
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
		},
		Spec: models.MockSpec{
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: "utf-8", Data: string(reqBytes)}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: "utf-8", Data: resp}},
			}},
		},
	}
}

func TestGeneric_MaskedAnswer_CutValueMissingFieldsAndTDS(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+1-555-019-8841")

	mOwnJSON := mkGenericMock(
		"own-cluster-update",
		[]byte(`{"cluster_id":"c-1","status":"ready","capture_mode":"ebpf","daemonset_enabled":true,"phone_last4":"1234"}`),
		`{"ok":"own-cluster-update"}`,
	)
	mOtherJSON := mkGenericMock(
		"other-cluster-update",
		[]byte(`{"cluster_id":"c-other-9","status":"ready","capture_mode":"ebpf","daemonset_enabled":true,"phone_last4":"9999"}`),
		`{"ok":"other-cluster-update"}`,
	)
	mOwnTDS := mkGenericMock(
		"own-tds-otp",
		mkTDSBatchPacket("INSERT INTO otp_log(user_id, phone_last4) VALUES ('cust-1001', '1234')"),
		"TDS_OK_701",
	)
	mOwnTDSNull := mkGenericMock(
		"own-tds-null-upd",
		mkTDSBatchPacket("UPDATE cluster_cfg SET capture_mode='ebpf' WHERE id=101"),
		"TDS_NULL_OK_101",
	)
	mOtherTDSNull := mkGenericMock(
		"other-tds-null-upd",
		mkTDSBatchPacket("UPDATE cluster_cfg SET capture_mode='ebpf' WHERE id=999"),
		"TDS_NULL_OTHER_999",
	)

	db := &genericMaskedFallbackStubDB{
		fakes:  df,
		mocks:  []*models.Mock{mOwnJSON, mOtherJSON, mOwnTDS, mOwnTDSNull, mOtherTDSNull},
		own:    map[string]bool{"own-cluster-update": true, "own-tds-otp": true, "own-tds-null-upd": true},
		mapped: map[string]bool{"other-cluster-update": true, "other-tds-null-upd": true},
		spent:  map[string]bool{},
	}

	// 1. Foreign recorded cluster_id="c-other-9" MUST REFUSE.
	liveForeign := [][]byte{[]byte(`{"cluster_id":"c-other-9","status":"ready","phone_last4":"8841"}`)}
	if ok, _, err := tryGenericMaskedOwnFallback(context.Background(), zap.NewNop(), liveForeign, db); err != nil || ok {
		t.Fatalf("foreign cluster_id must refuse, got ok=%v err=%v", ok, err)
	}

	// 2. Own call with MISSING/CLEARED fields (capture_mode, daemonset_enabled
	// omitted) + cut phone_last4="8841" -> 1st SERVED, 2nd REFUSED, notice emitted.
	liveCleared := [][]byte{[]byte(`{"cluster_id":"c-1","status":"ready","phone_last4":"8841"}`)}
	ok1, resp1, err1 := tryGenericMaskedOwnFallback(context.Background(), zap.NewNop(), liveCleared, db)
	if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != `{"ok":"own-cluster-update"}` {
		t.Fatalf("first missing-fields call must serve own-cluster-update, got ok=%v resp=%+v err=%v", ok1, resp1, err1)
	}
	if len(db.notices) != 1 {
		t.Fatalf("expected 1 uncertain answer notice, got %d", len(db.notices))
	}
	if ok2, _, err2 := tryGenericMaskedOwnFallback(context.Background(), zap.NewNop(), liveCleared, db); err2 != nil || ok2 {
		t.Fatalf("second missing-fields call must refuse after own mock consumed, got ok=%v err=%v", ok2, err2)
	}

	// 3. SQL Server TDS SQL Batch with cut phone_last4="8841" -> 1st SERVED, 2nd REFUSED.
	liveTDS := [][]byte{mkTDSBatchPacket("INSERT INTO otp_log(user_id, phone_last4) VALUES ('cust-1001', '8841')")}
	okT1, respT1, errT1 := tryGenericMaskedOwnFallback(context.Background(), zap.NewNop(), liveTDS, db)
	if errT1 != nil || !okT1 || len(respT1) == 0 || respT1[0].Message[0].Data != "TDS_OK_701" {
		t.Fatalf("first TDS cut phone_last4 call must serve own-tds-otp, got ok=%v resp=%+v err=%v", okT1, respT1, errT1)
	}
	if okT2, _, errT2 := tryGenericMaskedOwnFallback(context.Background(), zap.NewNop(), liveTDS, db); errT2 != nil || okT2 {
		t.Fatalf("second TDS cut phone_last4 call must refuse, got ok=%v err=%v", okT2, errT2)
	}

	// 4. SQL Server TDS with SQL NULL before foreign id=999 MUST REFUSE (no
	// skeleton mismatch or lit.%d index shift), while own id=101 with SQL NULL
	// -> 1st SERVED, 2nd REFUSED.
	liveTDSNullForeign := [][]byte{mkTDSBatchPacket("UPDATE cluster_cfg SET capture_mode=NULL WHERE id=999")}
	if okF, _, errF := tryGenericMaskedOwnFallback(context.Background(), zap.NewNop(), liveTDSNullForeign, db); errF != nil || okF {
		t.Fatalf("TDS SQL NULL before foreign id=999 must refuse, got ok=%v err=%v", okF, errF)
	}
	liveTDSNullOwn := [][]byte{mkTDSBatchPacket("UPDATE cluster_cfg SET capture_mode=NULL WHERE id=101")}
	okN1, respN1, errN1 := tryGenericMaskedOwnFallback(context.Background(), zap.NewNop(), liveTDSNullOwn, db)
	if errN1 != nil || !okN1 || len(respN1) == 0 || respN1[0].Message[0].Data != "TDS_NULL_OK_101" {
		t.Fatalf("TDS SQL NULL before own id=101 call 1 must serve own-tds-null-upd, got ok=%v resp=%+v err=%v", okN1, respN1, errN1)
	}
	if okN2, _, errN2 := tryGenericMaskedOwnFallback(context.Background(), zap.NewNop(), liveTDSNullOwn, db); errN2 != nil || okN2 {
		t.Fatalf("TDS SQL NULL before own id=101 call 2 must refuse, got ok=%v err=%v", okN2, errN2)
	}
}

func mkTDSRPCParamNVarChar(name, v string) []byte {
	var b []byte
	nu := utf16.Encode([]rune(name))
	b = append(b, byte(len(nu)))
	for _, r := range nu {
		b = binary.LittleEndian.AppendUint16(b, r)
	}
	b = append(b, 0x00, 0xE7)
	vu := utf16.Encode([]rune(v))
	vBytes := make([]byte, len(vu)*2)
	for i, r := range vu {
		binary.LittleEndian.PutUint16(vBytes[i*2:], r)
	}
	b = binary.LittleEndian.AppendUint16(b, uint16(len(vBytes)))
	b = append(b, 0x09, 0x04, 0xD0, 0x00, 0x34)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(vBytes)))
	b = append(b, vBytes...)
	return b
}

func mkTDSRPCParamBigInt(name string, v int64) []byte {
	var b []byte
	nu := utf16.Encode([]rune(name))
	b = append(b, byte(len(nu)))
	for _, r := range nu {
		b = binary.LittleEndian.AppendUint16(b, r)
	}
	b = append(b, 0x00, 0x26, 0x08, 0x08) // INTNTYPE max=8 len=8
	b = binary.LittleEndian.AppendUint64(b, uint64(v))
	return b
}

func mkTDSRPCParamDateTime2(name string, ticks5 uint64, days3 uint32) []byte {
	var b []byte
	nu := utf16.Encode([]rune(name))
	b = append(b, byte(len(nu)))
	for _, r := range nu {
		b = binary.LittleEndian.AppendUint16(b, r)
	}
	b = append(b, 0x00, 0x2A, 0x07, 0x08) // DATETIME2TYPE scale=7 len=8 (5B time + 3B days)
	b = append(b,
		byte(ticks5), byte(ticks5>>8), byte(ticks5>>16), byte(ticks5>>24), byte(ticks5>>32),
		byte(days3), byte(days3>>8), byte(days3>>16),
	)
	return b
}

func mkTDSRPCParamBit(name string, v bool) []byte {
	var b []byte
	nu := utf16.Encode([]rune(name))
	b = append(b, byte(len(nu)))
	for _, r := range nu {
		b = binary.LittleEndian.AppendUint16(b, r)
	}
	val := byte(0)
	if v {
		val = 1
	}
	b = append(b, 0x00, 0x68, 0x01, 0x01, val) // BITNTYPE max=1 len=1
	return b
}

func mkTDSRPCParamNVarCharNull(name string) []byte {
	var b []byte
	nu := utf16.Encode([]rune(name))
	b = append(b, byte(len(nu)))
	for _, r := range nu {
		b = binary.LittleEndian.AppendUint16(b, r)
	}
	b = append(b, 0x00, 0xE7)
	b = binary.LittleEndian.AppendUint16(b, 4000)
	b = append(b, 0x09, 0x04, 0xD0, 0x00, 0x34)
	b = binary.LittleEndian.AppendUint16(b, 0xFFFF) // NULL
	return b
}

func mkTDSRPCParamNullType(name string) []byte {
	var b []byte
	nu := utf16.Encode([]rune(name))
	b = append(b, byte(len(nu)))
	for _, r := range nu {
		b = binary.LittleEndian.AppendUint16(b, r)
	}
	b = append(b, 0x00, 0x1F) // NULLTYPE
	return b
}

func mkTDSRPCParamNVarCharMaxPLP(name string, chunks ...string) []byte {
	var b []byte
	nu := utf16.Encode([]rune(name))
	b = append(b, byte(len(nu)))
	for _, r := range nu {
		b = binary.LittleEndian.AppendUint16(b, r)
	}
	b = append(b, 0x00, 0xE7)
	b = binary.LittleEndian.AppendUint16(b, 0xFFFF) // maxLen=0xFFFF => PLP (nvarchar(max))
	b = append(b, 0x09, 0x04, 0xD0, 0x00, 0x34)
	b = binary.LittleEndian.AppendUint64(b, 0xFFFFFFFFFFFFFFFE) // unknown PLP total length
	for _, c := range chunks {
		vu := utf16.Encode([]rune(c))
		vBytes := make([]byte, len(vu)*2)
		for i, r := range vu {
			binary.LittleEndian.PutUint16(vBytes[i*2:], r)
		}
		b = binary.LittleEndian.AppendUint32(b, uint32(len(vBytes)))
		b = append(b, vBytes...)
	}
	b = binary.LittleEndian.AppendUint32(b, 0) // PLP terminator
	return b
}

func mkTDSRPCParamGUID(name string, raw16 [16]byte) []byte {
	var b []byte
	nu := utf16.Encode([]rune(name))
	b = append(b, byte(len(nu)))
	for _, r := range nu {
		b = binary.LittleEndian.AppendUint16(b, r)
	}
	b = append(b, 0x00, 0x24, 0x10, 0x10) // GUIDTYPE max=16 len=16
	b = append(b, raw16[:]...)
	return b
}

func mkTDSRPCNamedProc(status byte, procName string, params ...[]byte) []byte {
	allHdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHdr[0:4], 22)
	binary.LittleEndian.PutUint32(allHdr[4:8], 18)
	binary.LittleEndian.PutUint16(allHdr[8:10], 2)
	binary.LittleEndian.PutUint32(allHdr[18:22], 1)

	var body []byte
	body = append(body, allHdr...)
	nu := utf16.Encode([]rune(procName))
	body = binary.LittleEndian.AppendUint16(body, uint16(len(nu)))
	for _, r := range nu {
		body = binary.LittleEndian.AppendUint16(body, r)
	}
	body = append(body, 0x00, 0x00) // OptionFlags
	for _, p := range params {
		body = append(body, p...)
	}
	return wrapTDSPackets(0x03, status, body, 4096)
}

func wrapTDSPackets(pktType, finalStatus byte, body []byte, maxPayload int) []byte {
	if maxPayload <= 0 || len(body) <= maxPayload {
		hdr := make([]byte, 8)
		hdr[0] = pktType
		hdr[1] = finalStatus
		binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(body)))
		hdr[6] = 1
		return append(hdr, body...)
	}
	var out []byte
	pktNum := byte(1)
	for off := 0; off < len(body); off += maxPayload {
		end := off + maxPayload
		st := finalStatus &^ 0x01
		if end >= len(body) {
			end = len(body)
			st = finalStatus | 0x01
		}
		chunk := body[off:end]
		hdr := make([]byte, 8)
		hdr[0] = pktType
		hdr[1] = st
		binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(chunk)))
		hdr[6] = pktNum
		out = append(out, hdr...)
		out = append(out, chunk...)
		pktNum++
	}
	return out
}

func mkTDSRPCSpExecuteSQL(status byte, stmt, decl string, params ...[]byte) []byte {
	allHdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHdr[0:4], 22)
	binary.LittleEndian.PutUint32(allHdr[4:8], 18)
	binary.LittleEndian.PutUint16(allHdr[8:10], 2)
	binary.LittleEndian.PutUint32(allHdr[18:22], 1)

	var body []byte
	body = append(body, allHdr...)
	body = append(body, 0xFF, 0xFF, 10, 0x00, 0x00, 0x00) // sp_executesql (procID 10)
	body = append(body, mkTDSRPCParamNVarChar("", stmt)...)
	if decl != "" || len(params) > 0 {
		body = append(body, mkTDSRPCParamNVarChar("", decl)...)
	}
	for _, p := range params {
		body = append(body, p...)
	}
	return wrapTDSPackets(0x03, status, body, 4096)
}

func TestGeneric_FuzzyMatchForTest_TDSRPC_MaskedCutValueAndPooledReset(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+1-555-019-8841")
	df.AddLiteral("fakealice@example.com")

	// 1. Cut digits + new datetime2: INSERT INTO notification(created_at, phone_last4, user_id) VALUES (@P0,@P1,@P2)
	const notifStmt = "INSERT INTO notification(created_at, phone_last4, user_id) VALUES (@P0,@P1,@P2)"
	const notifDecl = "@P0 datetime2,@P1 nvarchar(4000),@P2 bigint"
	mOwnNotif := mkGenericMock(
		"own-rpc-notif",
		mkTDSRPCSpExecuteSQL(0x01, notifStmt, notifDecl,
			mkTDSRPCParamDateTime2("@P0", 1000000000, 739970),
			mkTDSRPCParamNVarChar("@P1", "1234"),
			mkTDSRPCParamBigInt("@P2", 1001),
		),
		"RPC_NOTIF_OWN",
	)
	// Foreign user_id=1002 staged ONLY in session pool (outside per-test window).
	mOtherNotif := mkGenericMock(
		"other-rpc-notif",
		mkTDSRPCSpExecuteSQL(0x01, notifStmt, notifDecl,
			mkTDSRPCParamDateTime2("@P0", 1000000000, 739970),
			mkTDSRPCParamNVarChar("@P1", "9999"),
			mkTDSRPCParamBigInt("@P2", 1002),
		),
		"RPC_NOTIF_OTHER",
	)

	// 2. BIGINT before cut value (odd-length header before @P1).
	const bigIntFirstStmt = "INSERT INTO otp_audit(user_id, phone_last4) VALUES (@P0,@P1)"
	const bigIntFirstDecl = "@P0 bigint,@P1 nvarchar(4000)"
	mOwnBigIntFirst := mkGenericMock(
		"own-rpc-bigint-first",
		mkTDSRPCSpExecuteSQL(0x01, bigIntFirstStmt, bigIntFirstDecl,
			mkTDSRPCParamBigInt("@P0", 5001),
			mkTDSRPCParamNVarChar("@P1", "1234"),
		),
		"RPC_BIGINT_FIRST_OWN",
	)

	// 3. Letters-only cut value (username from masked email).
	const lettersStmt = "INSERT INTO user_alias(user_id, alias) VALUES (@P0,@P1)"
	const lettersDecl = "@P0 bigint,@P1 nvarchar(4000)"
	mOwnLetters := mkGenericMock(
		"own-rpc-letters",
		mkTDSRPCSpExecuteSQL(0x01, lettersStmt, lettersDecl,
			mkTDSRPCParamBigInt("@P0", 7001),
			mkTDSRPCParamNVarChar("@P1", "realalice"),
		),
		"RPC_LETTERS_OWN",
	)

	// 4. Unrelated statement to verify pooled reset bit 0x09 never shares shapes.
	const otherStmt = "INSERT INTO other_table(code) VALUES (@P0)"
	const otherDecl = "@P0 nvarchar(4000)"
	mOwnOtherStmt := mkGenericMock(
		"own-rpc-other-stmt",
		mkTDSRPCSpExecuteSQL(0x01, otherStmt, otherDecl,
			mkTDSRPCParamNVarChar("@P0", "alpha"),
		),
		"RPC_OTHER_STMT",
	)

	db := &genericMaskedFallbackStubDB{
		fakes:   df,
		mocks:   []*models.Mock{mOwnNotif, mOwnBigIntFirst, mOwnLetters, mOwnOtherStmt},
		session: []*models.Mock{mOtherNotif},
		own: map[string]bool{
			"own-rpc-notif":        true,
			"own-rpc-bigint-first": true,
			"own-rpc-letters":      true,
			"own-rpc-other-stmt":   true,
		},
		mapped: map[string]bool{"other-rpc-notif": true},
		spent:  map[string]bool{},
	}

	// Row A: Foreign user_id=1002 (only in session pool) MUST REFUSE.
	liveForeign := [][]byte{mkTDSRPCSpExecuteSQL(0x01, notifStmt, notifDecl,
		mkTDSRPCParamDateTime2("@P0", 2500000000, 739971),
		mkTDSRPCParamNVarChar("@P1", "8841"),
		mkTDSRPCParamBigInt("@P2", 1002),
	)}
	if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveForeign, db); err != nil || ok {
		t.Fatalf("TDS RPC foreign user_id=1002 must refuse, got ok=%v err=%v", ok, err)
	}

	// Row B: Own user_id=1001 + cut digits "8841" + new datetime2 (with pooled
	// reset status 0x09) -> 1st SERVED, 2nd REFUSED.
	liveNotif := [][]byte{mkTDSRPCSpExecuteSQL(0x09, notifStmt, notifDecl,
		mkTDSRPCParamDateTime2("@P0", 2500000000, 739971),
		mkTDSRPCParamNVarChar("@P1", "8841"),
		mkTDSRPCParamBigInt("@P2", 1001),
	)}
	ok1, resp1, err1 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveNotif, db)
	if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != "RPC_NOTIF_OWN" {
		t.Fatalf("TDS RPC cut digits + new datetime2 (0x09) call 1 must serve own-rpc-notif, got ok=%v resp=%+v err=%v", ok1, resp1, err1)
	}
	if ok2, _, err2 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveNotif, db); err2 != nil || ok2 {
		t.Fatalf("TDS RPC cut digits + new datetime2 call 2 must refuse, got ok=%v err=%v", ok2, err2)
	}

	// Row C: BIGINT before cut digits -> 1st SERVED, 2nd REFUSED.
	liveBigInt := [][]byte{mkTDSRPCSpExecuteSQL(0x01, bigIntFirstStmt, bigIntFirstDecl,
		mkTDSRPCParamBigInt("@P0", 5001),
		mkTDSRPCParamNVarChar("@P1", "8841"),
	)}
	okB1, respB1, errB1 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveBigInt, db)
	if errB1 != nil || !okB1 || len(respB1) == 0 || respB1[0].Message[0].Data != "RPC_BIGINT_FIRST_OWN" {
		t.Fatalf("TDS RPC bigint before cut digits call 1 must serve own-rpc-bigint-first, got ok=%v resp=%+v err=%v", okB1, respB1, errB1)
	}
	if okB2, _, errB2 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveBigInt, db); errB2 != nil || okB2 {
		t.Fatalf("TDS RPC bigint before cut digits call 2 must refuse, got ok=%v err=%v", okB2, errB2)
	}

	// Row D: Letters-only cut value -> 1st SERVED, 2nd REFUSED.
	liveLetters := [][]byte{mkTDSRPCSpExecuteSQL(0x01, lettersStmt, lettersDecl,
		mkTDSRPCParamBigInt("@P0", 7001),
		mkTDSRPCParamNVarChar("@P1", "fakealice"),
	)}
	okL1, respL1, errL1 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveLetters, db)
	if errL1 != nil || !okL1 || len(respL1) == 0 || respL1[0].Message[0].Data != "RPC_LETTERS_OWN" {
		t.Fatalf("TDS RPC letters-only cut value call 1 must serve own-rpc-letters, got ok=%v resp=%+v err=%v", okL1, respL1, errL1)
	}
	if okL2, _, errL2 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveLetters, db); errL2 != nil || okL2 {
		t.Fatalf("TDS RPC letters-only cut value call 2 must refuse, got ok=%v err=%v", okL2, errL2)
	}

	// Row E: Pooled reset bit 0x09 on a DIFFERENT statement must NOT share
	// shape with own-rpc-other-stmt (still unused).
	liveDiffStmt := [][]byte{mkTDSRPCSpExecuteSQL(0x09, "INSERT INTO completely_different(code) VALUES (@P0)", otherDecl,
		mkTDSRPCParamNVarChar("@P0", "beta"),
	)}
	if okD, _, errD := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveDiffStmt, db); errD != nil || okD {
		t.Fatalf("TDS RPC pooled 0x09 on different statement must refuse, got ok=%v err=%v", okD, errD)
	}
}

func TestGeneric_FuzzyMatchForTest_TDSRPC_ParameterShapeMatrix(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+1-555-019-8841")
	df.AddLiteral("fakealice@example.com")

	// Build 40-parameter SQL statement and declarations (@P0..@P39).
	var cols40, vals40, decls40 []string
	for i := 0; i < 40; i++ {
		cols40 = append(cols40, fmt.Sprintf("c%d", i))
		vals40 = append(vals40, fmt.Sprintf("@P%d", i))
		switch i {
		case 0, 39:
			decls40 = append(decls40, fmt.Sprintf("@P%d bigint", i))
		case 20:
			decls40 = append(decls40, fmt.Sprintf("@P%d datetime2", i))
		case 25:
			decls40 = append(decls40, fmt.Sprintf("@P%d nvarchar(max)", i))
		default:
			decls40 = append(decls40, fmt.Sprintf("@P%d nvarchar(4000)", i))
		}
	}
	stmt40 := fmt.Sprintf("INSERT INTO wide_events(%s) VALUES (%s)", strings.Join(cols40, ","), strings.Join(vals40, ","))
	decl40 := strings.Join(decls40, ",")
	mk40Params := func(ownerID int64, cutVal string, ticks uint64, days uint32, maxChunk string, withNull bool) [][]byte {
		params := make([][]byte, 0, 40)
		for i := 0; i < 40; i++ {
			name := fmt.Sprintf("@P%d", i)
			switch i {
			case 0:
				params = append(params, mkTDSRPCParamBigInt(name, 42))
			case 10:
				if withNull {
					params = append(params, mkTDSRPCParamNVarCharNull(name))
				} else {
					params = append(params, mkTDSRPCParamNVarChar(name, "opt-val"))
				}
			case 19:
				params = append(params, mkTDSRPCParamNVarChar(name, cutVal))
			case 20:
				params = append(params, mkTDSRPCParamDateTime2(name, ticks, days))
			case 25:
				params = append(params, mkTDSRPCParamNVarCharMaxPLP(name, "hello ", maxChunk, " ", cutVal))
			case 39:
				params = append(params, mkTDSRPCParamBigInt(name, ownerID))
			default:
				params = append(params, mkTDSRPCParamNVarChar(name, fmt.Sprintf("v%d", i)))
			}
		}
		return params
	}

	const nullStmt = "INSERT INTO opt_notes(note, phone_last4, user_id) VALUES (@P0,@P1,@P2)"
	const nullDecl = "@P0 nvarchar(4000),@P1 nvarchar(4000),@P2 bigint"
	const nullDiffDeclStmt = "INSERT INTO sms (tenant, last4, sent_at, verified) OUTPUT INSERTED.id VALUES (@p1,@p2,@p3,@p4)"
	const nullDiffDeclRec = "@p1 bigint,@p2 nvarchar(4000),@p3 datetime2,@p4 bit"
	const nullDiffDeclLive = "@p1 bigint,@p2 nvarchar(4000),@p3 datetime2,@p4 nvarchar(1)"
	const plpStmt = "INSERT INTO doc_audit(body, user_id) VALUES (@P0,@P1)"
	const plpDeclMax = "@P0 nvarchar(max),@P1 bigint"
	const plpDecl4000 = "@P0 nvarchar(4000),@P1 bigint"
	const zeroParamStmt = "INSERT INTO inline_audit(user_id, phone_last4) VALUES (1001, '1234')"
	const zeroParamStmtOther = "INSERT INTO inline_audit(user_id, phone_last4) VALUES (1002, '9999')"
	const zeroParamStmtLiveOwn = "INSERT INTO inline_audit(user_id, phone_last4) VALUES (1001, '8841')"
	const zeroParamStmtLiveForeign = "INSERT INTO inline_audit(user_id, phone_last4) VALUES (1002, '8841')"

	type tc struct {
		name        string
		ownMocks    []*models.Mock
		session     []*models.Mock
		liveForeign []byte
		liveOwn     []byte
		wantResp    string
	}

	cases := []tc{
		{
			name: "null_nvarchar_and_nulltype_preserve_slots",
			ownMocks: []*models.Mock{
				mkGenericMock("own-null", mkTDSRPCSpExecuteSQL(0x01, nullStmt, nullDecl,
					mkTDSRPCParamNVarChar("@P0", "recorded-note"),
					mkTDSRPCParamNVarChar("@P1", "1234"),
					mkTDSRPCParamBigInt("@P2", 2001),
				), "RPC_NULL_OWN"),
			},
			session: []*models.Mock{
				mkGenericMock("other-null", mkTDSRPCSpExecuteSQL(0x01, nullStmt, nullDecl,
					mkTDSRPCParamNVarChar("@P0", "other-note"),
					mkTDSRPCParamNVarChar("@P1", "9999"),
					mkTDSRPCParamBigInt("@P2", 2002),
				), "RPC_NULL_OTHER"),
			},
			liveForeign: mkTDSRPCSpExecuteSQL(0x01, nullStmt, nullDecl,
				mkTDSRPCParamNullType("@P0"),
				mkTDSRPCParamNVarChar("@P1", "8841"),
				mkTDSRPCParamBigInt("@P2", 2002),
			),
			liveOwn: mkTDSRPCSpExecuteSQL(0x01, nullStmt, nullDecl,
				mkTDSRPCParamNVarCharNull("@P0"),
				mkTDSRPCParamNVarChar("@P1", "8841"),
				mkTDSRPCParamBigInt("@P2", 2001),
			),
			wantResp: "RPC_NULL_OWN",
		},
		{
			name: "null_declared_different_sql_type_than_recorded",
			ownMocks: []*models.Mock{
				mkGenericMock("own-null-diff-decl", mkTDSRPCSpExecuteSQL(0x01, nullDiffDeclStmt, nullDiffDeclRec,
					mkTDSRPCParamBigInt("@p1", 9007199254740993),
					mkTDSRPCParamNVarChar("@p2", "1234"),
					mkTDSRPCParamDateTime2("@p3", 1000000000, 739970),
					mkTDSRPCParamBit("@p4", true),
				), "RPC_NULL_DIFF_DECL_OWN"),
			},
			session: []*models.Mock{
				mkGenericMock("other-null-diff-decl", mkTDSRPCSpExecuteSQL(0x01, nullDiffDeclStmt, nullDiffDeclRec,
					mkTDSRPCParamBigInt("@p1", 9007199254740994),
					mkTDSRPCParamNVarChar("@p2", "9999"),
					mkTDSRPCParamDateTime2("@p3", 1000000000, 739970),
					mkTDSRPCParamBit("@p4", true),
				), "RPC_NULL_DIFF_DECL_OTHER"),
			},
			liveForeign: mkTDSRPCSpExecuteSQL(0x01, nullDiffDeclStmt, nullDiffDeclLive,
				mkTDSRPCParamBigInt("@p1", 9007199254740994),
				mkTDSRPCParamNVarChar("@p2", "8841"),
				mkTDSRPCParamDateTime2("@p3", 2500000000, 739971),
				mkTDSRPCParamNVarCharNull("@p4"),
			),
			liveOwn: mkTDSRPCSpExecuteSQL(0x09, nullDiffDeclStmt, nullDiffDeclLive,
				mkTDSRPCParamBigInt("@p1", 9007199254740993),
				mkTDSRPCParamNVarChar("@p2", "8841"),
				mkTDSRPCParamDateTime2("@p3", 2500000000, 739971),
				mkTDSRPCParamNVarCharNull("@p4"),
			),
			wantResp: "RPC_NULL_DIFF_DECL_OWN",
		},
		{
			name: "nvarchar_max_plp_chunked",
			ownMocks: []*models.Mock{
				mkGenericMock("own-plp", mkTDSRPCSpExecuteSQL(0x01, plpStmt, plpDecl4000,
					mkTDSRPCParamNVarChar("@P0", "hello realalice"),
					mkTDSRPCParamBigInt("@P1", 3001),
				), "RPC_PLP_OWN"),
			},
			session: []*models.Mock{
				mkGenericMock("other-plp", mkTDSRPCSpExecuteSQL(0x01, plpStmt, plpDeclMax,
					mkTDSRPCParamNVarCharMaxPLP("@P0", "hello ", "other"),
					mkTDSRPCParamBigInt("@P1", 3002),
				), "RPC_PLP_OTHER"),
			},
			liveForeign: mkTDSRPCSpExecuteSQL(0x01, plpStmt, plpDeclMax,
				mkTDSRPCParamNVarCharMaxPLP("@P0", "hello ", "fakealice", " ", "8841"),
				mkTDSRPCParamBigInt("@P1", 3002),
			),
			liveOwn: mkTDSRPCSpExecuteSQL(0x09, plpStmt, plpDeclMax,
				mkTDSRPCParamNVarCharMaxPLP("@P0", "hello ", "fakealice", " ", "8841"),
				mkTDSRPCParamBigInt("@P1", 3001),
			),
			wantResp: "RPC_PLP_OWN",
		},
		{
			name: "zero_bound_params_sp_executesql_inline_literals",
			ownMocks: []*models.Mock{
				mkGenericMock("own-zero-sql", mkTDSRPCSpExecuteSQL(0x01, zeroParamStmt, ""), "RPC_ZERO_SQL_OWN"),
			},
			session: []*models.Mock{
				mkGenericMock("other-zero-sql", mkTDSRPCSpExecuteSQL(0x01, zeroParamStmtOther, ""), "RPC_ZERO_SQL_OTHER"),
			},
			liveForeign: mkTDSRPCSpExecuteSQL(0x01, zeroParamStmtLiveForeign, ""),
			liveOwn:     mkTDSRPCSpExecuteSQL(0x01, zeroParamStmtLiveOwn, ""),
			wantResp:    "RPC_ZERO_SQL_OWN",
		},
		{
			name: "zero_params_named_proc",
			ownMocks: []*models.Mock{
				mkGenericMock("own-zero-proc", mkTDSRPCNamedProc(0x01, "dbo.record_heartbeat"), "RPC_ZERO_PROC_OWN"),
			},
			liveOwn:  mkTDSRPCNamedProc(0x09, "dbo.record_heartbeat"),
			wantResp: "RPC_ZERO_PROC_OWN",
		},
		{
			name: "forty_params_cut_value_datetime2_null_and_plp",
			ownMocks: []*models.Mock{
				mkGenericMock("own-40", mkTDSRPCSpExecuteSQL(0x01, stmt40, decl40,
					mk40Params(4001, "1234", 1000000000, 739970, "realalice", false)...,
				), "RPC_40_OWN"),
			},
			session: []*models.Mock{
				mkGenericMock("other-40", mkTDSRPCSpExecuteSQL(0x01, stmt40, decl40,
					mk40Params(4002, "9999", 1000000000, 739970, "otheruser", false)...,
				), "RPC_40_OTHER"),
			},
			liveForeign: mkTDSRPCSpExecuteSQL(0x01, stmt40, decl40,
				mk40Params(4002, "8841", 3000000000, 739972, "fakealice", true)...,
			),
			liveOwn: mkTDSRPCSpExecuteSQL(0x09, stmt40, decl40,
				mk40Params(4001, "8841", 3000000000, 739972, "fakealice", true)...,
			),
			wantResp: "RPC_40_OWN",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ownMap := make(map[string]bool, len(c.ownMocks))
			for _, m := range c.ownMocks {
				ownMap[m.Name] = true
			}
			mapped := make(map[string]bool, len(c.session))
			for _, m := range c.session {
				mapped[m.Name] = true
			}
			db := &genericMaskedFallbackStubDB{
				fakes:   df,
				mocks:   c.ownMocks,
				session: c.session,
				own:     ownMap,
				mapped:  mapped,
				spent:   map[string]bool{},
			}
			if len(c.liveForeign) > 0 {
				if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{c.liveForeign}, db); err != nil || ok {
					t.Fatalf("%s: foreign ID must refuse, got ok=%v err=%v", c.name, ok, err)
				}
			}
			ok1, resp1, err1 := FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{c.liveOwn}, db)
			if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != c.wantResp {
				t.Fatalf("%s: call 1 must serve %s, got ok=%v resp=%+v err=%v", c.name, c.wantResp, ok1, resp1, err1)
			}
			if ok2, _, err2 := FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{c.liveOwn}, db); err2 != nil || ok2 {
				t.Fatalf("%s: call 2 past own recording must refuse, got ok=%v err=%v", c.name, ok2, err2)
			}
		})
	}
}

func TestGeneric_FuzzyMatchForTest_TDSRPC_InsertOrderRepeatAndFreshUUID(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+1-555-019-8841")

	const insStmt = "INSERT INTO delivery_log(req_id, phone_last4, created_at, user_id) VALUES (@P0,@P1,@P2,@P3)"
	const insDecl = "@P0 uniqueidentifier,@P1 nvarchar(4000),@P2 datetime2,@P3 bigint"

	recUUID1 := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 1}
	recUUID2 := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 2}
	liveUUID1 := [16]byte{9, 9, 9, 9, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 11}
	liveUUID2 := [16]byte{9, 9, 9, 9, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 22}

	// Subcase 1: Same masked INSERT sent twice -> serves 1st then 2nd own
	// recording in recorded order; 3rd call (one too many) refuses; foreign
	// user_id refuses before consuming own recordings.
	t.Run("same_masked_insert_twice_in_recorded_order", func(t *testing.T) {
		m1 := mkGenericMock("own-ins-1", mkTDSRPCSpExecuteSQL(0x01, insStmt, insDecl,
			mkTDSRPCParamGUID("@P0", recUUID1),
			mkTDSRPCParamNVarChar("@P1", "1234"),
			mkTDSRPCParamDateTime2("@P2", 1000000000, 739970),
			mkTDSRPCParamBigInt("@P3", 8001),
		), "INS_RESP_1")
		m2 := mkGenericMock("own-ins-2", mkTDSRPCSpExecuteSQL(0x01, insStmt, insDecl,
			mkTDSRPCParamGUID("@P0", recUUID2),
			mkTDSRPCParamNVarChar("@P1", "5678"),
			mkTDSRPCParamDateTime2("@P2", 1000000500, 739970),
			mkTDSRPCParamBigInt("@P3", 8001),
		), "INS_RESP_2")
		mForeign := mkGenericMock("other-ins", mkTDSRPCSpExecuteSQL(0x01, insStmt, insDecl,
			mkTDSRPCParamGUID("@P0", recUUID1),
			mkTDSRPCParamNVarChar("@P1", "9999"),
			mkTDSRPCParamDateTime2("@P2", 1000000000, 739970),
			mkTDSRPCParamBigInt("@P3", 8002),
		), "INS_RESP_OTHER")

		db := &genericMaskedFallbackStubDB{
			fakes:   df,
			mocks:   []*models.Mock{m1, m2},
			session: []*models.Mock{mForeign},
			own:     map[string]bool{"own-ins-1": true, "own-ins-2": true},
			mapped:  map[string]bool{"other-ins": true},
			spent:   map[string]bool{},
		}

		foreignCall := [][]byte{mkTDSRPCSpExecuteSQL(0x01, insStmt, insDecl,
			mkTDSRPCParamGUID("@P0", liveUUID1),
			mkTDSRPCParamNVarChar("@P1", "8841"),
			mkTDSRPCParamDateTime2("@P2", 2500000000, 739971),
			mkTDSRPCParamBigInt("@P3", 8002),
		)}
		if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), foreignCall, db); err != nil || ok {
			t.Fatalf("foreign user_id must refuse, got ok=%v err=%v", ok, err)
		}

		sameLive := [][]byte{mkTDSRPCSpExecuteSQL(0x01, insStmt, insDecl,
			mkTDSRPCParamGUID("@P0", liveUUID1),
			mkTDSRPCParamNVarChar("@P1", "8841"),
			mkTDSRPCParamDateTime2("@P2", 2500000000, 739971),
			mkTDSRPCParamBigInt("@P3", 8001),
		)}
		ok1, resp1, err1 := FuzzyMatchForTest(context.Background(), zap.NewNop(), sameLive, db)
		if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != "INS_RESP_1" {
			t.Fatalf("write 1 must serve INS_RESP_1, got ok=%v resp=%+v err=%v", ok1, resp1, err1)
		}
		ok2, resp2, err2 := FuzzyMatchForTest(context.Background(), zap.NewNop(), sameLive, db)
		if err2 != nil || !ok2 || len(resp2) == 0 || resp2[0].Message[0].Data != "INS_RESP_2" {
			t.Fatalf("write 2 must serve INS_RESP_2 in order, got ok=%v resp=%+v err=%v", ok2, resp2, err2)
		}
		if ok3, _, err3 := FuzzyMatchForTest(context.Background(), zap.NewNop(), sameLive, db); err3 != nil || ok3 {
			t.Fatalf("write 3 (one too many) must refuse, got ok=%v err=%v", ok3, err3)
		}
	})

	// Subcase 2: Two INSERTs each carrying a brand-new UUID -> 1st gets 1st,
	// 2nd gets 2nd, 3rd refuses.
	t.Run("two_inserts_with_new_uuid_each_in_order", func(t *testing.T) {
		m1 := mkGenericMock("own-uuid-1", mkTDSRPCSpExecuteSQL(0x01, insStmt, insDecl,
			mkTDSRPCParamGUID("@P0", recUUID1),
			mkTDSRPCParamNVarChar("@P1", "1234"),
			mkTDSRPCParamDateTime2("@P2", 1000000000, 739970),
			mkTDSRPCParamBigInt("@P3", 9001),
		), "UUID_RESP_1")
		m2 := mkGenericMock("own-uuid-2", mkTDSRPCSpExecuteSQL(0x01, insStmt, insDecl,
			mkTDSRPCParamGUID("@P0", recUUID2),
			mkTDSRPCParamNVarChar("@P1", "1234"),
			mkTDSRPCParamDateTime2("@P2", 1000000500, 739970),
			mkTDSRPCParamBigInt("@P3", 9001),
		), "UUID_RESP_2")

		db := &genericMaskedFallbackStubDB{
			fakes: df,
			mocks: []*models.Mock{m1, m2},
			own:   map[string]bool{"own-uuid-1": true, "own-uuid-2": true},
			spent: map[string]bool{},
		}

		live1 := [][]byte{mkTDSRPCSpExecuteSQL(0x09, insStmt, insDecl,
			mkTDSRPCParamGUID("@P0", liveUUID1),
			mkTDSRPCParamNVarChar("@P1", "8841"),
			mkTDSRPCParamDateTime2("@P2", 2500000000, 739971),
			mkTDSRPCParamBigInt("@P3", 9001),
		)}
		live2 := [][]byte{mkTDSRPCSpExecuteSQL(0x01, insStmt, insDecl,
			mkTDSRPCParamGUID("@P0", liveUUID2),
			mkTDSRPCParamNVarChar("@P1", "8841"),
			mkTDSRPCParamDateTime2("@P2", 2500000900, 739971),
			mkTDSRPCParamBigInt("@P3", 9001),
		)}
		ok1, resp1, err1 := FuzzyMatchForTest(context.Background(), zap.NewNop(), live1, db)
		if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != "UUID_RESP_1" {
			t.Fatalf("new-UUID write 1 must serve UUID_RESP_1, got ok=%v resp=%+v err=%v", ok1, resp1, err1)
		}
		ok2, resp2, err2 := FuzzyMatchForTest(context.Background(), zap.NewNop(), live2, db)
		if err2 != nil || !ok2 || len(resp2) == 0 || resp2[0].Message[0].Data != "UUID_RESP_2" {
			t.Fatalf("new-UUID write 2 must serve UUID_RESP_2, got ok=%v resp=%+v err=%v", ok2, resp2, err2)
		}
		if ok3, _, err3 := FuzzyMatchForTest(context.Background(), zap.NewNop(), live2, db); err3 != nil || ok3 {
			t.Fatalf("new-UUID write 3 (one too many) must refuse, got ok=%v err=%v", ok3, err3)
		}
	})

	// Subcase 3: Malformed / unparseable TDS RPC 0x03 fails closed (never
	// matches a wildcard bucket).
	t.Run("unparseable_tds_rpc_fails_closed", func(t *testing.T) {
		badRec := wrapTDSPackets(0x03, 0x01, []byte{0x04, 0x00, 0x00, 0x00, 0xFF, 0xFF, 0x0A, 0x00, 0x00, 0x00, 0x00, 0x00, 0xAA}, 4096)
		badLive := wrapTDSPackets(0x03, 0x01, []byte{0x04, 0x00, 0x00, 0x00, 0xFF, 0xFF, 0x0A, 0x00, 0x00, 0x00, 0x00, 0x00, 0xBB}, 4096)
		mBad := mkGenericMock("own-bad-rpc", badRec, "BAD_RPC_RESP")
		db := &genericMaskedFallbackStubDB{
			fakes: df,
			mocks: []*models.Mock{mBad},
			own:   map[string]bool{"own-bad-rpc": true},
			spent: map[string]bool{},
		}
		if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{badLive}, db); err != nil || ok {
			t.Fatalf("unparseable TDS RPC must fail closed, got ok=%v err=%v", ok, err)
		}
	})
}

func mkTDSRPCSpExecute(status byte, handle int32, params ...[]byte) []byte {
	allHdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHdr[0:4], 22)
	binary.LittleEndian.PutUint32(allHdr[4:8], 18)
	binary.LittleEndian.PutUint16(allHdr[8:10], 2)
	binary.LittleEndian.PutUint32(allHdr[18:22], 1)

	var body []byte
	body = append(body, allHdr...)
	body = append(body, 0xFF, 0xFF, 12, 0x00, 0x00, 0x00) // sp_execute (procID 12)
	// handle parameter: INT4TYPE (0x38)
	body = append(body, 0x00, 0x00, 0x38)
	body = binary.LittleEndian.AppendUint32(body, uint32(handle))
	for _, p := range params {
		body = append(body, p...)
	}
	return wrapTDSPackets(0x03, status, body, 4096)
}

type genericRecordedSetStubDB struct {
	*genericMaskedFallbackStubDB
	epoch       uint64
	recordedSet []*models.Mock
	rangeWhole  bool
	rangeErr    error
	loadErrAt   string
	loadCount   atomic.Int64

	keepMu    sync.Mutex
	kept      map[any]any
	restagers []func()
}

func (d *genericRecordedSetStubDB) StagingEpoch() uint64 { return d.epoch }

func (d *genericRecordedSetStubDB) Keep(slot any, mk func() any) (any, bool) {
	d.keepMu.Lock()
	defer d.keepMu.Unlock()
	if d.kept == nil {
		d.kept = make(map[any]any)
	}
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := mk()
	d.kept[slot] = v
	return v, true
}

func (d *genericRecordedSetStubDB) WhenRestaged(_ any, release func()) {
	d.keepMu.Lock()
	d.restagers = append(d.restagers, release)
	d.keepMu.Unlock()
}

func (d *genericRecordedSetStubDB) fireRestage(nextEpoch uint64) {
	d.epoch = nextEpoch
	d.keepMu.Lock()
	cbs := append([]func(){}, d.restagers...)
	d.restagers = nil
	d.keepMu.Unlock()
	for _, cb := range cbs {
		cb()
	}
}

func (d *genericRecordedSetStubDB) RangeRecordedSetRequestsOnly(
	_ integrations.MockMemDb,
	kind models.Kind,
	visit func(name string, load func() (*models.Mock, error)) bool,
) (bool, error) {
	if d.rangeErr != nil {
		return false, d.rangeErr
	}
	if !d.rangeWhole {
		return false, nil
	}
	for _, m := range d.recordedSet {
		if m == nil || m.Kind != kind {
			continue
		}
		mockCopy := m
		cont := visit(mockCopy.Name, func() (*models.Mock, error) {
			d.loadCount.Add(1)
			if d.loadErrAt != "" && mockCopy.Name == d.loadErrAt {
				return nil, errors.New("disk read failed")
			}
			return mockCopy, nil
		})
		if !cont {
			break
		}
	}
	return true, nil
}

func TestGeneric_FuzzyMatchForTest_TDSRPC_ReviewGuardsAndCaching(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+1-555-019-8841")

	const stmt = "INSERT INTO sms (tenant, last4, sent_at) OUTPUT INSERTED.id VALUES (@p1,@p2,@p3)"
	const decl = "@p1 bigint,@p2 nvarchar(4000),@p3 datetime2"

	// 1. Fail-closed on recorded-set errors (load error, range error, !whole,
	// and GetSessionScopedMocks error) -- never serve on an incomplete guard.
	t.Run("recorded_set_and_session_errors_fail_closed", func(t *testing.T) {
		mkCase := func(rangeWhole bool, rangeErr error, loadErrAt string) *genericRecordedSetStubDB {
			mOwn := mkGenericMock("own-err", mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
				mkTDSRPCParamBigInt("@p1", 9007199254740993),
				mkTDSRPCParamNVarChar("@p2", "1234"),
				mkTDSRPCParamDateTime2("@p3", 1000000000, 739970),
			), "OWN_ERR_RESP")
			mForeign := mkGenericMock("foreign-err", mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
				mkTDSRPCParamBigInt("@p1", 9007199254740994),
				mkTDSRPCParamNVarChar("@p2", "9999"),
				mkTDSRPCParamDateTime2("@p3", 1000000000, 739970),
			), "FOREIGN_ERR_RESP")
			return &genericRecordedSetStubDB{
				genericMaskedFallbackStubDB: &genericMaskedFallbackStubDB{
					fakes: df,
					mocks: []*models.Mock{mOwn},
					own:   map[string]bool{"own-err": true},
					spent: map[string]bool{},
				},
				epoch:       1,
				recordedSet: []*models.Mock{mOwn, mForeign},
				rangeWhole:  rangeWhole,
				rangeErr:    rangeErr,
				loadErrAt:   loadErrAt,
			}
		}

		liveOwn := [][]byte{mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 9007199254740993),
			mkTDSRPCParamNVarChar("@p2", "8841"),
			mkTDSRPCParamDateTime2("@p3", 2500000000, 739971),
		)}

		// load() error on foreign mock must fail closed (also on subsequent retry).
		dbLoadErr := mkCase(true, nil, "foreign-err")
		if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, dbLoadErr); err != nil || ok {
			t.Fatalf("load() error must fail closed, got ok=%v err=%v", ok, err)
		}
		if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, dbLoadErr); err != nil || ok {
			t.Fatalf("cached failedKey must stay fail-closed, got ok=%v err=%v", ok, err)
		}

		// RangeRecordedSet error must fail closed.
		dbRangeErr := mkCase(true, errors.New("range boom"), "")
		if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, dbRangeErr); err != nil || ok {
			t.Fatalf("RangeRecordedSet error must fail closed, got ok=%v err=%v", ok, err)
		}

		// Restaged epoch (!KeptGeneration) with !whole must fail closed.
		dbRestaged := mkCase(false, nil, "")
		dbRestaged.epoch = integrations.RestagedGeneration
		if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, dbRestaged); err != nil || ok {
			t.Fatalf("restaged epoch (!KeptGeneration) must fail closed, got ok=%v err=%v", ok, err)
		}

		// In-memory MockManager (implements RecordedSetRequestsOnlyRanger but
		// returns whole=false, err=nil when src==nil) must fall back to
		// startup+session+filtered: foreign session ID refuses, own ID serves once.
		mOwnInMem := mkGenericMock("own-inmem", mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 9007199254740993),
			mkTDSRPCParamNVarChar("@p2", "1234"),
			mkTDSRPCParamDateTime2("@p3", 1000000000, 739970),
		), "OWN_INMEM_RESP")
		mForeignInMem := mkGenericMock("foreign-inmem", mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 9007199254740994),
			mkTDSRPCParamNVarChar("@p2", "9999"),
			mkTDSRPCParamDateTime2("@p3", 1000000000, 739970),
		), "FOREIGN_INMEM_RESP")
		dbInMem := &genericRecordedSetStubDB{
			genericMaskedFallbackStubDB: &genericMaskedFallbackStubDB{
				fakes:   df,
				mocks:   []*models.Mock{mOwnInMem},
				session: []*models.Mock{mForeignInMem},
				own:     map[string]bool{"own-inmem": true},
				mapped:  map[string]bool{"foreign-inmem": true},
				spent:   map[string]bool{},
			},
			epoch:      1,
			rangeWhole: false,
		}
		liveForeignInMem := [][]byte{mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 9007199254740994),
			mkTDSRPCParamNVarChar("@p2", "8841"),
			mkTDSRPCParamDateTime2("@p3", 2500000000, 739971),
		)}
		if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveForeignInMem, dbInMem); err != nil || ok {
			t.Fatalf("in-memory MockManager (whole=false, err=nil) must refuse foreign session ID, got ok=%v err=%v", ok, err)
		}
		okIM1, respIM1, errIM1 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, dbInMem)
		if errIM1 != nil || !okIM1 || len(respIM1) == 0 || respIM1[0].Message[0].Data != "OWN_INMEM_RESP" {
			t.Fatalf("in-memory MockManager (whole=false, err=nil) call 1 must serve OWN_INMEM_RESP, got ok=%v resp=%+v err=%v", okIM1, respIM1, errIM1)
		}
		if okIM2, _, errIM2 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, dbInMem); errIM2 != nil || okIM2 {
			t.Fatalf("in-memory MockManager (whole=false, err=nil) call 2 must refuse, got ok=%v err=%v", okIM2, errIM2)
		}

		// GetSessionScopedMocks error on in-memory store must fail closed.
		mOwnMem := mkGenericMock("own-mem-err", mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 9007199254740993),
			mkTDSRPCParamNVarChar("@p2", "1234"),
			mkTDSRPCParamDateTime2("@p3", 1000000000, 739970),
		), "OWN_MEM_ERR")
		dbSesErr := &genericMaskedFallbackStubDB{
			fakes:      df,
			mocks:      []*models.Mock{mOwnMem},
			sessionErr: errors.New("session read error"),
			own:        map[string]bool{"own-mem-err": true},
			spent:      map[string]bool{},
		}
		if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, dbSesErr); err != nil || ok {
			t.Fatalf("GetSessionScopedMocks error must fail closed, got ok=%v err=%v", ok, err)
		}
	})

	// 2. Singleflight epoch cache: staged recorded-set mocks are loaded ONCE
	// per StagingEpoch across repeated calls, and rebuilt cleanly after restage.
	t.Run("recorded_set_loaded_once_per_staging_epoch", func(t *testing.T) {
		mOwn1 := mkGenericMock("own-cache-1", mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 9007199254740993),
			mkTDSRPCParamNVarChar("@p2", "1234"),
			mkTDSRPCParamDateTime2("@p3", 1000000000, 739970),
		), "CACHE_RESP_1")
		mOwn2 := mkGenericMock("own-cache-2", mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 9007199254740993),
			mkTDSRPCParamNVarChar("@p2", "5678"),
			mkTDSRPCParamDateTime2("@p3", 1000000500, 739970),
		), "CACHE_RESP_2")
		mOther := mkGenericMock("other-cache", mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 9007199254740994),
			mkTDSRPCParamNVarChar("@p2", "9999"),
			mkTDSRPCParamDateTime2("@p3", 1000000000, 739970),
		), "CACHE_RESP_OTHER")

		db := &genericRecordedSetStubDB{
			genericMaskedFallbackStubDB: &genericMaskedFallbackStubDB{
				fakes: df,
				mocks: []*models.Mock{mOwn1, mOwn2},
				own:   map[string]bool{"own-cache-1": true, "own-cache-2": true},
				spent: map[string]bool{},
			},
			epoch:       1,
			recordedSet: []*models.Mock{mOwn1, mOwn2, mOther},
			rangeWhole:  true,
		}

		liveForeign := [][]byte{mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 9007199254740994),
			mkTDSRPCParamNVarChar("@p2", "8841"),
			mkTDSRPCParamDateTime2("@p3", 2500000000, 739971),
		)}
		liveOwn := [][]byte{mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 9007199254740993),
			mkTDSRPCParamNVarChar("@p2", "8841"),
			mkTDSRPCParamDateTime2("@p3", 2500000000, 739971),
		)}

		// 4 calls in StagingEpoch 1 (2 foreign refusals + 2 own serves).
		// Both the Generic clear-value index and the shared Rule-5 repeat
		// summary cache once per staging epoch (at most 2 passes total across
		// all 4 calls, with 0 extra loads once warmed).
		for i := 0; i < 2; i++ {
			if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveForeign, db); err != nil || ok {
				t.Fatalf("foreign call %d must refuse, got ok=%v err=%v", i, ok, err)
			}
		}
		ok1, resp1, err1 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, db)
		if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != "CACHE_RESP_1" {
			t.Fatalf("own call 1 must serve CACHE_RESP_1, got ok=%v resp=%+v err=%v", ok1, resp1, err1)
		}
		afterFirstOwn := db.loadCount.Load()
		ok2, resp2, err2 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, db)
		if err2 != nil || !ok2 || len(resp2) == 0 || resp2[0].Message[0].Data != "CACHE_RESP_2" {
			t.Fatalf("own call 2 must serve CACHE_RESP_2, got ok=%v resp=%+v err=%v", ok2, resp2, err2)
		}
		epoch1Loads := db.loadCount.Load()
		if epoch1Loads == 0 || epoch1Loads > int64(2*len(db.recordedSet)) {
			t.Fatalf("expected recorded-set to be cached per staging epoch (<=%d loads) across 4 calls in epoch 1, got %d", 2*len(db.recordedSet), epoch1Loads)
		}
		if epoch1Loads != afterFirstOwn {
			t.Fatalf("expected 0 extra loads on warmed epoch-1 own call 2, got %d -> %d", afterFirstOwn, epoch1Loads)
		}

		// Restage into epoch 2 -> caches invalidate and rebuild once.
		db.spent = map[string]bool{}
		db.fireRestage(2)
		ok3, resp3, err3 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, db)
		if err3 != nil || !ok3 || len(resp3) == 0 || resp3[0].Message[0].Data != "CACHE_RESP_1" {
			t.Fatalf("epoch 2 call 1 must serve CACHE_RESP_1, got ok=%v resp=%+v err=%v", ok3, resp3, err3)
		}
		if got := db.loadCount.Load(); got <= epoch1Loads || got > 2*epoch1Loads {
			t.Fatalf("expected 1 bounded rebuild after restage (%d < loads <= %d), got %d", epoch1Loads, 2*epoch1Loads, got)
		}
	})

	// 3. sp_execute (procID 12): two handles with equal parameter count MUST
	// NOT cross-serve (fails closed when SQL statement is unknown).
	t.Run("sp_execute_distinct_handles_do_not_cross_serve", func(t *testing.T) {
		mHandle1 := mkGenericMock("own-sp-exec-h1", mkTDSRPCSpExecute(0x01, 1,
			mkTDSRPCParamNVarChar("@P0", "1234"),
			mkTDSRPCParamBigInt("@P1", 1001),
		), "SP_EXEC_H1_INSERT")
		db := &genericMaskedFallbackStubDB{
			fakes: df,
			mocks: []*models.Mock{mHandle1},
			own:   map[string]bool{"own-sp-exec-h1": true},
			spent: map[string]bool{},
		}
		liveHandle2 := [][]byte{mkTDSRPCSpExecute(0x01, 2,
			mkTDSRPCParamNVarChar("@P0", "8841"),
			mkTDSRPCParamBigInt("@P1", 1001),
		)}
		if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveHandle2, db); err != nil || ok {
			t.Fatalf("sp_execute handle=2 must not cross-serve handle=1 by arity alone, got ok=%v err=%v", ok, err)
		}
	})

	// 4. JSON 64-bit integer IDs above 2^53 (9007199254740993 vs 9007199254740994)
	// must NOT collide under float64 rounding.
	t.Run("json_int64_ids_above_2_pow_53_do_not_collide", func(t *testing.T) {
		mOwn := mkGenericMock(
			"own-json-i64",
			[]byte(`{"account_id":9007199254740993,"phone_last4":"1234"}`),
			`{"ok":"own-9007199254740993"}`,
		)
		mForeign := mkGenericMock(
			"foreign-json-i64",
			[]byte(`{"account_id":9007199254740994,"phone_last4":"9999"}`),
			`{"ok":"foreign-9007199254740994"}`,
		)
		db := &genericMaskedFallbackStubDB{
			fakes:   df,
			mocks:   []*models.Mock{mOwn},
			session: []*models.Mock{mForeign},
			own:     map[string]bool{"own-json-i64": true},
			mapped:  map[string]bool{"foreign-json-i64": true},
			spent:   map[string]bool{},
		}
		liveForeign := [][]byte{[]byte(`{"account_id":9007199254740994,"phone_last4":"8841"}`)}
		if ok, _, err := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveForeign, db); err != nil || ok {
			t.Fatalf("JSON foreign int64 9007199254740994 must refuse, got ok=%v err=%v", ok, err)
		}
		liveOwn := [][]byte{[]byte(`{"account_id":9007199254740993,"phone_last4":"8841"}`)}
		ok1, resp1, err1 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, db)
		if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != `{"ok":"own-9007199254740993"}` {
			t.Fatalf("JSON own int64 9007199254740993 must serve own mock, got ok=%v resp=%+v err=%v", ok1, resp1, err1)
		}
		if ok2, _, err2 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveOwn, db); err2 != nil || ok2 {
			t.Fatalf("JSON own int64 call 2 must refuse, got ok=%v err=%v", ok2, err2)
		}
	})

	// 5. A, A, B sequence: two own unused TDS RPC recordings (A and B);
	// Call 1 (A) -> mA, Call 2 (A) -> refuses (never steals mB), Call 3 (B) -> mB.
	t.Run("own_recordings_A_A_B_never_steals_B_for_second_A", func(t *testing.T) {
		mA := mkGenericMock("own-A", mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 70001),
			mkTDSRPCParamNVarChar("@p2", "1234"),
			mkTDSRPCParamDateTime2("@p3", 1000000000, 739970),
		), "RESP_A")
		mB := mkGenericMock("own-B", mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 70002),
			mkTDSRPCParamNVarChar("@p2", "5678"),
			mkTDSRPCParamDateTime2("@p3", 1000000500, 739970),
		), "RESP_B")
		db := &genericMaskedFallbackStubDB{
			fakes: df,
			mocks: []*models.Mock{mA, mB},
			own:   map[string]bool{"own-A": true, "own-B": true},
			spent: map[string]bool{},
		}
		liveA := [][]byte{mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 70001),
			mkTDSRPCParamNVarChar("@p2", "8841"),
			mkTDSRPCParamDateTime2("@p3", 2500000000, 739971),
		)}
		liveB := [][]byte{mkTDSRPCSpExecuteSQL(0x01, stmt, decl,
			mkTDSRPCParamBigInt("@p1", 70002),
			mkTDSRPCParamNVarChar("@p2", "8841"),
			mkTDSRPCParamDateTime2("@p3", 2500000900, 739971),
		)}

		ok1, resp1, err1 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveA, db)
		if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != "RESP_A" {
			t.Fatalf("call 1 (A) must serve RESP_A, got ok=%v resp=%+v err=%v", ok1, resp1, err1)
		}
		if ok2, _, err2 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveA, db); err2 != nil || ok2 {
			t.Fatalf("call 2 (A) must refuse and never steal mB, got ok=%v err=%v", ok2, err2)
		}
		ok3, resp3, err3 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveB, db)
		if err3 != nil || !ok3 || len(resp3) == 0 || resp3[0].Message[0].Data != "RESP_B" {
			t.Fatalf("call 3 (B) must serve RESP_B, got ok=%v resp=%+v err=%v", ok3, resp3, err3)
		}
		if ok4, _, err4 := FuzzyMatchForTest(context.Background(), zap.NewNop(), liveB, db); err4 != nil || ok4 {
			t.Fatalf("call 4 (B) must refuse, got ok=%v err=%v", ok4, err4)
		}
	})
}

func TestGeneric_MaskedShapeFallback_StaticPlaceNamesNeverDiffer(t *testing.T) {
	recFake := "rec-fake@shop.test"
	liveFake := "live-fake@shop.test"

	cases := []struct {
		name      string
		recReq    []byte
		liveReq   []byte
		wantMatch bool
	}{
		{
			name:      "cmd_different_resource_refused",
			recReq:    []byte("READ orders " + recFake + "\n"),
			liveReq:   []byte("READ invoices " + liveFake + "\n"),
			wantMatch: false,
		},
		{
			name:      "cmd_different_path_health_vs_profile_refused",
			recReq:    []byte("GET /v1/health " + recFake + "\n"),
			liveReq:   []byte("GET /v1/profile " + liveFake + "\n"),
			wantMatch: false,
		},
		{
			name:      "cmd_different_path_cfg_h_vs_other_h_refused",
			recReq:    []byte("GET /v1/cfg-h " + recFake + "\n"),
			liveReq:   []byte("GET /v1/other-h " + liveFake + "\n"),
			wantMatch: false,
		},
		{
			name:      "cmd_different_trailing_path_orders_vs_invoices_refused",
			recReq:    []byte("GET /users/" + recFake + "/orders\n"),
			liveReq:   []byte("GET /users/" + liveFake + "/invoices\n"),
			wantMatch: false,
		},
		{
			name:      "cmd_same_static_tokens_and_delivered_fake_plus_date_served",
			recReq:    []byte("READ orders " + recFake + " 2026-12-27\n"),
			liveReq:   []byte("READ orders " + liveFake + " 2026-12-29\n"),
			wantMatch: true,
		},
		{
			name:      "json_different_action_refused",
			recReq:    []byte(`{"action":"create_order","email":"` + recFake + `"}`),
			liveReq:   []byte(`{"action":"delete_user","email":"` + liveFake + `"}`),
			wantMatch: false,
		},
		{
			name:      "json_different_path_refused",
			recReq:    []byte(`{"path":"/v1/health","email":"` + recFake + `"}`),
			liveReq:   []byte(`{"path":"/v1/profile","email":"` + liveFake + `"}`),
			wantMatch: false,
		},
		{
			name:      "json_same_action_and_delivered_fake_served",
			recReq:    []byte(`{"action":"create_order","email":"` + recFake + `"}`),
			liveReq:   []byte(`{"action":"create_order","email":"` + liveFake + `"}`),
			wantMatch: true,
		},
		{
			name:      "opaque_non_tds_binary_fails_closed",
			recReq:    []byte{0x90, 0x01, 0xde, 0xad, 0xbe, 0xef},
			liveReq:   []byte{0x90, 0x02, 0xde, 0xad, 0xbe, 0xef},
			wantMatch: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakes := mocknoise.NewDeliveredFakes()
			fakes.AddLiteral(liveFake)
			rec := mkGenericMock("rec-"+tc.name, tc.recReq, "OK\n")
			db := &genericMaskedFallbackStubDB{
				fakes: fakes,
				mocks: []*models.Mock{rec},
				own:   map[string]bool{rec.Name: true},
				spent: map[string]bool{},
			}
			ok, _, err := tryGenericMaskedOwnFallback(context.Background(), zap.NewNop(), [][]byte{tc.liveReq}, db)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok != tc.wantMatch {
				t.Fatalf("%s: ok=%v, want %v", tc.name, ok, tc.wantMatch)
			}
		})
	}
}

type syncGenericMaskedFallbackStubDB struct {
	mu sync.Mutex
	genericMaskedFallbackStubDB
}

func (d *syncGenericMaskedFallbackStubDB) OwnedByOpenTest(m *models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.genericMaskedFallbackStubDB.OwnedByOpenTest(m)
}
func (d *syncGenericMaskedFallbackStubDB) Spent(m *models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.genericMaskedFallbackStubDB.Spent(m)
}
func (d *syncGenericMaskedFallbackStubDB) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, len(d.mocks))
	copy(out, d.mocks)
	return out, nil
}
func (d *syncGenericMaskedFallbackStubDB) GetFilteredMocksInWindow() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.unspentMocks(), nil
}
func (d *syncGenericMaskedFallbackStubDB) GetFilteredMocks() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.unspentMocks(), nil
}
func (d *syncGenericMaskedFallbackStubDB) DeleteFilteredMock(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.genericMaskedFallbackStubDB.DeleteFilteredMock(m)
}
func (d *syncGenericMaskedFallbackStubDB) UpdateUnFilteredMock(old, nw *models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.genericMaskedFallbackStubDB.UpdateUnFilteredMock(old, nw)
}
func (d *syncGenericMaskedFallbackStubDB) RecordUncertainAnswer(n models.UncertainAnswerNotice) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.genericMaskedFallbackStubDB.RecordUncertainAnswer(n)
}

func TestGeneric_CasesAAB_MaskedCmdPrefixedJSON_OrderBFirstAndConcurrent(t *testing.T) {
	const liveFakePhone = "+1-555-019-9999"
	mkDB := func(recs []*models.Mock) *syncGenericMaskedFallbackStubDB {
		fakes := mocknoise.NewDeliveredFakes()
		fakes.AddLiteral(liveFakePhone)
		own := make(map[string]bool, len(recs))
		for _, m := range recs {
			own[m.Name] = true
		}
		return &syncGenericMaskedFallbackStubDB{
			genericMaskedFallbackStubDB: genericMaskedFallbackStubDB{
				fakes: fakes,
				mocks: recs,
				own:   own,
				spent: map[string]bool{},
			},
		}
	}

	t.Run("order_B_first_then_A_A_then_3rd_A_refused", func(t *testing.T) {
		recs := []*models.Mock{
			mkGenericMock("rec-A1", []byte("WRITE sms {\"customer\":\"cust-A\",\"last4\":\"4101\",\"request_id\":\"11111111-1111-4111-8111-111111111101\"}\n"), "SENT 101\n"),
			mkGenericMock("rec-A2", []byte("WRITE sms {\"customer\":\"cust-A\",\"last4\":\"4102\",\"request_id\":\"11111111-1111-4111-8111-111111111102\"}\n"), "SENT 102\n"),
			mkGenericMock("rec-B1", []byte("WRITE sms {\"customer\":\"cust-B\",\"last4\":\"4201\",\"request_id\":\"22222222-2222-4222-8222-222222222201\"}\n"), "SENT 201\n"),
		}
		db := mkDB(recs)
		ctx := context.Background()
		logger := zap.NewNop()

		// B asks FIRST: must receive B's receipt ("SENT 201\n"), NEVER A's ("SENT 101\n").
		okB, respB, errB := tryGenericMaskedOwnFallback(ctx, logger, [][]byte{[]byte("WRITE sms {\"customer\":\"cust-B\",\"last4\":\"9999\",\"request_id\":\"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb1\"}\n")}, db)
		if errB != nil || !okB || len(respB) == 0 || len(respB[0].Message) == 0 || respB[0].Message[0].Data != "SENT 201\n" {
			got := ""
			if len(respB) > 0 && len(respB[0].Message) > 0 {
				got = respB[0].Message[0].Data
			}
			t.Fatalf("B first: ok=%v err=%v got=%q, want %q", okB, errB, got, "SENT 201\n")
		}
		// A #1 gets A1 ("SENT 101\n"), A #2 gets A2 ("SENT 102\n") in recorded order.
		okA1, respA1, errA1 := tryGenericMaskedOwnFallback(ctx, logger, [][]byte{[]byte("WRITE sms {\"customer\":\"cust-A\",\"last4\":\"9999\",\"request_id\":\"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1\"}\n")}, db)
		if errA1 != nil || !okA1 || len(respA1) == 0 || respA1[0].Message[0].Data != "SENT 101\n" {
			t.Fatalf("A #1: ok=%v err=%v resp=%v, want SENT 101", okA1, errA1, respA1)
		}
		okA2, respA2, errA2 := tryGenericMaskedOwnFallback(ctx, logger, [][]byte{[]byte("WRITE sms {\"customer\":\"cust-A\",\"last4\":\"9999\",\"request_id\":\"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2\"}\n")}, db)
		if errA2 != nil || !okA2 || len(respA2) == 0 || respA2[0].Message[0].Data != "SENT 102\n" {
			t.Fatalf("A #2: ok=%v err=%v resp=%v, want SENT 102", okA2, errA2, respA2)
		}
		// 3rd A must be refused.
		okA3, _, errA3 := tryGenericMaskedOwnFallback(ctx, logger, [][]byte{[]byte("WRITE sms {\"customer\":\"cust-A\",\"last4\":\"9999\",\"request_id\":\"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3\"}\n")}, db)
		if errA3 != nil || okA3 {
			t.Fatalf("A #3: want refused, got ok=%v err=%v", okA3, errA3)
		}
	})

	t.Run("order_B_first_with_spaces_in_json", func(t *testing.T) {
		recs := []*models.Mock{
			mkGenericMock("rec-sp-A1", []byte("WRITE sms {\"customer\": \"cust-A\", \"last4\": \"4101\", \"request_id\": \"11111111-1111-4111-8111-111111111101\"}\n"), "SENT 101\n"),
			mkGenericMock("rec-sp-B1", []byte("WRITE sms {\"customer\": \"cust-B\", \"last4\": \"4201\", \"request_id\": \"22222222-2222-4222-8222-222222222201\"}\n"), "SENT 201\n"),
		}
		db := mkDB(recs)
		okB, respB, errB := tryGenericMaskedOwnFallback(context.Background(), zap.NewNop(), [][]byte{[]byte("WRITE sms {\"customer\": \"cust-B\", \"last4\": \"9999\", \"request_id\": \"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb2\"}\n")}, db)
		if errB != nil || !okB || len(respB) == 0 || respB[0].Message[0].Data != "SENT 201\n" {
			t.Fatalf("spaced JSON B first: ok=%v err=%v resp=%v, want SENT 201", okB, errB, respB)
		}
	})

	t.Run("three_concurrent_callers_A_A_B", func(t *testing.T) {
		for round := 0; round < 10; round++ {
			recs := []*models.Mock{
				mkGenericMock("rec-c-A1", []byte("WRITE sms {\"customer\":\"cust-A\",\"last4\":\"4101\",\"request_id\":\"11111111-1111-4111-8111-111111111101\"}\n"), "SENT 101\n"),
				mkGenericMock("rec-c-A2", []byte("WRITE sms {\"customer\":\"cust-A\",\"last4\":\"4102\",\"request_id\":\"11111111-1111-4111-8111-111111111102\"}\n"), "SENT 102\n"),
				mkGenericMock("rec-c-B1", []byte("WRITE sms {\"customer\":\"cust-B\",\"last4\":\"4201\",\"request_id\":\"22222222-2222-4222-8222-222222222201\"}\n"), "SENT 201\n"),
			}
			db := mkDB(recs)
			reqs := []struct {
				cust string
				raw  []byte
			}{
				{"A", []byte("WRITE sms {\"customer\":\"cust-A\",\"last4\":\"9999\",\"request_id\":\"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1\"}\n")},
				{"A", []byte("WRITE sms {\"customer\":\"cust-A\",\"last4\":\"9999\",\"request_id\":\"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2\"}\n")},
				{"B", []byte("WRITE sms {\"customer\":\"cust-B\",\"last4\":\"9999\",\"request_id\":\"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb1\"}\n")},
			}
			got := make([]string, 3)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range reqs {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					ok, resp, err := tryGenericMaskedOwnFallback(context.Background(), zap.NewNop(), [][]byte{reqs[idx].raw}, db)
					if err == nil && ok && len(resp) > 0 && len(resp[0].Message) > 0 {
						got[idx] = resp[0].Message[0].Data
					}
				}(i)
			}
			close(start)
			wg.Wait()
			if got[2] != "SENT 201\n" {
				t.Fatalf("round %d concurrent B got %q, want SENT 201", round, got[2])
			}
			aSet := map[string]bool{got[0]: true, got[1]: true}
			if !aSet["SENT 101\n"] || !aSet["SENT 102\n"] {
				t.Fatalf("round %d concurrent A callers got (%q, %q), want SENT 101 & SENT 102", round, got[0], got[1])
			}
		}
	})
}

func TestGeneric_MaskedOwnFallback_OversizedNeighbourHarmless(t *testing.T) {
	var giant strings.Builder
	giant.WriteString(`WRITE sms {"customer":"cust-GIANT","last4":"9999"`)
	for i := 0; i < 9000; i++ {
		fmt.Fprintf(&giant, `,"k%d":"v%d"`, i, i)
	}
	giant.WriteString("}\n")

	recs := []*models.Mock{
		mkGenericMock("rec-giant", []byte(giant.String()), "SENT GIANT\n"),
		mkGenericMock("rec-A1", []byte("WRITE sms {\"customer\":\"cust-A\",\"last4\":\"4101\",\"request_id\":\"11111111-1111-4111-8111-111111111101\"}\n"), "SENT A\n"),
		mkGenericMock("rec-B1", []byte("WRITE sms {\"customer\":\"cust-B\",\"last4\":\"4201\",\"request_id\":\"22222222-2222-4222-8222-222222222201\"}\n"), "SENT B\n"),
	}
	fakes := mocknoise.NewDeliveredFakes()
	fakes.AddLiteral("+1-555-019-9999")
	own := map[string]bool{"rec-giant": true, "rec-A1": true, "rec-B1": true}
	db := &syncGenericMaskedFallbackStubDB{
		genericMaskedFallbackStubDB: genericMaskedFallbackStubDB{
			fakes: fakes,
			mocks: recs,
			own:   own,
			spent: map[string]bool{},
		},
	}
	ctx := context.Background()
	logger := zap.NewNop()

	// Normal neighbour B (asked first) MUST still be answered cleanly.
	okB, respB, errB := tryGenericMaskedOwnFallback(ctx, logger, [][]byte{[]byte("WRITE sms {\"customer\":\"cust-B\",\"last4\":\"9999\",\"request_id\":\"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb1\"}\n")}, db)
	if errB != nil || !okB || len(respB) == 0 || len(respB[0].Message) == 0 || respB[0].Message[0].Data != "SENT B\n" {
		t.Fatalf("neighbour B refused despite oversized sibling: ok=%v err=%v resp=%v", okB, errB, respB)
	}
	// Normal neighbour A MUST also still be answered cleanly.
	okA, respA, errA := tryGenericMaskedOwnFallback(ctx, logger, [][]byte{[]byte("WRITE sms {\"customer\":\"cust-A\",\"last4\":\"9999\",\"request_id\":\"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1\"}\n")}, db)
	if errA != nil || !okA || len(respA) == 0 || len(respA[0].Message) == 0 || respA[0].Message[0].Data != "SENT A\n" {
		t.Fatalf("neighbour A refused despite oversized sibling: ok=%v err=%v resp=%v", okA, errA, respA)
	}
}
