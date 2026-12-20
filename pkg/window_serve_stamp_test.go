package pkg

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestStampConfigMockForTimestampWindow_MatchesFilterByTimeStampPerRule pins
// StampConfigMockForTimestampWindow rule-for-rule against
// filterByTimeStampInFlightAwareMode (as called by
// FilterConfigMocksTierAwareNoDeepCopy: inFlightFrom=zero, strictWindow=false,
// edgeWindows=nil). Every reachable serveRule has a dedicated row whose rule is
// asserted explicitly so a later change to either switch cannot drift silently.
func TestStampConfigMockForTimestampWindow_MatchesFilterByTimeStampPerRule(t *testing.T) {
	firstStart := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	winStart := firstStart.Add(30 * time.Second)
	winEnd := winStart.Add(10 * time.Second)

	cloneMock := func(src *models.Mock) *models.Mock {
		if src == nil {
			return nil
		}
		cp := src.ShallowCopy()
		if src.Spec.Metadata != nil {
			cp.Spec.Metadata = make(map[string]string, len(src.Spec.Metadata))
			for k, v := range src.Spec.Metadata {
				cp.Spec.Metadata[k] = v
			}
		}
		return cp
	}

	makeReadThrough := func() *models.Mock {
		m := &models.Mock{
			Name: "rt-http",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://example.local/cfg"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
				ReqTimestampMock: winEnd.Add(20 * time.Second),
				ResTimestampMock: winEnd.Add(21 * time.Second),
			},
		}
		if !models.MarkReadThrough(m) {
			t.Fatal("MarkReadThrough returned false for valid GET 200 mock")
		}
		return m
	}

	type row struct {
		name           string
		mk             *models.Mock
		strictPerCall  bool
		afterTime      time.Time
		beforeTime     time.Time
		firstStart     time.Time
		wantRule       serveRule
		checkRule      bool
		wantInclude    bool
		wantFiltered   bool
		wantIsFiltered bool
		wantLifetime   models.Lifetime
	}

	rows := []row{
		{
			name: "ruleWindowBoundDropped",
			mk: &models.Mock{
				Name: "wb-drop",
				Kind: models.ConnectionFailure,
				Spec: models.MockSpec{
					ReqTimestampMock: winEnd.Add(5 * time.Second),
					ResTimestampMock: winEnd.Add(6 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			},
			strictPerCall: false,
			afterTime:     winStart,
			beforeTime:    winEnd,
			firstStart:    firstStart,
			wantRule:      ruleWindowBoundDropped,
			checkRule:     true,
			wantInclude:   false,
		},
		{
			name: "ruleWindowBoundInWindow",
			mk: &models.Mock{
				Name: "wb-inwin",
				Kind: models.ConnectionFailure,
				Spec: models.MockSpec{
					ReqTimestampMock: winStart.Add(2 * time.Second),
					ResTimestampMock: winStart.Add(3 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			},
			strictPerCall:  false,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleWindowBoundInWindow,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   true,
			wantIsFiltered: true,
			wantLifetime:   models.LifetimePerTest,
		},
		{
			name: "ruleWindowBoundStartup",
			mk: &models.Mock{
				Name: "wb-startup",
				Kind: models.ConnectionFailure,
				Spec: models.MockSpec{
					ReqTimestampMock: firstStart.Add(-5 * time.Second),
					ResTimestampMock: firstStart.Add(-4 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			},
			strictPerCall:  false,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleWindowBoundStartup,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   true,
			wantIsFiltered: true,
			wantLifetime:   models.LifetimePerTest,
		},
		{
			name:           "ruleStartup_readThrough",
			mk:             makeReadThrough(),
			strictPerCall:  false,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleStartup,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   true,
			wantIsFiltered: true,
			wantLifetime:   models.LifetimePerTest,
		},
		{
			name: "ruleUntimed",
			mk: &models.Mock{
				Name: "untimed",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: winEnd.Add(15 * time.Second),
					ResTimestampMock: time.Time{},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			},
			strictPerCall:  false,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleUntimed,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   true,
			wantIsFiltered: true,
			wantLifetime:   models.LifetimeSession,
		},
		{
			name: "ruleSessionLifetime_session",
			mk: &models.Mock{
				Name: "sess-lt",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: winStart.Add(1 * time.Second),
					ResTimestampMock: winStart.Add(2 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			},
			strictPerCall:  false,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleSessionLifetime,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   false,
			wantIsFiltered: false,
			wantLifetime:   models.LifetimeSession,
		},
		{
			name: "ruleSessionLifetime_connection",
			mk: &models.Mock{
				Name: "conn-lt",
				Kind: models.MySQL,
				Spec: models.MockSpec{
					ReqTimestampMock: winStart.Add(1 * time.Second),
					ResTimestampMock: winStart.Add(2 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeConnection},
			},
			strictPerCall:  true,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleSessionLifetime,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   false,
			wantIsFiltered: false,
			wantLifetime:   models.LifetimeConnection,
		},
		{
			name: "ruleAnsweredBeforeAsked",
			mk: &models.Mock{
				Name: "skew-drop",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: winStart.Add(5 * time.Second),
					ResTimestampMock: winStart.Add(4 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			strictPerCall:  false,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleInWindow,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   true,
			wantIsFiltered: true,
			wantLifetime:   models.LifetimePerTest,
		},
		{
			name: "ruleTaggedConfig",
			mk: &models.Mock{
				Name: "tagged-cfg",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "config"},
					ReqTimestampMock: winStart.Add(2 * time.Second),
					ResTimestampMock: winStart.Add(3 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			strictPerCall:  false,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleTaggedConfig,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   false,
			wantIsFiltered: false,
			wantLifetime:   models.LifetimeSession,
		},
		{
			name: "ruleTaggedConnection",
			mk: &models.Mock{
				Name: "tagged-conn",
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "connection"},
					ReqTimestampMock: winStart.Add(2 * time.Second),
					ResTimestampMock: winStart.Add(3 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			strictPerCall:  false,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleTaggedConnection,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   false,
			wantIsFiltered: false,
			wantLifetime:   models.LifetimeConnection,
		},
		{
			name: "ruleInWindow_statedPerTest",
			mk: &models.Mock{
				Name: "stated-inwin",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{models.MetadataLifetimeKey: "perTest"},
					ReqTimestampMock: winStart.Add(2 * time.Second),
					ResTimestampMock: winStart.Add(3 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			strictPerCall:  false,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleInWindow,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   true,
			wantIsFiltered: true,
			wantLifetime:   models.LifetimePerTest,
		},
		{
			name: "ruleStartup_preFirstWindow",
			mk: &models.Mock{
				Name: "pre-first",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{models.MetadataLifetimeKey: "perTest"},
					ReqTimestampMock: firstStart.Add(-10 * time.Second),
					ResTimestampMock: firstStart.Add(-9 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			strictPerCall:  false,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleStartup,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   true,
			wantIsFiltered: true,
			wantLifetime:   models.LifetimePerTest,
		},
		{
			name: "ruleOutOfWindow_statedPerTest_lax",
			mk: &models.Mock{
				Name: "stated-out",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{models.MetadataLifetimeKey: "perTest"},
					ReqTimestampMock: winEnd.Add(15 * time.Second),
					ResTimestampMock: winEnd.Add(16 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			strictPerCall: false,
			afterTime:     winStart,
			beforeTime:    winEnd,
			firstStart:    firstStart,
			wantRule:      ruleOutOfWindow,
			checkRule:     true,
			wantInclude:   false,
		},
		{
			name: "ruleOutOfWindow_unstated_strict",
			mk: &models.Mock{
				Name: "unstated-out-strict",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: winEnd.Add(15 * time.Second),
					ResTimestampMock: winEnd.Add(16 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			strictPerCall: true,
			afterTime:     winStart,
			beforeTime:    winEnd,
			firstStart:    firstStart,
			wantRule:      ruleOutOfWindow,
			checkRule:     true,
			wantInclude:   false,
		},
		{
			name: "ruleLaxPromoted_unstated_lax",
			mk: &models.Mock{
				Name: "unstated-out-lax",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: winEnd.Add(15 * time.Second),
					ResTimestampMock: winEnd.Add(16 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			},
			strictPerCall:  false,
			afterTime:      winStart,
			beforeTime:     winEnd,
			firstStart:     firstStart,
			wantRule:       ruleLaxPromoted,
			checkRule:      true,
			wantInclude:    true,
			wantFiltered:   false,
			wantIsFiltered: false,
			wantLifetime:   models.LifetimePerTest,
		},
		{
			name: "zeroWindow_passthrough",
			mk: &models.Mock{
				Name: "zero-win",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: winStart.Add(1 * time.Second),
					ResTimestampMock: winStart.Add(2 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, IsFiltered: false},
			},
			strictPerCall:  false,
			afterTime:      time.Time{},
			beforeTime:     winEnd,
			firstStart:     firstStart,
			checkRule:      false,
			wantInclude:    true,
			wantFiltered:   true,
			wantIsFiltered: false,
			wantLifetime:   models.LifetimeSession,
		},
	}

	// Nil mock guard.
	if inc, filt := StampConfigMockForTimestampWindow(zap.NewNop(), nil, winStart, winEnd, false, firstStart); inc || filt {
		t.Fatalf("nil mock: got (%v, %v), want (false, false)", inc, filt)
	}

	ctx := context.Background()
	logger := zap.NewNop()

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			if tc.checkRule {
				gotRule := serveRuleOf(nil, cloneMock(tc.mk), ServeWindow{
					Start:         tc.afterTime,
					End:           tc.beforeTime,
					FirstStart:    tc.firstStart,
					StrictPerCall: tc.strictPerCall,
				})
				if gotRule != tc.wantRule {
					t.Fatalf("serveRuleOf = %v, want %v", gotRule, tc.wantRule)
				}
			}

			stampCopy := cloneMock(tc.mk)
			gotInc, gotFiltPart := StampConfigMockForTimestampWindow(logger, stampCopy, tc.afterTime, tc.beforeTime, tc.strictPerCall, tc.firstStart)

			filterCopy := cloneMock(tc.mk)
			fSlice, uSlice := filterByTimeStampInFlightAwareMode(
				ctx, logger, []*models.Mock{filterCopy},
				tc.afterTime, tc.beforeTime, tc.strictPerCall, tc.firstStart,
				time.Time{}, false, nil, mockCopyInPlace,
			)
			refInc := len(fSlice)+len(uSlice) == 1
			refFiltPart := len(fSlice) == 1

			if gotInc != tc.wantInclude || refInc != tc.wantInclude {
				t.Fatalf("include mismatch: stamp=%v filter=%v want=%v", gotInc, refInc, tc.wantInclude)
			}
			if !gotInc {
				return
			}
			if gotFiltPart != tc.wantFiltered || refFiltPart != tc.wantFiltered {
				t.Fatalf("filteredPartition mismatch: stamp=%v filter=%v want=%v", gotFiltPart, refFiltPart, tc.wantFiltered)
			}
			var refMock *models.Mock
			if len(fSlice) == 1 {
				refMock = fSlice[0]
			} else {
				refMock = uSlice[0]
			}
			if stampCopy.TestModeInfo.IsFiltered != refMock.TestModeInfo.IsFiltered || stampCopy.TestModeInfo.IsFiltered != tc.wantIsFiltered {
				t.Fatalf("IsFiltered mismatch: stamp=%v filter=%v want=%v",
					stampCopy.TestModeInfo.IsFiltered, refMock.TestModeInfo.IsFiltered, tc.wantIsFiltered)
			}
			if stampCopy.TestModeInfo.Lifetime != refMock.TestModeInfo.Lifetime || stampCopy.TestModeInfo.Lifetime != tc.wantLifetime {
				t.Fatalf("Lifetime mismatch: stamp=%v filter=%v want=%v",
					stampCopy.TestModeInfo.Lifetime, refMock.TestModeInfo.Lifetime, tc.wantLifetime)
			}
		})
	}
}
