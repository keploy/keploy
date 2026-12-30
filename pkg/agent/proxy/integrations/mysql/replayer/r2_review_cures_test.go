package replayer

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type r2MockStore struct {
	integrations.MockMemDb
	mu        sync.Mutex
	epoch     uint64
	fakes     *mocknoise.DeliveredFakes
	recorded  []*models.Mock
	rangeHits atomic.Int64
	notices   []models.UncertainAnswerNotice
	kept      map[any]any
	restaged  []func()
}

func newR2MockStore(recorded []*models.Mock) *r2MockStore {
	fakes := mocknoise.NewDeliveredFakes()
	fakes.AddLiteral("+1-555-019-8841")
	return &r2MockStore{
		epoch:    1,
		fakes:    fakes,
		recorded: recorded,
		kept:     make(map[any]any),
	}
}

func (s *r2MockStore) GetFilteredMocks() ([]*models.Mock, error)        { return nil, nil }
func (s *r2MockStore) GetUnFilteredMocks() ([]*models.Mock, error)      { return nil, nil }
func (s *r2MockStore) GetPerTestMocksInWindow() ([]*models.Mock, error) { return nil, nil }
func (s *r2MockStore) GetStartupMocks() ([]*models.Mock, error)         { return nil, nil }
func (s *r2MockStore) GetSessionScopedMocks() ([]*models.Mock, error)   { return nil, nil }
func (s *r2MockStore) UpdateUnFilteredMock(_, _ *models.Mock) bool      { return true }
func (s *r2MockStore) DeleteFilteredMock(_ models.Mock) bool            { return true }
func (s *r2MockStore) DeleteUnFilteredMock(_ models.Mock) bool          { return true }
func (s *r2MockStore) StagingEpoch() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch
}
func (s *r2MockStore) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes { return s.fakes }
func (s *r2MockStore) RecordUncertainAnswer(n models.UncertainAnswerNotice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notices = append(s.notices, n)
}
func (s *r2MockStore) Keep(slot any, build func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.kept[slot]; ok {
		return v, true
	}
	v := build()
	s.kept[slot] = v
	return v, true
}
func (s *r2MockStore) WhenRestaged(_ any, fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restaged = append(s.restaged, fn)
}
func (s *r2MockStore) RangeAllRecordedSetRequestsOnly(_ integrations.MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.rangeHits.Add(1)
	s.mu.Lock()
	recs := append([]*models.Mock(nil), s.recorded...)
	s.mu.Unlock()
	for _, m := range recs {
		mm := m
		if !visit(mm.Name, func() (*models.Mock, error) { return mm, nil }) {
			break
		}
	}
	return true, nil
}
func (s *r2MockStore) restage(next []*models.Mock) {
	s.mu.Lock()
	s.epoch++
	s.recorded = next
	cbs := append([]func(){}, s.restaged...)
	s.restaged = nil
	s.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func mkR2ExecMock(name, sqlText string, params []mysql.Parameter) *models.Mock {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32, SequenceID: 0}, Type: comStmtExecute},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       1,
				IterationCount:    1,
				NewParamsBindFlag: 1,
				ParameterCount:    len(params),
				Parameters:        params,
			},
		},
	}
	req.SetStoredQuery(sqlText)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata:       map[string]string{"type": "config", "database": "shop"},
			MySQLRequests:  []mysql.Request{req},
			MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{}}}},
		},
	}
}

func mkR2QueryMock(name, sqlText string) *models.Mock {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32, SequenceID: 0}, Type: comQuery},
			Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
		},
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata:       map[string]string{"type": "config", "database": "shop"},
			MySQLRequests:  []mysql.Request{req},
			MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{}}}},
		},
	}
}

