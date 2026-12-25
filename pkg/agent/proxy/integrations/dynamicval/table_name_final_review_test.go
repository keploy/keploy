package dynamicval

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

func TestTableNameFinalReview_T1_MixedCaseWordNamesRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	// 40 pairs of real mixed-case names (tbl..., PascalCase, camelCase, with
	// Msg, Txn, Qty, Addr, Cfg, Inv, Acct, and >=20-char names) -> MUST all be
	// VerdictDifferent!
	wordPairs := [][2]string{
		{"tblOrderItem", "tblProductPrice"},
		{"tblCustomerAddress", "tblInvoiceHeader"},
		{"UserMsgQueue", "OrderTxnDetail"},
		{"tblCustomerOrderDetails", "tblProductPriceHistory"},
		{"tblOrderQty", "tblStockQty"},
		{"tblUserAddr", "tblVendorAddr"},
		{"tblAppCfg", "tblSysCfg"},
		{"tblSalesInv", "tblReturnInv"},
		{"tblLedgerAcct", "tblEscrowAcct"},
		{"OrderMsgLog", "PaymentTxnLog"},
		{"CartQtyRule", "TaxCfgRule"},
		{"ShipAddrMap", "BillAddrMap"},
		{"InvAcctLink", "TxnMsgLink"},
		{"tblPaymentTxn", "tblRefundTxn"},
		{"tblAuditMsg", "tblAlertMsg"},
		{"tblBatchQty", "tblQuotaQty"},
		{"tblRouteCfg", "tblCacheCfg"},
		{"tblCreditInv", "tblDebitInv"},
		{"tblBankAcct", "tblCardAcct"},
		{"tblHomeAddr", "tblWorkAddr"},
		{"orderMsgQueue", "invoiceTxnQueue"},
		{"customerAddrBook", "supplierAcctBook"},
		{"productQtyTable", "serviceCfgTable"},
		{"billingInvItem", "shippingTxnItem"},
		{"userAcctProfile", "vendorAddrProfile"},
		{"auditMsgArchive", "ledgerTxnArchive"},
		{"warehouseQtySnap", "regionalCfgSnap"},
		{"partnerInvLedger", "merchantAcctLedger"},
		{"OrderItemDetail", "ProductPriceRow"},
		{"CustomerOrderHeader", "SupplierInvoiceLine"},
		{"AccountBalanceLedger", "InventoryStockLedger"},
		{"PaymentGatewayConfig", "ShippingCarrierTable"},
		{"tblBillingAddressDetail", "tblShippingMethodConfig"},
		{"tblMerchantAccountLedger", "tblCustomerPaymentMethod"},
		{"tblWarehouseInventoryQty", "tblRegionalTaxRateConfig"},
		{"OrderByIdCache", "UserInDbCache"},
		{"UserIDMapping", "OrderIDMapping"},
		{"OrderTxnQtySummary", "InvoiceAcctAddrMap"},
		{"MsgQueueConsumer", "TxnWorkerMetrics"},
		{"CfgOverrideEntry", "InvDiscountEntry"},
	}
	if len(wordPairs) != 40 {
		t.Fatalf("expected 40 mixed-case table pairs, got %d", len(wordPairs))
	}
	for _, p := range wordPairs {
		v, r := MatchTableNameVerdict(p[0], p[1], opts)
		if v != VerdictDifferent {
			t.Errorf("T1 mixed-case word pair (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
		}
		// Direct guard check on isCompactNanoID so mutating its guard is killed immediately.
		if len(p[0]) >= 10 && len(p[0]) < MinOpaqueTokenLen && isCompactNanoID(p[0]) {
			t.Errorf("T1 isCompactNanoID(%q) = true, want false", p[0])
		}
		// Also check isNamedRandomOpaqueToken directly when judging names >= 20 chars.
		if len(p[0]) >= MinOpaqueTokenLen && isNamedRandomOpaqueToken(p[0]) {
			t.Errorf("T1 isNamedRandomOpaqueToken(%q) = true, want false", p[0])
		}
		if len(p[1]) >= MinOpaqueTokenLen && isNamedRandomOpaqueToken(p[1]) {
			t.Errorf("T1 isNamedRandomOpaqueToken(%q) = true, want false", p[1])
		}
	}

	// R1 Blocker 1 regressions: non-overlapping mixed-case word pairs with
	// abbreviations (Cfg/Mgr/Idx/Pkg/Chk/Bkt), common English bigrams (Workflow,
	// Type, Object/Subject, Endpoint), leading 2-letter/ALL-CAPS acronyms
	// (MySQL, PgSql, SQL, JWT, API), tech consonant starts (Ldap, Rbac),
	// embedded-digit tech prefixes (K8s, S3), and >=20-char names with trailing digits.
	r1WordPairs := [][2]string{
		{"TaxCfgRule", "AppCfgItem"},
		{"UserMgrMap", "AppIdxList"},
		{"tblWorkflow", "fctCardType"},
		{"tblObjectMap", "tblSubjectLog"},
		{"MySQLTblLog", "PgSqlTblMap"},
		{"SQLQueryLog", "JWTAuthLog"},
		{"APIKeyTable", "IdMappingTbl"},
		{"tblLdapGroup", "tblRbacRules"},
		{"K8sPodEntry", "S3BktStore"},
		{"tblOrderItemQueue123", "tblPriceAuditLog4567"},
		{"a1b2-v1-c3d4", "e5f6-v2-g7h8"},
		// cc1 T1 rows: Cfg, Mgr, Pkg, Dtl, Trx, Pmt, Mgmt on BOTH sides + 6..9 letter names.
		{"UserCfgEntry", "OrderCfgRow"},
		{"SysCfgLog", "AppCfgMap"},
		{"SalesOrderDtl", "InvoiceTrx"},
		{"OrderPmtRow", "UserMgmtLog"},
		{"OrderPkgRow", "UserMgrRow"},
		{"OrderBktEntry", "InvoiceChkRow"},
		{"OrderCtrlMap", "UserDeptLog"},
		// R1 v2 Blockers 1-3: 4-consonant English words on BOTH sides, unlisted
		// 3..4-letter no-vowel abbrevs on BOTH sides, leading ALL-CAPS acronyms on
		// BOTH sides, 2-letter/numeric middle subparts, and schema-qualified abbrev tables.
		{"tblWorkflowLog", "fctWorkspaceMap"},
		{"tblWorkflowEntryQueue", "fctWorkspaceAuditLog"},
		{"tblSubscriptionLog", "fctTranscriptMap"},
		{"OrderBllgRow", "UserNtfcLog"},
		{"SQLMapRow", "JWTLogEntry"},
		{"tmp_a1b2c3_us_d4e5f6", "tmp_e5f607_eu_1234ab"},
		{"tmp_a1b2c3_1_d4e5f6", "tmp_e5f607_2_1234ab"},
		{"public.SQL100", "public.CFG200"},
		{"public.jwt100", "public.cfg200"},
	}
	for _, p := range r1WordPairs {
		v, r := MatchTableNameVerdict(p[0], p[1], opts)
		if v != VerdictDifferent {
			t.Errorf("T1 R1-B1 pair (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
		}
	}
	// Direct checks so mutating isCompactNanoID or isStructuredAlphaPiece guards is killed.
	for _, s := range []string{"tblOrderItem", "K8sPodEntry", "SQLMapRow", "OrderBllgRow"} {
		if isCompactNanoID(s) {
			t.Errorf("T1 direct isCompactNanoID(%q) = true, want false", s)
		}
	}

	// Generator making names out of words (not only random letters): 500 pairs -> 0 serves.
	t.Run("word_built_mixed_case_generator_500_pairs_all_refused", func(t *testing.T) {
		prefixes := []string{"tbl", "dim", "fct", "stg", "rel", ""}
		wordsA := []string{"Order", "User", "Item", "Stock", "Cart", "Price", "Ledger", "Vendor", "Client", "Ship", "Bill", "Audit", "Route", "Cache", "Batch", "Alert"}
		wordsB := []string{"Msg", "Txn", "Qty", "Addr", "Cfg", "Inv", "Acct", "Detail", "Header", "Queue", "Rule", "Map", "Log", "Link", "Book", "History"}
		wordsC := []string{"", "Entry", "Table", "Row", "Snap", "Archive", "Metrics", "Summary", "Config", "Ledger"}
		rng := rand.New(rand.NewSource(2026122501))
		mkName := func() string {
			return prefixes[rng.Intn(len(prefixes))] +
				wordsA[rng.Intn(len(wordsA))] +
				wordsB[rng.Intn(len(wordsB))] +
				wordsC[rng.Intn(len(wordsC))]
		}
		for i := 0; i < 500; i++ {
			a, b := mkName(), mkName()
			if a == b {
				continue
			}
			v, r := MatchTableNameVerdict(a, b, opts)
			if v != VerdictDifferent {
				t.Fatalf("word-built pair #%d (%q, %q) = (%v, %q), want VerdictDifferent", i, a, b, v, r)
			}
		}
	})

	// 2,000 random NanoID(10), NanoID(12), NanoID(21) pairs must stay served.
	t.Run("nanoid_10_12_21_2000_pairs_stay_served", func(t *testing.T) {
		const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ_abcdefghijklmnopqrstuvwxyz-"
		rng := rand.New(rand.NewSource(2026122502))
		genNano := func(n int) string {
			b := make([]byte, n)
			for i := range b {
				b[i] = alphabet[rng.Intn(len(alphabet))]
			}
			return string(b)
		}
		for _, length := range []int{10, 12, 21} {
			refused := 0
			var samples []string
			for i := 0; i < 2000; i++ {
				a := "tmp_" + genNano(length)
				b := "tmp_" + genNano(length)
				if a == b {
					continue
				}
				v, r := MatchTableNameVerdict(a, b, opts)
				if v == VerdictDifferent {
					refused++
					if len(samples) < 8 {
						samples = append(samples, a+"|"+b+"("+r+")")
					}
				}
			}
			// Allow <= 0.5% pathological single-case/edge draws for 10-char; 0% target for 21-char.
			maxAllowed := 10
			if length == 21 {
				maxAllowed = 4
			}
			if refused > maxAllowed {
				t.Errorf("NanoID(%d): refused %d / 2000 pairs (max allowed %d) samples=%v", length, refused, maxAllowed, samples)
			}
		}
	})
}

func TestTableNameFinalReview_B1_ShortRandomCodes(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	servePairs := [][2]string{
		{"job:mxprtw", "job:m4r8t1"},
		{"room:K7P2QX", "room:ABCDEF"},
		{"tok:deadbe", "tok:3fa9c1"},
		{"session:9k2m4p7q1", "session:abcdefgh1"},
		{"session:k9m2p4q8r1", "session:3x7y9z2a4b6"},
		// cc1 Blocker 2: 5..7 char Math.random().toString(36) IDs differing by 1 in length.
		{"session:3k9fq", "session:x7m2pa"},
		{"session:a4m9p2", "session:k7q2r8z"},
	}
	for _, p := range servePairs {
		v, r := MatchTableNameVerdict(p[0], p[1], opts)
		if v == VerdictDifferent {
			t.Errorf("B1 serve pair (%q, %q) = VerdictDifferent (%q), want Unclear/AppMinted", p[0], p[1], r)
		}
	}

	refusePairs := [][2]string{
		{"cart", "room"},
		{"user:alice", "user:bob"},
		{"prefix:orders", "prefix:users"},
		{"order:1001", "order:1002"},
		{"tenant_17", "tenant_42"},
		{"events_2020_01", "events_2020_02"},
		{"tenant1", "tenant2"},
		{"job:tenant1", "job:tenant2"},
		{"job:v1beta", "job:v2prod"},
		{"user:alpha1", "user:beta2"},
		{"user1@example.com", "admin2@example.com"},
		{"job:id1001", "job:id1002"},
		{"sku:p00001", "sku:p00002"},
		{"user:u0001", "user:u0002"},
		{"acct:us1001", "acct:us1002"},
		{"public.customers1", "public.inventory2"},
	}
	for _, p := range refusePairs {
		v, r := MatchTableNameVerdict(p[0], p[1], opts)
		if v != VerdictDifferent {
			t.Errorf("B1 refuse pair (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
		}
	}

	// Generator: 2,000 fixed-seed pairs EACH of base36(6,7,9,11), uppercase(6,8), hex(6)
	// -> 0 refusals whenever at least one side mixes letters & digits!
	mixesAlphaDigit := func(s string) bool {
		hasA, hasD := false, false
		for i := 0; i < len(s); i++ {
			c := s[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				hasA = true
			} else if c >= '0' && c <= '9' {
				hasD = true
			}
		}
		return hasA && hasD
	}
	shapes := []struct {
		name     string
		alphabet string
		length   int
		seed     int64
	}{
		{"base36_6", "0123456789abcdefghijklmnopqrstuvwxyz", 6, 1001},
		{"base36_7", "0123456789abcdefghijklmnopqrstuvwxyz", 7, 1002},
		{"base36_9", "0123456789abcdefghijklmnopqrstuvwxyz", 9, 1003},
		{"base36_11", "0123456789abcdefghijklmnopqrstuvwxyz", 11, 1004},
		{"upper_6", "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ", 6, 1005},
		{"upper_8", "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ", 8, 1006},
		{"hex_6", "0123456789abcdef", 6, 1007},
	}
	for _, sh := range shapes {
		t.Run("gen_"+sh.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(sh.seed))
			gen := func() string {
				b := make([]byte, sh.length)
				for i := range b {
					b[i] = sh.alphabet[rng.Intn(len(sh.alphabet))]
				}
				return string(b)
			}
			refused := 0
			checked := 0
			for checked < 2000 {
				a, b := gen(), gen()
				if a == b || (!mixesAlphaDigit(a) && !mixesAlphaDigit(b)) {
					continue
				}
				checked++
				v, r := MatchTableNameVerdict("job:"+a, "job:"+b, opts)
				if v == VerdictDifferent {
					if refused < 5 {
						t.Errorf("B1 %s refused pair (%q, %q): %q", sh.name, a, b, r)
					}
					refused++
				}
			}
			if refused != 0 {
				t.Errorf("B1 %s: %d / 2000 refusals, want 0", sh.name, refused)
			}
		})
	}

	// cc1 Blocker 2 generator: 2,000 random base36 pairs mixing lengths 5, 6, 7
	// differing by 1 (Math.random().toString(36).substring(7)) -> 0 refusals!
	t.Run("gen_base36_mixed_5_6_7_diff1", func(t *testing.T) {
		const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
		rng := rand.New(rand.NewSource(1099))
		genLen := func(n int) string {
			b := make([]byte, n)
			for i := range b {
				b[i] = alphabet[rng.Intn(len(alphabet))]
			}
			return string(b)
		}
		refused := 0
		checked := 0
		for checked < 2000 {
			la := 5 + rng.Intn(2) // 5 or 6
			lb := la + 1          // 6 or 7
			a, b := genLen(la), genLen(lb)
			if !mixesAlphaDigit(a) && !mixesAlphaDigit(b) {
				continue
			}
			checked++
			v, r := MatchTableNameVerdict("session:"+a, "session:"+b, opts)
			if v == VerdictDifferent {
				if refused < 5 {
					t.Errorf("B1 mixed_5_6_7 refused pair (%q, %q): %q", a, b, r)
				}
				refused++
			}
		}
		if refused != 0 {
			t.Errorf("B1 mixed_5_6_7: %d / 2000 refusals, want 0", refused)
		}
	})
}

