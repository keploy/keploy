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
	opts := Options{RecordedAt: recAt, Now: now, SQLName: true}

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
		// R1 Blocker 1: interior digits, 5-letter acronyms, OAuth, Kafka/Gzip, >=20-char mixed-case with interior version digit.
		{"OrderV2Item", "UserV1Entry"},
		{"OAuth2Token", "Http2Client"},
		{"Base64Value", "Sha256Table"},
		{"Order2020Log", "Event2021Map"},
		{"HTTPSClient", "OAUTHServer"},
		{"OAuthClient", "HTTPSServer"},
		{"KafkaEventMap", "GzipFileStore"},
		{"tblOrderItemV2Archive", "fctPriceRuleV1History"},
		// cc1 Blocker 1: PascalCase / acronym word names with unlisted abbreviations or interior digits.
		{"DriverGpsLocation", "UserKycDocument"},
		{"KYCDocumentStatus", "GPSLocationHistory"},
		{"OAuth2Client", "Web3Wallet"},
		{"UserV2Profile", "OrderV2Details"},
		// Walk B-1 + cc Blocker 2: 1-3 lowercase (tb, vw, t, v), 1-4 uppercase (T, V, GL, AP, HR, PO) prefixes, and trailing digits.
		{"tbOrderItem", "tbProductPrice"},
		{"vwOrderSummary", "vwCustomerBalance"},
		{"tOrderItem", "tProductPrice"},
		{"TOrderItem", "TProductPrice"},
		{"VOrderSummary", "VCustomerBalance"},
		{"tOrderItem1", "tProductPrice1"},
		{"GLJournalEntry", "APInvoiceLine"},
		{"HRPayrollRun", "POVendorBill"},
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
	if len(wordPairs) < 40 {
		t.Fatalf("expected at least 40 mixed-case table pairs, got %d", len(wordPairs))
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
		// Walk Blocker 1: 1-word prefixed table names (with or without short numeric suffix).
		{"tbCustomer1", "tbEmployee2"},
		{"tCustomer1", "tEmployee2"},
		{"tbOrder2024", "tbPayment2025"},
		{"tbCustomer", "tbEmployee"},
		{"tProduct", "tCustomer"},
		{"TProduct", "TCustomer"},
		{"vwInvoice", "vwCustomer"},
		{"GLAccount", "APInvoice"},
		{"HREmployee", "POVendor"},
		{"dbo.tbCustomer1", "dbo.tbEmployee2"},
		{"dbo.GLAccount", "dbo.APInvoice"},
		// R1 delta blockers: multi-part & schema-qualified mixed prefixed single-word pairs.
		{"rpt_20261224_tbCustomer1", "rpt_20261225_tbEmployee2"},
		{"tmp_123456_GLAccount1", "tmp_654321_APInvoice2"},
		{"20261224_tbOrder2024", "20261225_tbSales2025"},
		{"dbo.tbOrder1", "dbo.products"},
		{"dbo.tbInvoice1", "dbo.customers2"},
		{"dbo.vwInvoice1", "dbo.customers2"},
		{"dbo.HREmployee1", "dbo.inventories"},
		{"dbo.tbCustomer1", "dbo.customers99"},
		{"public.tProduct1", "public.customers"},
		{"public.TProduct1", "public.customers"},
		// R1r2 delta blocker: stdOpaque (len 21 / 32) composites with prefixed single-word edges.
		{"tmp_1766554800_GLAccount1", "tmp_1766641200_APInvoice2"},
		{"tmp_1766554800_tbCustomer", "tmp_1766641200_tbEmployee"},
		{"GLAccount1_1766554800", "APInvoice2_1766641200"},
		{"GLAccount1_1766554800", "customersx_1766641200"},
		{"tmp_V1StGXR8_Z5jdHi6B-myT_GLAccount1", "tmp_9k2m4p7q_W3xY8zR1-abC_APInvoice2"},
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

	// Generator making names out of words (not only random letters): 500 multi-word + 200 single-word prefixed pairs -> 0 serves.
	t.Run("word_built_mixed_case_generator_500_pairs_all_refused", func(t *testing.T) {
		prefixes := []string{"tbl", "dim", "fct", "stg", "rel", "", "tb", "vw", "t", "v", "T", "V", "GL", "AP", "HR", "PO"}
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
		// Walk Blocker 1: 1-word prefixed table names (both with and without short numeric suffix).
		oneWordPrefixes := []string{"tb", "vw", "t", "v", "T", "V", "GL", "AP", "HR", "PO", "tbl", "dim", "fct"}
		oneWords := []string{"Customer", "Employee", "Product", "Invoice", "Account", "Vendor", "Payment", "Shipment", "Contract", "Catalog", "Partner", "Warehouse"}
		numSuffixes := []string{"", "1", "2", "3", "2024", "2025"}
		mkOneWord := func() string {
			return oneWordPrefixes[rng.Intn(len(oneWordPrefixes))] +
				oneWords[rng.Intn(len(oneWords))] +
				numSuffixes[rng.Intn(len(numSuffixes))]
		}
		for i := 0; i < 200; i++ {
			a, b := mkOneWord(), mkOneWord()
			if a == b {
				continue
			}
			// Skip same-word with different numeric suffix if testing different entity tables;
			// even same-word + 1/2 stays refused via numeric suffix check in table_name.go.
			v, r := MatchTableNameVerdict(a, b, opts)
			if v != VerdictDifferent {
				t.Fatalf("one-word prefixed pair #%d (%q, %q) = (%v, %q), want VerdictDifferent", i, a, b, v, r)
			}
		}
	})

	// R1 Blocker 2: mixed-case multi-segment keys with differing middle versions/regions/digits/words must be refused.
	t.Run("mixed_case_multi_segment_middle_word_refused", func(t *testing.T) {
		for _, p := range [][2]string{
			{"a1B2-v1-c3D4", "e5F6-v2-g7H8"},
			{"tmp_a1B2c3_us_d4E5f6", "tmp_e5F6g7_eu_12A3b4"},
			{"tmp_a1b2c3_sg_d4e5f6", "tmp_e5f607_jp_1234ab"},
			{"tmp_a1b2c3_hk_d4e5f6", "tmp_e5f607_kr_1234ab"},
			{"tmp_a1B2c3_1_d4E5f6", "tmp_e5F6g7_2_12A3b4"},
			{"tmp_a1B2c3_UserId_d4", "tmp_e5F6g7_ItemNo_12"},
			// R1 Blocker 2 (>=20-char mixed-case multi-segment keys with middle versions/regions/words).
			{"tmp_a1B2c3d4_v1_e5F6g7h8", "tmp_12A3b4c5_v2_98D7e6f5"},
			{"tmp_a1B2c3d4_us_e5F6g7h8", "tmp_12A3b4c5_eu_98D7e6f5"},
			{"tmp_a1B2c3d4_UserId_e5F6", "tmp_12A3b4c5_ItemNo_98D7"},
			{"a1B2c3d4-v1-e5F6g7h8", "12A3b4c5-v2-98D7e6f5"},
		} {
			if v, r := MatchTableNameVerdict(p[0], p[1], opts); v != VerdictDifferent {
				t.Errorf("multi-segment (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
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
			// Allow <= 0.75% pathological single-case/leading-sep draws for 10-char,
			// <= 0.5% for 12-char, and <= 0.2% for 21-char.
			maxAllowed := 10
			switch length {
			case 10:
				maxAllowed = 15
			case 21:
				maxAllowed = 4
			}
			if refused > maxAllowed {
				t.Errorf("NanoID(%d): refused %d / 2000 pairs (max allowed %d) samples=%v", length, refused, maxAllowed, samples)
			}
		}
	})

	// 2,000 random UUIDv4 pairs (bare and sess:<uuid>, incl. 4-digit and hex-word
	// middle groups) MUST have 0 refusals.
	t.Run("uuid_v4_2000_pairs_zero_refusals", func(t *testing.T) {
		clockOpts := Options{
			RecordedAt: time.Date(2026, 12, 23, 14, 59, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 24, 9, 12, 0, 0, time.UTC),
		}
		for _, p := range [][2]string{
			{"550e8400-1234-41d4-a716-446655440001", "6ba7b810-5678-41d1-80b4-00c04fd43002"},
			{"sess:550e8400-e29b-4100-a716-446655440001", "sess:6ba7b810-9dad-4200-80b4-00c04fd43002"},
			{"tmp_550e8400-cafe-41d4-a716-446655440001", "tmp_6ba7b810-dead-41d1-80b4-00c04fd43002"},
			{"sess:550e8400-1234-41d4-a716-446655440001:ratelimit:orders:59", "sess:6ba7b810-5678-41d1-80b4-00c04fd43002:ratelimit:orders:12"},
		} {
			if v, r := MatchTableNameVerdict(p[0], p[1], clockOpts); v == VerdictDifferent {
				t.Errorf("UUID pair (%q, %q) = VerdictDifferent (%q), want served", p[0], p[1], r)
			}
		}
		rng := rand.New(rand.NewSource(2026122577))
		genUUID := func() string {
			var b [16]byte
			for i := range b {
				b[i] = byte(rng.Intn(256))
			}
			b[6] = (b[6] & 0x0f) | 0x40
			b[8] = (b[8] & 0x3f) | 0x80
			return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
		}
		refused := 0
		for i := 0; i < 2000; i++ {
			a, b := genUUID(), genUUID()
			if a == b {
				continue
			}
			c, d := genUUID(), genUUID()
			recMs := recAt.UnixMilli() + int64(i*17)
			liveMs := now.UnixMilli() + int64(i*17)
			for _, pair := range [][3]string{
				{"bare", a, b},
				{"sess", "sess:" + a, "sess:" + b},
				{"cart_braced", "cart:{" + a + "}", "cart:{" + b + "}"},
				{"cart_braced_items", "cart:{" + a + "}:items", "cart:{" + b + "}:items"},
				{"upload_epoch", fmt.Sprintf("upload:%s-%d", a, recMs), fmt.Sprintf("upload:%s-%d", b, liveMs)},
				{"double_uuid", "sess:" + a + "-" + c, "sess:" + b + "-" + d},
			} {
				if v, r := MatchTableNameVerdict(pair[1], pair[2], opts); v == VerdictDifferent {
					if refused < 5 {
						t.Errorf("%s UUIDv4 refused (%q, %q): %q", pair[0], pair[1], pair[2], r)
					}
					refused++
				}
			}
		}
		if refused != 0 {
			t.Errorf("UUIDv4 2000 pairs (bare + embedded): %d refusals, want 0", refused)
		}
		// Static middle segment between two embedded UUIDs MUST still be refused.
		if v, r := MatchTableNameVerdict(
			"x:550e8400-1234-41d4-a716-446655440001-v1-770e8400-1234-41d4-a716-446655440002",
			"x:6ba7b810-5678-41d1-80b4-00c04fd43002-v2-8ba7b810-5678-41d1-80b4-00c04fd43003",
			opts,
		); v != VerdictDifferent {
			t.Errorf("embedded UUID with differing static middle v1/v2 = %v (%q), want VerdictDifferent", v, r)
		}

		// Same-minute UUIDv7 (shared <8hex>- prefix), same-host UUIDv1 (shared
		// -<12hex> MAC suffix), same-host/minute UUIDv6 (shared both), uppercase
		// UUIDv4, and UUIDv5 MUST all have 0 refusals (including compound forms
		// and incomplete origin index) when carrying valid clock timestamps.
		const gregorianOffset100ns = uint64(122192928000000000)
		mkUUIDv1 := func(ts time.Time, clkSeq uint16, node string) string {
			t100 := uint64(ts.UnixNano()/100) + gregorianOffset100ns
			timeLow := uint32(t100 & 0xffffffff)
			timeMid := uint16((t100 >> 32) & 0xffff)
			timeHi := uint16(((t100 >> 48) & 0x0fff) | 0x1000)
			cs := (clkSeq & 0x3fff) | 0x8000
			return fmt.Sprintf("%08x-%04x-%04x-%04x-%s", timeLow, timeMid, timeHi, cs, node)
		}
		mkUUIDv6 := func(ts time.Time, clkSeq uint16, node string) string {
			t100 := uint64(ts.UnixNano()/100) + gregorianOffset100ns
			timeHigh := uint32((t100 >> 28) & 0xffffffff)
			timeMid := uint16((t100 >> 12) & 0xffff)
			timeLow := uint16((t100 & 0x0fff) | 0x6000)
			cs := (clkSeq & 0x3fff) | 0x8000
			return fmt.Sprintf("%08x-%04x-%04x-%04x-%s", timeHigh, timeMid, timeLow, cs, node)
		}
		mkUUIDv7 := func(ts time.Time, randA uint16, randB uint64) string {
			ms := uint64(ts.UnixMilli())
			hi32 := uint32((ms >> 16) & 0xffffffff)
			lo16 := uint16(ms & 0xffff)
			verA := (randA & 0x0fff) | 0x7000
			varB := uint16(((randB >> 48) & 0x3fff) | 0x8000)
			node := randB & 0xffffffffffff
			return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", hi32, lo16, verA, varB, node)
		}
		sameMinNow := recAt.Add(5 * time.Second)
		sameMinOpts := Options{RecordedAt: recAt, Now: sameMinNow}
		sameMinIncOpts := Options{RecordedAt: recAt, Now: sameMinNow, IndexIncomplete: true}
		incOpts := opts
		incOpts.IndexIncomplete = true

		v7aFixed := mkUUIDv7(recAt, 0x100, 0x2716446655440001)
		v7bFixed := mkUUIDv7(sameMinNow, 0x200, 0x00b400c04fd43002)
		v1aFixed := mkUUIDv1(recAt, 0x2716, "00c04fd43002")
		v1bFixed := mkUUIDv1(now, 0x00b4, "00c04fd43002")
		v6aFixed := mkUUIDv6(recAt, 0x2716, "00c04fd43002")
		v6bFixed := mkUUIDv6(sameMinNow, 0x00b4, "00c04fd43002")
		for _, tc := range []struct {
			name string
			a, b string
			o, i Options
		}{
			{"v7_same_min_bare", v7aFixed, v7bFixed, sameMinOpts, sameMinIncOpts},
			{"v7_same_min_upload", fmt.Sprintf("upload:%s-%d", v7aFixed, recAt.UnixMilli()), fmt.Sprintf("upload:%s-%d", v7bFixed, sameMinNow.UnixMilli()), sameMinOpts, sameMinIncOpts},
			{"v1_same_host_sess", "sess:" + v1aFixed, "sess:" + v1bFixed, opts, incOpts},
			{"v1_same_host_double", "sess:" + v1aFixed + "-" + mkUUIDv1(recAt.Add(time.Second), 0x1111, "00c04fd43002"), "sess:" + v1bFixed + "-" + mkUUIDv1(now.Add(time.Second), 0x2222, "00c04fd43002"), opts, incOpts},
			{"v6_same_host_min", v6aFixed, v6bFixed, sameMinOpts, sameMinIncOpts},
			{"v4_upper_braced", "cart:{550E8400-1234-41D4-A716-446655440001}", "cart:{6BA7B810-5678-41D1-80B4-00C04FD43002}", opts, incOpts},
			{"v5_braced", "cart:{886313e1-1234-5372-9b90-0c9aee199e5d}", "cart:{21f7f8de-5678-5b89-8680-0195ef798b6a}", opts, incOpts},
		} {
			if v, r := MatchTableNameVerdict(tc.a, tc.b, tc.o); v == VerdictDifferent {
				t.Errorf("%s (%q, %q) = VerdictDifferent (%q), want served", tc.name, tc.a, tc.b, r)
			}
			if v, r := MatchTableNameVerdict(tc.a, tc.b, tc.i); v == VerdictDifferent {
				t.Errorf("%s (IndexIncomplete) (%q, %q) = VerdictDifferent (%q), want served", tc.name, tc.a, tc.b, r)
			}
		}
		refusedV := 0
		for i := 0; i < 500; i++ {
			off := time.Duration(i*7) * time.Millisecond
			v1a := mkUUIDv1(recAt.Add(off), uint16(rng.Intn(0x4000)), "00c04fd43002")
			v1b := mkUUIDv1(now.Add(off), uint16(rng.Intn(0x4000)), "00c04fd43002")
			v7a := mkUUIDv7(recAt.Add(off), uint16(rng.Intn(0x1000)), rng.Uint64())
			v7b := mkUUIDv7(sameMinNow.Add(off), uint16(rng.Intn(0x1000)), rng.Uint64())
			v6a := mkUUIDv6(recAt.Add(off), uint16(rng.Intn(0x4000)), "00c04fd43002")
			v6b := mkUUIDv6(sameMinNow.Add(off), uint16(rng.Intn(0x4000)), "00c04fd43002")
			for _, tc := range []struct {
				a, b string
				o    Options
			}{
				{"sess:" + v1a, "sess:" + v1b, opts},
				{v7a, v7b, sameMinOpts},
				{fmt.Sprintf("upload:%s-%d", v7a, recAt.Add(off).UnixMilli()), fmt.Sprintf("upload:%s-%d", v7b, sameMinNow.Add(off).UnixMilli()), sameMinOpts},
				{v6a, v6b, sameMinOpts},
			} {
				if v, r := MatchTableNameVerdict(tc.a, tc.b, tc.o); v == VerdictDifferent {
					if refusedV < 5 {
						t.Errorf("same-host/min UUIDv1/v6/v7 refused (%q, %q): %q", tc.a, tc.b, r)
					}
					refusedV++
				}
			}
		}
		if refusedV != 0 {
			t.Errorf("same-host/min UUIDv1/v6/v7 500x4 pairs: %d refusals, want 0", refusedV)
		}

		// R1 e0f502ec + cc table-name-t-9efc003638:
		// (1a) Sequential/mutated same-version UUIDv4 fixtures MUST stay VerdictDifferent.
		// (1b) Older (>1h, e.g. 3h startup) time-based UUIDv7/UUIDv1 and version-migrated
		//      UUIDs (v4 vs v1/v7) MUST be served with VerdictUnclear (never refused).
		nearNow := recAt.Add(100 * time.Millisecond)
		nearOpts := Options{RecordedAt: recAt, Now: nearNow}
		nearIncOpts := Options{RecordedAt: recAt, Now: nearNow, IndexIncomplete: true}
		v7NearA := mkUUIDv7(recAt, 0x1a2, 0x91c34d5e6f7a8b9c)
		v7NearB := mkUUIDv7(nearNow, 0x8f4, 0xa2d45e6f708192a3)
		v7Old3hA := mkUUIDv7(recAt.Add(-3*time.Hour), 0x1a2, 0x91c34d5e6f7a8b9c)
		v7Old3hB := mkUUIDv7(nearNow.Add(-3*time.Hour), 0x8f4, 0xa2d45e6f708192a3)
		v1Old3hA := mkUUIDv1(recAt.Add(-3*time.Hour), 0x2716, "00c04fd43002")
		v1Old3hB := mkUUIDv1(now.Add(-3*time.Hour), 0x00b4, "00c04fd43002")

		for _, p := range [][2]string{
			{"sess:550e8400-e29b-41d4-a716-4466554400a1", "sess:550e8400-e29b-41d4-a716-4466554400a2"},
			{"sess:{550e8400-e29b-41d4-a716-446655440001}|" + v7NearA, "sess:{550e8400-e29b-41d4-a716-446655440002}|" + v7NearB},
			{"upload:" + v7NearA + "-alpha", "upload:" + v7NearB + "-beta"},
		} {
			for _, o := range []Options{nearOpts, nearIncOpts} {
				if v, r := MatchTableNameVerdict(p[0], p[1], o); v != VerdictDifferent {
					t.Errorf("R1 UUID refuse (inc=%v %q, %q) = (%v, %q), want VerdictDifferent", o.IndexIncomplete, p[0], p[1], v, r)
				}
			}
		}

		// Older (>1h) startup UUIDs (v7, v1) and version-migrated pairs (v4 -> v1/v7)
		// MUST be served as VerdictUnclear (one notice, never VerdictDifferent).
		for _, tc := range []struct {
			a, b string
			o, i Options
		}{
			{"instance:" + v7Old3hA + ":state", "instance:" + v7Old3hB + ":state", nearOpts, nearIncOpts},
			{"sess:{" + v7Old3hA + "}", "sess:{" + v7Old3hB + "}", nearOpts, nearIncOpts},
			{"instance:" + v1Old3hA + ":state", "instance:" + v1Old3hB + ":state", opts, incOpts},
			{"sess:550e8400-e29b-41d4-a716-446655440001", "sess:" + v1aFixed, opts, incOpts},
			{"sess:550e8400-e29b-41d4-a716-446655440001", "sess:" + v7NearB, nearOpts, nearIncOpts},
		} {
			for _, o := range []Options{tc.o, tc.i} {
				if v, r := MatchTableNameVerdict(tc.a, tc.b, o); v != VerdictUnclear {
					t.Errorf("cc UUID unclear (inc=%v %q, %q) = (%v, %q), want VerdictUnclear", o.IndexIncomplete, tc.a, tc.b, v, r)
				}
			}
		}

		// (2) Compound & braced same-minute/same-host UUIDs + (3) adjacent UUIDs across '|'.
		for _, tc := range []struct {
			a, b string
			o, i Options
		}{
			{fmt.Sprintf("upload:%s-%d", v7NearA, recAt.UnixMilli()), fmt.Sprintf("upload:%s-%d", v7NearB, nearNow.UnixMilli()), nearOpts, nearIncOpts},
			{fmt.Sprintf("sess:%d-%s", recAt.UnixMilli(), v1aFixed), fmt.Sprintf("sess:%d-%s", now.UnixMilli(), v1bFixed), opts, incOpts},
			{"sess:" + v6aFixed + "-" + mkUUIDv6(recAt.Add(time.Second), 0x1111, "00c04fd43002"), "sess:" + v6bFixed + "-" + mkUUIDv6(sameMinNow.Add(time.Second), 0x2222, "00c04fd43002"), sameMinOpts, sameMinIncOpts},
			{"cart:{" + v7NearA + "}", "cart:{" + v7NearB + "}", nearOpts, nearIncOpts},
			{"cart:{" + v1aFixed + "}", "cart:{" + v1bFixed + "}", opts, incOpts},
			{"cart:{" + v6aFixed + "}", "cart:{" + v6bFixed + "}", sameMinOpts, sameMinIncOpts},
			{"sess:{550e8400-e29b-41d4-a716-446655440001}|" + v7NearA, "sess:{550e8400-e29b-41d4-a716-446655440001}|" + v7NearB, nearOpts, nearIncOpts},
		} {
			for _, o := range []Options{tc.o, tc.i} {
				if v, r := MatchTableNameVerdict(tc.a, tc.b, o); v == VerdictDifferent {
					t.Errorf("R1 UUID serve (inc=%v %q, %q) = VerdictDifferent (%q), want served", o.IndexIncomplete, tc.a, tc.b, r)
				}
			}
		}

		// R1 97017510: braced known-value keys MUST stay refused (never bypassed by outer {} unwrap).
		knownSet := map[string]bool{
			"aB3dE5fG7hI9": true,
			"ab12-cd34":    true,
			"a1b2c3d4":     true,
			"3k9fq":        true,
			"{tok99a1b2}":  true,
		}
		knownOpts := Options{
			RecordedAt:   recAt,
			Now:          now,
			IsKnownValue: func(s string) bool { return knownSet[s] },
		}
		knownIncOpts := knownOpts
		knownIncOpts.IndexIncomplete = true
		for _, p := range [][2]string{
			{"cart:{aB3dE5fG7hI9}", "cart:{zY9wX7vU5tS3}"},
			{"cart:{ab12-cd34}", "cart:{ef56-gh78}"},
			{"cart:{a1b2c3d4}", "cart:{e5f60789}"},
			{"cart:{3k9fq}", "cart:{x7m2pa}"},
			{"x:{tok99a1b2}|y", "x:{tok88c3d4}|y"},
		} {
			for _, o := range []Options{knownOpts, knownIncOpts} {
				if v, r := MatchTableNameVerdict(p[0], p[1], o); v != VerdictDifferent {
					t.Errorf("R1 braced known-value refuse (inc=%v %q, %q) = (%v, %q), want VerdictDifferent", o.IndexIncomplete, p[0], p[1], v, r)
				}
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
		// R1 Blocker 3: equal-length word+digit & word+digit vs plain word across non-dot delimiters.
		{"user:alpha1", "user:gamma2"},
		{"user:admin1", "user:guest2"},
		{"alice1@example.com", "admin2@example.com"},
		{"user1@example.com", "test2@example.com"},
		{"job:tenant1", "job:region2"},
		{"cache:customers1", "cache:inventory2"},
		{"tmp_orders2020", "tmp_events2021"},
		{"app:ORDER10001", "app:EVENT20002"},
		{"user:alice1", "user:robert"},
		// R1 Blocker 3: diff-by-1 word+digit vs plain word.
		{"alice1@example.com", "charlie@example.com"},
		{"user:admin1", "user:manager"},
		{"user:user1", "user:robert"},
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

	// Walk B-2: multi-part keys (<epoch>-<code>, <epoch>_<code>, <code>_<code>)
	// where one random base36 code happens to be all-letters must stay served.
	t.Run("walk_b2_multipart_epoch_and_double_code", func(t *testing.T) {
		for _, p := range [][2]string{
			{"job:1766554800123-k3j9x2a", "job:1766641200456-mapolet"},
			{"job:1766554800123_k3j9x2a", "job:1766641200456_mapolet"},
			{"job:k3j9x2a_m8p2q4r", "job:mapolet_n7w3x9z"},
		} {
			if v, r := MatchTableNameVerdict(p[0], p[1], opts); v == VerdictDifferent {
				t.Errorf("multi-part code (%q, %q) = VerdictDifferent (%q), want served", p[0], p[1], r)
			}
		}
		rng := rand.New(rand.NewSource(2026122588))
		const b36 = "0123456789abcdefghijklmnopqrstuvwxyz"
		genB36 := func(n int) string {
			buf := make([]byte, n)
			for i := range buf {
				buf[i] = b36[rng.Intn(len(b36))]
			}
			return string(buf)
		}
		refused := 0
		for i := 0; i < 1000; i++ {
			c1, c2 := genB36(6+rng.Intn(2)), genB36(6+rng.Intn(2))
			c3, c4 := genB36(7), genB36(7)
			if c1 == c2 || c3 == c4 {
				continue
			}
			if (!mixesAlphaDigit(c1) && !mixesAlphaDigit(c2)) || (!mixesAlphaDigit(c3) && !mixesAlphaDigit(c4)) {
				continue
			}
			rMs := recAt.UnixMilli() + int64(i*13)
			lMs := now.UnixMilli() + int64(i*13)
			for _, pair := range [][2]string{
				{fmt.Sprintf("job:%d-%s", rMs, c1), fmt.Sprintf("job:%d-%s", lMs, c2)},
				{fmt.Sprintf("job:%d_%s", rMs, c1), fmt.Sprintf("job:%d_%s", lMs, c2)},
				{"job:" + c1 + "_" + c3, "job:" + c2 + "_" + c4},
			} {
				if v, r := MatchTableNameVerdict(pair[0], pair[1], opts); v == VerdictDifferent {
					if refused < 5 {
						t.Errorf("multi-part base36 refused (%q, %q): %q", pair[0], pair[1], r)
					}
					refused++
				}
			}
		}
		if refused > 2 {
			t.Errorf("multi-part base36 1000x3 pairs: %d refusals, want <=2", refused)
		}
	})

	// Colon-less Redis keys (Laravel default prefix, dotted room codes,
	// underscore/hyphen prefixes) with SQLName=false must keep 0 refusals
	// across B1 short-code generators, while abbreviated 4-consonant SQL
	// names like tblPrdWorkflow vs tblCstTranscript stay VerdictDifferent.
	t.Run("colonless_redis_keys_and_4consonant_abbrev_table_guard", func(t *testing.T) {
		for _, p := range [][2]string{
			{"laravel_database_laravel_cache_room.K7P2QX", "laravel_database_laravel_cache_room.BWXHTR"},
			{"room.K7P2QX", "room.BWXHTR"},
			{"otp_xkqd42", "otp_bwmrt7"},
			{"job_xkqd42", "job_bwmrt7"},
			{"job-xkqd42", "job-bwmrt7"},
		} {
			if v, r := MatchTableNameVerdict(p[0], p[1], opts); v == VerdictDifferent {
				t.Errorf("colon-less Redis key (%q, %q) = VerdictDifferent (%q), want served", p[0], p[1], r)
			}
			if v, r := MatchTableNameVerdict(p[1], p[0], opts); v == VerdictDifferent {
				t.Errorf("colon-less Redis key rev (%q, %q) = VerdictDifferent (%q), want served", p[1], p[0], r)
			}
		}

		// B1 generators with colon-less prefixes: 0 refusals required.
		const upperAlnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
		const lowerB36 = "0123456789abcdefghijklmnopqrstuvwxyz"
		rng := rand.New(rand.NewSource(2026122599))
		genFrom := func(alpha string, n int) string {
			b := make([]byte, n)
			for i := range b {
				b[i] = alpha[rng.Intn(len(alpha))]
			}
			return string(b)
		}
		for _, prefix := range []string{"job_", "job-", "room.", "laravel_database_laravel_cache_room."} {
			refused := 0
			for i := 0; i < 500; i++ {
				a := genFrom(upperAlnum, 6)
				b := genFrom(upperAlnum, 6)
				if a != b && (mixesAlphaDigit(a) || mixesAlphaDigit(b)) {
					if v, r := MatchTableNameVerdict(prefix+a, prefix+b, opts); v == VerdictDifferent {
						if refused < 3 {
							t.Errorf("B1 colonless upper %q (%q, %q) refused: %q", prefix, a, b, r)
						}
						refused++
					}
				}
				c := genFrom(lowerB36, 6+rng.Intn(2))
				d := genFrom(lowerB36, 6+rng.Intn(2))
				if c != d && (mixesAlphaDigit(c) || mixesAlphaDigit(d)) {
					if v, r := MatchTableNameVerdict(prefix+c, prefix+d, opts); v == VerdictDifferent {
						if refused < 3 {
							t.Errorf("B1 colonless b36 %q (%q, %q) refused: %q", prefix, c, d, r)
						}
						refused++
					}
				}
			}
			if refused != 0 {
				t.Errorf("B1 colonless prefix %q: %d refusals, want 0", prefix, refused)
			}
		}

		// Fix-along 1: abbreviated names with a 4-consonant English word
		// (tblPrdWorkflow vs tblCstTranscript) must stay VerdictDifferent.
		for _, o := range []Options{opts, {RecordedAt: recAt, Now: now, SQLName: true}} {
			if v, r := MatchTableNameVerdict("tblPrdWorkflow", "tblCstTranscript", o); v != VerdictDifferent {
				t.Errorf("MatchTableNameVerdict(tblPrdWorkflow, tblCstTranscript, SQLName=%v) = (%v, %q), want VerdictDifferent", o.SQLName, v, r)
			}
			if v, r := MatchTableNameVerdict("tblCstTranscript", "tblPrdWorkflow", o); v != VerdictDifferent {
				t.Errorf("MatchTableNameVerdict(tblCstTranscript, tblPrdWorkflow, SQLName=%v) = (%v, %q), want VerdictDifferent", o.SQLName, v, r)
			}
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
			// Walk F4: limiter key hour in IST (UTC+5:30 -> 14:59 UTC = 20:29 IST, 09:12 UTC = 14:42 IST).
			{"quota:u1:20", "quota:u1:14"},
			{"rl:u1:20", "rl:u1:14"},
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
			{"events_2020-12-24", "events_2020-12-25"},
			{"attendance:24-12-2020", "attendance:25-12-2020"},
			{"user:24", "user:25"},
			{"events_2020-12-24_10", "events_2020-12-24_11"},
			{"hits:2020:12:24:10", "hits:2020:12:24:11"},
			{"events_2020_12_24_10_01", "events_2020_12_24_10_02"},
			// R1 Fix-Along 5: unlisted historical date+time delimiter layouts.
			{"hits:2020:12:24:10:01", "hits:2020:12:24:10:02"},
			{"events_2020-12-24-10", "events_2020-12-24-11"},
			{"events_2020-12-24_10_01", "events_2020-12-24_10_02"},
			{"events:2020:12:24:hour:10", "events:2020:12:24:hour:11"},
		}
		for _, p := range refuse {
			v, r := MatchTableNameVerdict(p[0], p[1], opts)
			if v != VerdictDifferent {
				t.Errorf("B2 refuse (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
			}
		}
		// leaderboard:2020:51 vs :52 and events:2020:01 vs :02 refuse when clock is not on those exact minutes.
		if v, r := MatchTableNameVerdict("leaderboard:2020:51", "leaderboard:2020:52", opts); v != VerdictDifferent {
			t.Errorf("B2 refuse leaderboard:2020:51->52 = (%v, %q), want VerdictDifferent", v, r)
		}
		if v, r := MatchTableNameVerdict("events:2020:01", "events:2020:02", opts); v != VerdictDifferent {
			t.Errorf("B2 refuse events:2020:01->02 = (%v, %q), want VerdictDifferent", v, r)
		}
		// cc1 Blocker 2: fixed-window limiter keys rl:<id>:<minute> with id in 1970..2100 must be served when minute matches clock.
		rlMin37to41 := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 37, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 10, 41, 0, 0, time.UTC),
		}
		if v, r := MatchTableNameVerdict("rl:2001:37", "rl:2001:41", rlMin37to41); v != VerdictUnclear {
			t.Errorf("B2 rl:2001:37->41 got (%v, %q), want VerdictUnclear", v, r)
		}
		rlMin07to12 := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 7, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 10, 12, 0, 0, time.UTC),
		}
		if v, r := MatchTableNameVerdict("rl:2001:07", "rl:2001:12", rlMin07to12); v != VerdictUnclear {
			t.Errorf("B2 rl:2001:07->12 got (%v, %q), want VerdictUnclear", v, r)
		}
		usageHr14to17 := Options{
			RecordedAt: time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 17, 0, 0, 0, time.UTC),
		}
		if v, r := MatchTableNameVerdict("usage:2001:14", "usage:2001:17", usageHr14to17); v != VerdictUnclear {
			t.Errorf("B2 usage:2001:14->17 got (%v, %q), want VerdictUnclear", v, r)
		}
		// R1 Blocker 1 + cc1 Blocker 2: unpadded 6-char YYYY:D clock units (1..9).
		if v, r := MatchTableNameVerdict("rl:2001:14", "rl:2001:9", opts); v != VerdictUnclear {
			t.Errorf("B2 rl:2001:14->9 got (%v, %q), want VerdictUnclear", v, r)
		}
		rlMin7to14 := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 7, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 10, 14, 0, 0, time.UTC),
		}
		if v, r := MatchTableNameVerdict("rl:2001:7", "rl:2001:14", rlMin7to14); v != VerdictUnclear {
			t.Errorf("B2 rl:2001:7->14 got (%v, %q), want VerdictUnclear", v, r)
		}
		rlMin9to41 := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 9, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 10, 41, 0, 0, time.UTC),
		}
		if v, r := MatchTableNameVerdict("rl:2001:9", "rl:2001:41", rlMin9to41); v != VerdictUnclear {
			t.Errorf("B2 rl:2001:9->41 got (%v, %q), want VerdictUnclear", v, r)
		}
		rlMin41to9 := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 41, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 10, 9, 0, 0, time.UTC),
		}
		if v, r := MatchTableNameVerdict("rl:2001:41", "rl:2001:9", rlMin41to9); v != VerdictUnclear {
			t.Errorf("B2 rl:2001:41->9 got (%v, %q), want VerdictUnclear", v, r)
		}
		usageHr9to17 := Options{
			RecordedAt: time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 17, 0, 0, 0, time.UTC),
		}
		if v, r := MatchTableNameVerdict("usage:2001:9", "usage:2001:17", usageHr9to17); v != VerdictUnclear {
			t.Errorf("B2 usage:2001:9->17 got (%v, %q), want VerdictUnclear", v, r)
		}
		if v, r := MatchTableNameVerdict("usage:2001:14", "usage:2001:9", opts); v != VerdictUnclear {
			t.Errorf("B2 usage:2001:14->9 got (%v, %q), want VerdictUnclear", v, r)
		}
		if v, r := MatchTableNameVerdict("leaderboard:2020:9", "leaderboard:2020:41", opts); v != VerdictDifferent {
			t.Errorf("B2 leaderboard:2020:9->41 off-clock got (%v, %q), want VerdictDifferent", v, r)
		}
		// R1 Blocker 4: multi-segment full prefix preservation across splits.
		if v, r := MatchTableNameVerdict("sess:550e8400-e29b-41d4-a716-446655440001:ratelimit:orders:59", "sess:6ba7b810-9dad-41d1-80b4-00c04fd43002:ratelimit:orders:12", opts); v == VerdictDifferent {
			t.Errorf("B2 multi-seg ratelimit:orders got (%v, %q), want served", v, r)
		}
		// Also test delta=+1h (10:00Z -> 11:00Z), delta=+1m (10:01Z -> 10:02Z),
		// and delta=+1m at :51 -> :52 so historical stamps & entity IDs never leak!
		delta1h := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC),
		}
		if v, r := MatchTableNameVerdict("events:550e8400-e29b-41d4-a716-446655440001:2020:12:24:10", "events:6ba7b810-9dad-41d1-80b4-00c04fd43002:2020:12:24:11", delta1h); v != VerdictDifferent {
			t.Errorf("B2 multi-seg historical 2020 got (%v, %q), want VerdictDifferent", v, r)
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
			// R1 Blocker 4: recursive coarse split preserves outer stats:hour: hint.
			{"stats:hour:24:17", "stats:hour:25:18"},
			{"sess:550e8400-e29b-41d4-a716-446655440001:stats:hour:24:17", "sess:6ba7b810-9dad-41d1-80b4-00c04fd43002:stats:hour:25:18"},
		} {
			v, r := MatchTableNameVerdict(p[0], p[1], laOpts)
			if v == VerdictDifferent {
				t.Errorf("B2 LA (%q, %q) = VerdictDifferent (%q), want served", p[0], p[1], r)
			}
		}

		// R1 Blocker 4: recursive splits preserve entity-noun context (cross-entity leak closed).
		min12to13 := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 12, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 10, 13, 0, 0, time.UTC),
		}
		for _, p := range [][2]string{
			{"user:12:550e8400-e29b-41d4-a716-446655440001", "user:13:6ba7b810-9dad-41d1-80b4-00c04fd43002"},
			{"sess:550e8400-e29b-41d4-a716-446655440001:user:12", "sess:6ba7b810-9dad-41d1-80b4-00c04fd43002:user:13"},
			{"tenant_12_550e8400-e29b-41d4-a716-446655440001", "tenant_13_6ba7b810-9dad-41d1-80b4-00c04fd43002"},
			{"user:12|1766554800123", "user:13|1766641200456"},
		} {
			if v, r := MatchTableNameVerdict(p[0], p[1], min12to13); v != VerdictDifferent {
				t.Errorf("B2 recursive entity-ctx refuse (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
			}
		}
	})

	t.Run("iso_date_range_keys_walk_blocker2", func(t *testing.T) {
		// Walk Blocker 2: rolling YYYY-MM-DD date ranges in cache/analytics keys.
		dec24to25 := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
		}
		for _, tc := range []struct {
			name string
			a, b string
			opts Options
		}{
			{
				name: "last_7d_underscore",
				a:    "sales:2026-12-17_2026-12-24",
				b:    "sales:2026-12-18_2026-12-25",
				opts: dec24to25,
			},
			{
				name: "last_7d_colon",
				a:    "sales:2026-12-17:2026-12-24",
				b:    "sales:2026-12-18:2026-12-25",
				opts: dec24to25,
			},
			{
				name: "last_7d_dash_delim",
				a:    "sales:2026-12-17-2026-12-24",
				b:    "sales:2026-12-18-2026-12-25",
				opts: dec24to25,
			},
			{
				name: "last_week_mon_sun",
				a:    "report:2026-12-14_2026-12-20",
				b:    "report:2026-12-21_2026-12-27",
				opts: Options{
					RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
					Now:        time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC),
				},
			},
			{
				name: "month_boundary_7d",
				a:    "sales:2026-12-24_2026-12-31",
				b:    "sales:2026-12-25_2027-01-01",
				opts: Options{
					RecordedAt: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC),
					Now:        time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC),
				},
			},
			{
				name: "month_to_date",
				a:    "mtd:2026-12-01_2026-12-24",
				b:    "mtd:2026-12-01_2026-12-25",
				opts: dec24to25,
			},
			{
				name: "month_to_date_cross_month",
				a:    "mtd:2026-12-01_2026-12-24",
				b:    "mtd:2027-01-01_2027-01-05",
				opts: Options{
					RecordedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
					Now:        time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC),
				},
			},
		} {
			v, r := MatchTableNameVerdict(tc.a, tc.b, tc.opts)
			if v == VerdictDifferent {
				t.Errorf("B2 date range %s (%q, %q) = VerdictDifferent (%q), want served", tc.name, tc.a, tc.b, r)
			}
		}

		// Static historical date ranges (far from RecordedAt/Now) and different entities MUST stay refused!
		for _, p := range [][2]string{
			{"sales:2020-01-01_2020-01-07", "sales:2020-02-01_2020-02-07"},
			{"sales:2026-12-17_2026-12-24", "refunds:2026-12-18_2026-12-25"},
			{"sales:2026-12-17_2026-12-24", "sales:2026-12-18_2026-12-30"},
		} {
			if v, r := MatchTableNameVerdict(p[0], p[1], dec24to25); v != VerdictDifferent {
				t.Errorf("B2 date range refuse (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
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
		{"refresh:" + jwtNoUnder + ":meta", "refresh:" + jwtTwoUnder + ":meta"},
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
		// Walk F1: URL path with >=5-digit numeric segment must NOT be treated as base64.
		{"cache:/api/v1/orderItems/10045", "cache:/api/v1/userProfiles/10045"},
		{"cache:/Api/v1/Customers/Orders/Recent", "cache:/Api/v2/Products/Reviews/Latest"},
	}
	for _, p := range refuse {
		v, r := MatchTableNameVerdict(p[0], p[1], opts)
		if v != VerdictDifferent {
			t.Errorf("B3 refuse (%q, %q) = (%v, %q), want VerdictDifferent", p[0], p[1], v, r)
		}
	}
}