func TestMySQL_MaskedOwnFallback_OtherTestRecordedSetRestageAndCap(t *testing.T) {
	ctx := context.Background()
	const execSQL = "INSERT INTO otp_log(user_id, phone_last4) VALUES (?, ?)"
	const qOwnSQL = "INSERT INTO q_otp(user_id, phone_last4) VALUES ('cust-10001', '1234')"
	const qOtherSQL = "INSERT INTO q_otp(user_id, phone_last4) VALUES ('cust-20002', '5678')"

	ownExec := mkR2ExecMock("own-exec-1", execSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "cust-10001"},
		{Type: uint16(mysql.FieldTypeString), Value: "1234"},
	})
	otherExec := mkR2ExecMock("other-test2-exec", execSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "cust-20002"},
		{Type: uint16(mysql.FieldTypeString), Value: "5678"},
	})
	ownQuery := mkR2QueryMock("own-query-1", qOwnSQL)
	otherQuery := mkR2QueryMock("other-test2-query", qOtherSQL)

	// Store exposes other-test2 recordings ONLY via RangeAllRecordedSetRequestsOnly,
	// with sessionShapeSnap == nil (matching off-heap giant sets and multi-test sets).
	store := newR2MockStore([]*models.Mock{ownExec, otherExec, ownQuery, otherQuery})
	testsOwn := func(m *models.Mock) bool {
		return m == ownExec || m == ownQuery
	}

	// 1. Live exec with cust-20002 + NULL MUST refuse (not steal own-exec-1).
	liveForeignExec := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: comStmtExecute},
			Message: &mysql.StmtExecutePacket{
				NewParamsBindFlag: 1,
				ParameterCount:    2,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "cust-20002"},
					{Type: uint16(mysql.FieldTypeNULL), Value: nil},
				},
			},
		},
	}
	if picked, notice := pickMySQLMaskedOwnFallbackExec(ctx, store, []*models.Mock{ownExec}, nil, testsOwn, execSQL, 2, &liveForeignExec); picked != nil || notice != nil {
		t.Fatalf("exec with other test's un-staged cust-20002 must refuse, got picked=%v notice=%v", picked, notice)
	}

	// 2. Live query with cust-20002 + NULL MUST refuse (not steal own-query-1).
	liveForeignQ := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Command: 0x03, Query: "INSERT INTO q_otp(user_id, phone_last4) VALUES ('cust-20002', NULL)"},
		},
	}
	if picked, notice := pickMySQLMaskedOwnFallbackQuery(ctx, store, []*models.Mock{ownQuery}, nil, testsOwn, "", &liveForeignQ); picked != nil || notice != nil {
		t.Fatalf("query with other test's un-staged cust-20002 must refuse, got picked=%v notice=%v", picked, notice)
	}

	// 2b. Unmasked plain-word change ("shipped" vs "paid") MUST refuse
	//     under Commit 6b's Case D ordinary-judge-first rule.
	plainExec := mkR2ExecMock("own-plain-exec", execSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "paid"},
		{Type: uint16(mysql.FieldTypeString), Value: "1234"},
	})
	livePlainWordExec := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: comStmtExecute},
			Message: &mysql.StmtExecutePacket{
				NewParamsBindFlag: 1,
				ParameterCount:    2,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "shipped"},
					{Type: uint16(mysql.FieldTypeString), Value: "8841"},
				},
			},
		},
	}
	if picked, notice := pickMySQLMaskedOwnFallbackExec(ctx, store, []*models.Mock{plainExec}, nil, func(m *models.Mock) bool { return m == plainExec }, execSQL, 2, &livePlainWordExec); picked != nil || notice != nil {
		t.Fatalf("plain-word change must refuse under Case D ordinary judge, got picked=%v notice=%v", picked, notice)
	}

	// 3. Brand-new unknown structured customer ID + derived value picks own
	//    recording AND returns the notice without recording it pre-consume.
	liveUnknownExec := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: comStmtExecute},
			Message: &mysql.StmtExecutePacket{
				NewParamsBindFlag: 1,
				ParameterCount:    2,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "cust-99999"},
					{Type: uint16(mysql.FieldTypeString), Value: "8841"},
				},
			},
		},
	}
	picked, notice := pickMySQLMaskedOwnFallbackExec(ctx, store, []*models.Mock{ownExec}, nil, testsOwn, execSQL, 2, &liveUnknownExec)
	if picked != ownExec || notice == nil {
		t.Fatalf("expected own-exec-1 + deferred notice for brand-new customer ID, got picked=%v notice=%v", picked, notice)
	}
	store.mu.Lock()
	preConsumeNotices := len(store.notices)
	store.mu.Unlock()
	if preConsumeNotices != 0 {
		t.Fatalf("RecordUncertainAnswer must NOT fire pre-consume, got %d notices", preConsumeNotices)
	}
	hitsBeforeRestage := store.rangeHits.Load()
	if hitsBeforeRestage < 1 || hitsBeforeRestage > 2 {
		t.Fatalf("expected 1..2 cached RangeAllRecordedSetRequestsOnly walks before restage, got %d", hitsBeforeRestage)
	}
	// Repeat call before restage must hit caches with 0 extra walks.
	if p, _ := pickMySQLMaskedOwnFallbackExec(ctx, store, []*models.Mock{ownExec}, nil, testsOwn, execSQL, 2, &liveUnknownExec); p != ownExec {
		t.Fatalf("repeat brand-new customer ID call must still pick own-exec-1, got %v", p)
	}
	if hitsRepeat := store.rangeHits.Load(); hitsRepeat != hitsBeforeRestage {
		t.Fatalf("repeat call before restage must add 0 RangeAllRecordedSetRequestsOnly walks, got %d -> %d", hitsBeforeRestage, hitsRepeat)
	}

	// 4. Restage to set 2: cust-20002 is gone and cust-30003 is present.
	//    WhenRestaged must invalidate set 1's cached hashes so cust-30003
	//    refuses and cust-20002 is no longer blocked by stale set-1 hashes.
	set2OtherExec := mkR2ExecMock("set2-other-exec", execSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "cust-30003"},
		{Type: uint16(mysql.FieldTypeString), Value: "9999"},
	})
	store.restage([]*models.Mock{ownExec, set2OtherExec})

	liveSet2Foreign := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: comStmtExecute},
			Message: &mysql.StmtExecutePacket{
				NewParamsBindFlag: 1,
				ParameterCount:    2,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "cust-30003"},
					{Type: uint16(mysql.FieldTypeNULL), Value: nil},
				},
			},
		},
	}
	if p, _ := pickMySQLMaskedOwnFallbackExec(ctx, store, []*models.Mock{ownExec}, nil, testsOwn, execSQL, 2, &liveSet2Foreign); p != nil {
		t.Fatalf("restaged set-2 cust-30003 must refuse, got %v", p.Name)
	}
	if p, _ := pickMySQLMaskedOwnFallbackExec(ctx, store, []*models.Mock{ownExec}, nil, testsOwn, execSQL, 2, &liveForeignExec); p != ownExec {
		t.Fatalf("after restage, removed set-1 cust-20002 must not stay blocked by stale cache, got %v", p)
	}
	hitsAfterRestage := store.rangeHits.Load()
	if hitsAfterRestage <= hitsBeforeRestage || hitsAfterRestage > hitsBeforeRestage+2 {
		t.Fatalf("expected 1..2 fresh RangeAllRecordedSetRequestsOnly walks after restage, got %d -> %d", hitsBeforeRestage, hitsAfterRestage)
	}
	if p, _ := pickMySQLMaskedOwnFallbackExec(ctx, store, []*models.Mock{ownExec}, nil, testsOwn, execSQL, 2, &liveForeignExec); p != ownExec {
		t.Fatalf("repeat call after restage must still pick own-exec-1, got %v", p)
	}
	if hitsRepeatAfter := store.rangeHits.Load(); hitsRepeatAfter != hitsAfterRestage {
		t.Fatalf("repeat call after restage must add 0 RangeAllRecordedSetRequestsOnly walks, got %d -> %d", hitsAfterRestage, hitsRepeatAfter)
	}

	// 5. Bounded cap must fail closed when exceeded.
	if _, ok := buildMySQLMaskedClearIDHashes(ctx, store, 1); ok {
		t.Fatalf("buildMySQLMaskedClearIDHashes must fail closed when capLimit=1 is exceeded")
	}
}