func TestTableNameFinalReview_B2_ClockUnitsAndDates(t *testing.T) {
	t.Run("minute_hour_day_month_week_and_dates", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 14, 59, 10, 0, time.UTC)
		now := time.Date(2026, 12, 25, 9, 12, 20, 0, time.UTC)
		opts := Options{RecordedAt: recAt, Now: now}

		serve := [][2]string{
			{"zA21X31:59", "zA21X31:12"},
			{"hits:2026:12:24", "hits:2026:12:25"},
			{"hits:2026:12:24:14", "hits:2026:12:25:09"},
			{"attendance:24-12-2026", "attendance:25-12-2026"},
			{"stats:hour:14", "stats:hour:09"},
			{"stats:hour:14", "stats:hour:9"},
			{"stats:day:24", "stats:day:25"},
			// cc1 Blocker 1: non-calendar 6-digit OTPs and non-calendar YYYY:MM-shaped IDs.
			{"otp:482911", "otp:771204"},
			{"rl:1042:59", "rl:1042:12"},
			// cc1 Fix-Along 3: rate-limit prefix overrides entity-noun middle token.
			{"ratelimit:orders:59", "ratelimit:orders:12"},
		}
		for _, p := range serve {
			v, r := MatchTableNameVerdict(p[0], p[1], opts)
			if v == VerdictDifferent {
				t.Errorf("B2 serve (%q, %q) = VerdictDifferent (%q), want served", p[0], p[1], r)
			}
		}

		// Negative rows: neither side matches the clock unit, OR entity/shard
		// prefixes, OR static historical calendar dates -> Different!
		refuse := [][2]string{
			{"user:12", "user:13"},
			{"item:5", "item:6"},
			{"user:10", "user:5"},
			{"shard_0", "shard_1"},
			{"shard_7", "shard_2"},
			{"tenant_20", "tenant_15"},
			{"events_2020_01", "events_2020_02"},
			{"events:2020:01", "events:2020:02"},
			{"events_2020-12-24", "events_2020-12-25"},
			{"attendance:24-12-2020", "attendance:25-12-2020"},
			{"user:24", "user:25"},
			{"events_2020-12-24_10", "events_2020-12-24_11"},
			{"hits:2020:12:24:10", "hits:2020:12:24:11"},
			{"events_2020_12_24_10_01", "events_2020_12_24_10_02"},
			{"leaderboard:2020:51", "leaderboard:2020:52"},
		}
		for _, p := range refuse {
			v, r := MatchTableNameVerdict(p[0], p[1], opts)
			if v != VerdictDifferent {
				t.Errorf("B2 refuse (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
			}
		}
		// Also test delta=+1h (10:00Z -> 11:00Z), delta=+1m (10:01Z -> 10:02Z),
		// and delta=+1m at :51 -> :52 so historical stamps & entity IDs never leak!
		delta1h := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC),
		}
		delta1m := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 1, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 10, 2, 0, 0, time.UTC),
		}
		delta51 := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 51, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 10, 52, 0, 0, time.UTC),
		}
		for _, p := range refuse {
			if v, r := MatchTableNameVerdict(p[0], p[1], delta1h); v != VerdictDifferent {
				t.Errorf("B2 delta1h refuse (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
			}
			if v, r := MatchTableNameVerdict(p[0], p[1], delta1m); v != VerdictDifferent {
				t.Errorf("B2 delta1m refuse (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
			}
			if v, r := MatchTableNameVerdict(p[0], p[1], delta51); v != VerdictDifferent {
				t.Errorf("B2 delta51 refuse (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
			}
		}
		// Month bucket YYYY:MM precedence over ISO week when both are 01..12.
		monthOpts := Options{
			RecordedAt: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
		}
		if v, r := MatchTableNameVerdict("hits:2026:11", "hits:2026:12", monthOpts); v != VerdictAppMinted {
			t.Errorf("B2 YYYY:MM precedence: got (%v, %q), want VerdictAppMinted", v, r)
		}
		// cc1 Blocker 1: non-calendar year (1042) with month rollover 11 -> 12 must NOT be refused as static_calendar_stamp.
		if v, r := MatchTableNameVerdict("usage:1042:11", "usage:1042:12", monthOpts); v == VerdictDifferent {
			t.Errorf("B2 usage:1042:11->12 got (%v, %q), want served", v, r)
		}
		// cc1 Blocker 1: 2,000 random 6-digit OTP pairs must have 0 refusals
		// (only years in 1970..2100 may trigger static_calendar_stamp).
		rng := rand.New(rand.NewSource(2026122509))
		otpRefused := 0
		for i := 0; i < 2000; i++ {
			a := fmt.Sprintf("otp:%06d", rng.Intn(1000000))
			b := fmt.Sprintf("otp:%06d", rng.Intn(1000000))
			if a == b {
				continue
			}
			// Skip the tiny fraction where BOTH random 6-digit draws land in 197001..210012.
			ay, am := a[4:8], a[8:10]
			by, bm := b[4:8], b[8:10]
			isCal := func(y, m string) bool {
				return y >= "1970" && y <= "2100" && m >= "01" && m <= "12"
			}
			if isCal(ay, am) && isCal(by, bm) {
				continue
			}
			if v, r := MatchTableNameVerdict(a, b, opts); v == VerdictDifferent {
				if otpRefused < 5 {
					t.Errorf("B2 otp refused (%q, %q): %q", a, b, r)
				}
				otpRefused++
			}
		}
		if otpRefused != 0 {
			t.Errorf("B2 otp 6-digit generator: %d / 2000 refusals, want 0", otpRefused)
		}
	})

	t.Run("iso_week_rollover_2026_52_to_2027_01", func(t *testing.T) {
		// 2026-12-24 is ISO week 52 of 2026; 2027-01-05 is ISO week 1 of 2027.
		opts := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			Now:        time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC),
		}
		for _, p := range [][2]string{
			{"leaderboard:2026:52", "leaderboard:2027:01"},
			{"leaderboard:2026:52", "leaderboard:2027:1"},
			{"leaderboard:week:52", "leaderboard:week:01"},
			{"leaderboard:week:52", "leaderboard:week:1"},
		} {
			v, r := MatchTableNameVerdict(p[0], p[1], opts)
			if v == VerdictDifferent {
				t.Errorf("B2 ISO week (%q, %q) = VerdictDifferent (%q), want served", p[0], p[1], r)
			}
		}
	})

	t.Run("non_utc_timezones_IST_and_LA", func(t *testing.T) {
		// IST (+05:30): 2026-12-23T20:00Z = 2026-12-24 01:30 IST; 2026-12-24T21:15Z = 2026-12-25 02:45 IST.
		istOpts := Options{
			RecordedAt: time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 24, 21, 15, 0, 0, time.UTC),
		}
		for _, p := range [][2]string{
			{"hits:2026:12:24", "hits:2026:12:25"},
			{"attendance:24-12-2026", "attendance:25-12-2026"},
			{"rl:u1:30", "rl:u1:45"},
			{"stats:hour:01", "stats:hour:02"},
		} {
			v, r := MatchTableNameVerdict(p[0], p[1], istOpts)
			if v == VerdictDifferent {
				t.Errorf("B2 IST (%q, %q) = VerdictDifferent (%q), want served", p[0], p[1], r)
			}
		}

		// LA (-08:00): 2026-12-25T01:00Z = 2026-12-24 17:00 LA; 2026-12-26T02:00Z = 2026-12-25 18:00 LA.
		laOpts := Options{
			RecordedAt: time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC),
		}
		for _, p := range [][2]string{
			{"hits:2026:12:24", "hits:2026:12:25"},
			{"attendance:24-12-2026", "attendance:25-12-2026"},
			{"stats:hour:17", "stats:hour:18"},
		} {
			v, r := MatchTableNameVerdict(p[0], p[1], laOpts)
			if v == VerdictDifferent {
				t.Errorf("B2 LA (%q, %q) = VerdictDifferent (%q), want served", p[0], p[1], r)
			}
		}
	})
}