func TestMySQL_AllowsPerSlotNoiseIndexing_FailClosedCases(t *testing.T) {
	mkMock := func(meta map[string]string, noise []string) *models.Mock {
		m := mkR2QueryMock("m1", "SELECT id FROM users WHERE cust='c1' AND email='fake@example.com'")
		m.Spec.Metadata = meta
		m.Noise = noise
		return m
	}

	cases := []struct {
		name  string
		meta  map[string]string
		noise []string
		want  bool
	}{
		{
			name: "truncated_and_more_without_pii_noise_key_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email, and more",
			},
			noise: []string{"fake@example.com"},
			want:  false,
		},
		{
			name: "truncated_ellipsis_without_pii_noise_key_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email...",
			},
			noise: []string{"fake@example.com"},
			want:  false,
		},
		{
			name: "generic_a_field_without_pii_noise_key_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "a field",
			},
			noise: []string{"fake@example.com"},
			want:  false,
		},
		{
			name: "mixed_redaction_and_pii_without_pii_noise_key_refuses",
			meta: map[string]string{
				mocknoise.RedactionMetadataKey: "v1",
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise: []string{"fake@example.com"},
			want:  false,
		},
		{
			name: "mixed_redaction_and_pii_even_with_pii_noise_key_refuses",
			meta: map[string]string{
				mocknoise.RedactionMetadataKey: "v1",
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email",
				mocknoise.PIINoiseMetadataKey:  "1",
			},
			noise: []string{"fake@example.com"},
			want:  false,
		},
		{
			name: "redaction_with_masked_request_and_unrelated_noise_refuses",
			meta: map[string]string{
				mocknoise.RedactionMetadataKey: "v1",
			},
			noise: []string{"unrelated-noise"},
			want:  false,
		},
		{
			name: "partial_noise_missing_second_pii_field_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email, phone: mysql.phone",
			},
			noise: []string{"fake@example.com"},
			want:  false,
		},
		{
			name: "mismatched_kind_noise_without_pii_noise_key_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise: []string{"555-019-8841"},
			want:  false,
		},
		{
			name: "explicit_pii_noise_proof_allows",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email, and more",
				mocknoise.PIINoiseMetadataKey:  "1",
			},
			noise: []string{"fake@example.com"},
			want:  true,
		},
		{
			name: "response_email_not_treated_as_answer_only_without_email_noise_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: response.email",
			},
			noise: []string{"555-019-8841"},
			want:  false,
		},
		{
			name: "response_email_json_request_covered_by_email_noise_allows",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: response.email",
			},
			noise: []string{"fake@example.com"},
			want:  true,
		},
		{
			name: "protocol_prefixed_response_email_with_unrelated_noise_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.response.email",
			},
			noise: []string{"555-019-8841"},
			want:  false,
		},
		{
			name: "resp_prefix_without_matching_noise_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: resp.email",
			},
			noise: []string{"555-019-8841"},
			want:  false,
		},
		{
			name: "full_kind_covered_legacy_noise_allows",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:abc",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise: []string{"fake@example.com"},
			want:  true,
		},
		{
			// Exact metadata + anchored QuoteMeta noise produced by enterprise
			// secret.MaskPIIMock (piiset) on custqlmail- COM_STMT_EXECUTE without
			// keployPIINoise.
			name: "real_redactor_anchored_email_without_pii_noise_key_allows",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:261cb5b74abcc6972f6bdeda",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise: []string{`^884fk09l-ajz2-8g54-u9p3-gs973njj6k48@shop-mail\.com$`},
			want:  true,
		},
		{
			name: "real_redactor_anchored_email_plus_and_phone_allows",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:261cb5b74abcc6972f6bdeda",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email, phone: mysql.phone",
			},
			noise: []string{`^alice\+tag@shop-mail\.com$`, `^\+1 \(555\) 019-8841$`},
			want:  true,
		},
		{
			name: "real_redactor_anchored_ipv4_allows",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:261cb5b74abcc6972f6bdeda",
				mocknoise.PIIFieldsMetadataKey: "ip: mysql.client_ip",
			},
			noise: []string{`^192\.0\.2\.44$`},
			want:  true,
		},
		{
			name: "anchored_regex_wildcard_still_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:261cb5b74abcc6972f6bdeda",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise: []string{`^.*@shop-mail\.com$`},
			want:  false,
		},
		{
			name: "anchored_regex_charclass_escape_still_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:261cb5b74abcc6972f6bdeda",
				mocknoise.PIIFieldsMetadataKey: "phone: mysql.phone",
			},
			noise: []string{`^\d{3}-\d{3}-\d{4}$`},
			want:  false,
		},
		{
			name: "half_anchored_pattern_still_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:261cb5b74abcc6972f6bdeda",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.email",
			},
			noise: []string{`^884fk09l-ajz2-8g54-u9p3-gs973njj6k48@shop-mail\.com`},
			want:  false,
		},
		{
			name: "anchored_unrelated_literal_absent_from_mock_refuses",
			meta: map[string]string{
				mocknoise.PIIMetadataKey:       "v1:261cb5b74abcc6972f6bdeda",
				mocknoise.PIIFieldsMetadataKey: "email: mysql.value",
			},
			noise: []string{`^own-absent-9999$`},
			want:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mysqlMockAllowsPerSlotNoiseIndexing(mkMock(tc.meta, tc.noise))
			if got != tc.want {
				t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	// Answer-only PII stamp without keployPIINoise (one3kana-): anchored literal
	// "^own-1900001$" stands verbatim in the MySQL result row (no keployRedaction).
	t.Run("one3kana_answer_only_anchored_literal_in_response_allows", func(t *testing.T) {
		m := mkR2QueryMock("one3kana-ans", `SELECT value FROM settings WHERE customer_id='11111111-1111-4111-8111-111111111111'`)
		m.Spec.MySQLResponses = []mysql.Response{{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: "BinaryProtocolResultSet"},
				Message: &mysql.BinaryProtocolResultSet{
					Rows: []*mysql.BinaryRow{{
						Values: []mysql.ColumnEntry{{Name: "value", Value: "own-1900001"}},
					}},
				},
			},
		}}
		m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:261cb5b74abcc6972f6bdeda"
		m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: mysql.value"
		m.Noise = []string{`^own-1900001$`}
		if !mysqlMockAllowsPerSlotNoiseIndexing(m) {
			t.Fatalf("answer-only anchored literal standing verbatim in MySQL response must allow O(1) indexing")
		}
	})

	// Secret-only Mock.Noise on password_hash must NEVER count as proof that
	// email in keployPIIFields is covered.
	t.Run("secret_only_noise_does_not_cover_masked_email", func(t *testing.T) {
		m := mkR2QueryMock("secret-only-email", `UPDATE users SET password_hash='sha256-secret-001' WHERE email='masked-001@shop-mail.com'`)
		m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:legacy"
		m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: mysql.email"
		m.Noise = []string{`^sha256-secret-001$`}
		if mysqlMockAllowsPerSlotNoiseIndexing(m) {
			t.Fatalf("request-side redacted secret noise must NOT cover email in keployPIIFields")
		}
	})

	// Explicit JSON body {"response":{"email":"..."}} on MySQL without matching
	// email noise must fail closed (not treated as answer-only by prefix).
	t.Run("json_body_response_email_without_email_noise_refuses", func(t *testing.T) {
		m := mkR2QueryMock("json-resp-email", `SELECT id FROM events WHERE cust='c1' AND payload='{"response":{"email":"fake@example.com"}}'`)
		m.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:legacy"
		m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: response.email"
		m.Noise = []string{"555-019-8841"}
		if mysqlMockAllowsPerSlotNoiseIndexing(m) {
			t.Fatalf("MySQL JSON payload with email: response.email and non-email noise must fail closed")
		}
	})
}