func TestTableNameFinalReview_B3_JWTBase64AndSecondaryDelims(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	jwt1 := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	jwt2 := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwiZXhwIjoxOTk5OTk5fQ.aB3-cD4_eF5gH6iJ7kL8mN9oP0qR1sT2uV3wX4yZ5aB"
	// Same JWT header, 0 underscores in sig1 vs 2 underscores in sig2 (R1 B3a regression).
	jwtNoUnder := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.AbCdEfGhIjKlMnOpQrStUvWxYz0123456789ABCDEFG"
	jwtTwoUnder := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwiZXhwIjoxOTk5OTk5fQ.AbCd_EfGhIjKlMnOp_QrStUvWxYz0123456789ABCDE"
	// Different JWT sub claim -> MUST be refused!
	jwtOtherSub := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiI5OTk5OTk5OTk5In0.XyZaBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789ABCD"

	serve := [][2]string{
		{"refresh:" + jwt1, "refresh:" + jwt2},
		{"refresh:" + jwtNoUnder, "refresh:" + jwtTwoUnder},
		{"42|" + jwtNoUnder, "42|" + jwtTwoUnder},
		{jwt1, jwt2},
		{jwtNoUnder, jwtTwoUnder},
		{"tok:AbCdEfGhIjKlMnOp/QrStUvWx+Yz0123==", "tok:ZyXwVuTsRqPoNmLk+JiHgFeDc/Ba9876=="},
		{"42|1766554800123", "42|1766641200456"},
		{"42#1766554800123", "42#1766641200456"},
		{"user:42,1766554800123", "user:42,1766641200456"},
		{"worker@550e8400-e29b-41d4-a716-446655440001", "worker@7c9e6679-7425-40de-944b-e07fc1f90ae1"},
	}
	for _, p := range serve {
		v, r := MatchTableNameVerdict(p[0], p[1], opts)
		if v == VerdictDifferent {
			t.Errorf("B3 serve (%q, %q) = VerdictDifferent (%q), want served", p[0], p[1], r)
		}
	}

	refuse := [][2]string{
		{"42|1766554800123", "99|1766641200456"},
		{"alice@example.com", "bob@example.com"},
		{"refresh:" + jwtNoUnder, "refresh:" + jwtOtherSub},
		{"users/profile/settings", "orders/billing/invoices"},
		{"cache/users/profile/settings", "cache/orders/billing/invoices"},
		{"api/v1/users/profile/settings", "api/v2/orders/billing/invoices"},
		{"tenant1/users/profile", "tenant2/orders/detail"},
		{"cache:/api/customers/orders/recent", "cache:/api/products/reviews/latest"},
		{"cache:/Api/v1/Customers/Orders/Recent", "cache:/Api/v2/Products/Reviews/Latest"},
	}
	for _, p := range refuse {
		v, r := MatchTableNameVerdict(p[0], p[1], opts)
		if v != VerdictDifferent {
			t.Errorf("B3 refuse (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
		}
	}
}