func TestMySQL_GiantBucket_MarkedReadFitsUnmarkedSlots_RedactionAndPII(t *testing.T) {
	scope := mysqlShapeBucketScope{}
	baseOpts := dynamicval.Options{Now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	const (
		ownUUID     = "11111111-1111-4111-8111-111111111111"
		foreignUUID = "22222222-2222-4222-8222-222222222222"
	)

	// Case A: substring secret redaction matched by placesOf(m) (IsNoisyWithin)
	// where exact-match IsNoisy on the full literal returns false.
	mRedact := mkR2QueryMock("giant-redact-read", "SELECT id FROM users WHERE customer_id='"+ownUUID+"' AND token='Bearer secret-tok-991'")
	mRedact.Spec.Metadata[mocknoise.RedactionMetadataKey] = "v1"
	mRedact.Noise = []string{"secret-tok-991"}

	liveMatchSlots := []integrations.ShapeBucketSlot{
		{FieldName: "customer_id", Value: ownUUID, Class: integrations.ShapeBucketSlotUUID},
		{FieldName: "token", Value: "Bearer live-real-secret-token", Class: integrations.ShapeBucketSlotPlain},
	}
	if !mysqlMarkedReadFitsUnmarkedSlots(mRedact, true, scope, liveMatchSlots, 2, nil, baseOpts) {
		t.Fatalf("keployRedaction marked read with matching clear customer_id must NOT be dropped in giant bucket")
	}

	liveForeignSlots := []integrations.ShapeBucketSlot{
		{FieldName: "customer_id", Value: foreignUUID, Class: integrations.ShapeBucketSlotUUID},
		{FieldName: "token", Value: "Bearer live-real-secret-token", Class: integrations.ShapeBucketSlotPlain},
	}
	if mysqlMarkedReadFitsUnmarkedSlots(mRedact, true, scope, liveForeignSlots, 2, nil, baseOpts) {
		t.Fatalf("keployRedaction marked read with foreign customer_id must be rejected")
	}

	// Case B: keployPII fake-value read without matching m.Noise (matched by MaskedValueMatcher).
	// Keploy's PII email faker preserves length, character classes, and @domain.
	mPII := mkR2QueryMock("giant-pii-read", "SELECT id FROM users WHERE customer_id='"+ownUUID+"' AND email='xkzqpm@example.com'")
	mPII.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:deadbeef"
	mPII.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: mysql.email"

	livePIIMatch := []integrations.ShapeBucketSlot{
		{FieldName: "customer_id", Value: ownUUID, Class: integrations.ShapeBucketSlotUUID},
		{FieldName: "email", Value: "alices@example.com", Class: integrations.ShapeBucketSlotPlain},
	}
	if !mysqlMarkedReadFitsUnmarkedSlots(mPII, true, scope, livePIIMatch, 2, nil, baseOpts) {
		t.Fatalf("keployPII fake-value read with matching clear customer_id must NOT be dropped in giant bucket")
	}
	livePIIWrongForm := []integrations.ShapeBucketSlot{
		{FieldName: "customer_id", Value: ownUUID, Class: integrations.ShapeBucketSlotUUID},
		{FieldName: "email", Value: "alice@real-domain.org", Class: integrations.ShapeBucketSlotPlain},
	}
	if mysqlMarkedReadFitsUnmarkedSlots(mPII, true, scope, livePIIWrongForm, 2, nil, baseOpts) {
		t.Fatalf("keployPII fake-value read with mismatched email form/domain must be rejected")
	}
	livePIIForeign := []integrations.ShapeBucketSlot{
		{FieldName: "customer_id", Value: foreignUUID, Class: integrations.ShapeBucketSlotUUID},
		{FieldName: "email", Value: "alices@example.com", Class: integrations.ShapeBucketSlotPlain},
	}
	if mysqlMarkedReadFitsUnmarkedSlots(mPII, true, scope, livePIIForeign, 2, nil, baseOpts) {
		t.Fatalf("keployPII fake-value read with foreign customer_id must be rejected")
	}
}

func TestMySQL_HydrateShapeMarkedShared_PanicSafeAndCtxCancel(t *testing.T) {
	store := newR2MockStore(nil)

	// 1. Panic inside hydrateOne must clean up singleflight so next caller succeeds.
	didPanic := false
	func() {
		defer func() {
			if recover() != nil {
				didPanic = true
			}
		}()
		_, _ = hydrateMySQLShapeMarkedShared(context.Background(), store, "shape-p", 0, false, "m-panic", func(string) (*models.Mock, error) {
			panic("boom")
		})
	}()
	if !didPanic {
		t.Fatalf("expected hydrateOne panic to propagate")
	}
	wantMock := mkR2QueryMock("m-panic", "SELECT 1")
	got, err := hydrateMySQLShapeMarkedShared(context.Background(), store, "shape-p", 0, false, "m-panic", func(string) (*models.Mock, error) {
		return wantMock, nil
	})
	if err != nil || got != wantMock {
		t.Fatalf("post-panic hydrateMySQLShapeMarkedShared failed: got=%v err=%v", got, err)
	}

	// 2. Waiting caller respects ctx.Done() while leader is in flight.
	started := make(chan struct{})
	release := make(chan struct{})
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		_, _ = hydrateMySQLShapeMarkedShared(context.Background(), store, "shape-c", 0, false, "m-wait", func(string) (*models.Mock, error) {
			close(started)
			<-release
			return mkR2QueryMock("m-wait", "SELECT 2"), nil
		})
	}()
	<-started
	waitCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := hydrateMySQLShapeMarkedShared(waitCtx, store, "shape-c", 0, false, "m-wait", func(string) (*models.Mock, error) {
		t.Fatalf("waiting caller must not invoke hydrateOne")
		return nil, nil
	}); err != context.Canceled {
		t.Fatalf("expected context.Canceled for waiting caller, got %v", err)
	}
	close(release)
	<-leaderDone
}

func TestMySQL_Known6DigitNumber_CappedFailClosed(t *testing.T) {
	if !isMySQLKnown6DigitNumber("123456", "987654", dynamicval.Options{IndexBudgetCapped: true}) {
		t.Fatalf("expected 6+ digit live number to fail closed (treated as known) when IndexBudgetCapped=true")
	}
	if !isMySQLKnown6DigitNumber("123456", "987654", dynamicval.Options{IndexIncomplete: true}) {
		t.Fatalf("expected 6+ digit live number to fail closed (treated as known) when IndexIncomplete=true")
	}
	if isMySQLKnown6DigitNumber("4", "5", dynamicval.Options{IndexBudgetCapped: true}) {
		t.Fatalf("small unnamed expression numbers (e.g. WEEKDAY+1) must stay allowed when IndexBudgetCapped=true")
	}
}
