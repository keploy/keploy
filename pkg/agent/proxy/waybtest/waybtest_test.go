package waybtest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/waybtest"
	"go.keploy.io/server/v3/pkg/models"
)

const wayBRefKind = models.Kind("WayBRef")

type refPayload struct {
	Login    string `json:"login"`
	Database string `json:"db"`
	Worker   string `json:"worker"`
	Kind     string `json:"kind"`
	Seq      int    `json:"seq"`
	BatchIDs []int  `json:"batch_ids,omitempty"`
	Pad      string `json:"pad,omitempty"`
}

func encodeRefReq(p refPayload) []byte {
	b, _ := json.Marshal(p)
	return b
}

func decodeRefReq(m *models.Mock) (refPayload, bool) {
	if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
		return refPayload{}, false
	}
	var p refPayload
	if err := json.Unmarshal([]byte(m.Spec.GenericRequests[0].Message[0].Data), &p); err != nil {
		return refPayload{}, false
	}
	return p, true
}

func refRequestKeys(m *models.Mock) []string {
	p, ok := decodeRefReq(m)
	if !ok {
		return nil
	}
	if p.Kind == waybtest.CallChangedWrite.String() {
		return []string{fmt.Sprintf("giant:%s:%s", p.Login, p.Database)}
	}
	return []string{fmt.Sprintf("op:%s:%s:%s:%s", p.Login, p.Database, p.Worker, p.Kind)}
}

type refFaults struct {
	leakDecodeCache bool
	skipMarkUsed    bool
	pinOnStream     bool
	dropNoFitOnDisk bool
	stealOtherOnAAB bool
}

func newRefAdapter(t *testing.T, faults refFaults) waybtest.Adapter {
	t.Helper()
	t.Cleanup(models.RegisterRequestKeys(wayBRefKind, refRequestKeys))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(wayBRefKind))

	pad := strings.Repeat("x", 512)
	var leakMu sync.Mutex
	leakedCache := make(map[*models.Mock][]byte)

	spentBgSet := func(db *proxy.MockManager) map[string]struct{} {
		bg := db.SpentBackground(wayBRefKind)
		if len(bg) == 0 {
			return nil
		}
		set := make(map[string]struct{}, len(bg))
		for _, sm := range bg {
			if sm != nil && sm.Name != "" {
				set[sm.Name] = struct{}{}
			}
		}
		return set
	}

	isUsedName := func(db *proxy.MockManager, bg map[string]struct{}, name string) bool {
		if name == "" {
			return false
		}
		if db.MockSpent(name) || db.IsOutsidePoolUsed(name) {
			return true
		}
		if bg != nil {
			_, ok := bg[name]
			return ok
		}
		return false
	}

	markUsed := func(db *proxy.MockManager, m *models.Mock) {
		if m == nil || m.Name == "" {
			return
		}
		db.MarkMockAsUsed(*m)
	}

	matchesCall := func(call waybtest.CallSpec, p refPayload) bool {
		if p.Login != call.Login || p.Database != call.Database {
			return false
		}
		switch call.Kind {
		case waybtest.CallChangedWrite:
			if p.Kind != waybtest.CallChangedWrite.String() {
				return false
			}
			// Fits=true for same worker; when fault-injecting cross-worker stealing,
			// allow any non-filler worker recording to be stolen on repeat.
			if faults.stealOtherOnAAB {
				return p.Worker != "filler-worker"
			}
			return p.Worker == call.Worker
		case waybtest.CallNoFitWrite:
			return p.Kind == waybtest.CallChangedWrite.String()
		case waybtest.CallBatch:
			return p.Kind == waybtest.CallBatch.String() && p.Worker == call.Worker && len(p.BatchIDs) == len(call.BatchIDs)
		case waybtest.CallRead:
			return p.Kind == waybtest.CallRead.String() && p.Worker == call.Worker
		case waybtest.CallExact:
			return p.Kind == waybtest.CallExact.String() && p.Worker == call.Worker
		default:
			return false
		}
	}

	pickWinner := func(db *proxy.MockManager, bg map[string]struct{}, call waybtest.CallSpec, cands []*models.Mock) *models.Mock {
		var firstUnused *models.Mock
		var lastUsed *models.Mock
		for _, m := range cands {
			if m == nil || m.Kind != wayBRefKind {
				continue
			}
			if m.Spec.Metadata["login"] != call.Login || m.Spec.Metadata["db"] != call.Database {
				continue
			}
			p, ok := decodeRefReq(m)
			if !ok || !matchesCall(call, p) {
				continue
			}
			if !isUsedName(db, bg, m.Name) {
				if firstUnused == nil || m.Spec.ReqTimestampMock.Before(firstUnused.Spec.ReqTimestampMock) ||
					(m.Spec.ReqTimestampMock.Equal(firstUnused.Spec.ReqTimestampMock) && m.Name < firstUnused.Name) {
					firstUnused = m
				}
			} else {
				if lastUsed == nil || lastUsed.Spec.ReqTimestampMock.Before(m.Spec.ReqTimestampMock) ||
					(lastUsed.Spec.ReqTimestampMock.Equal(m.Spec.ReqTimestampMock) && lastUsed.Name < m.Name) {
					lastUsed = m
				}
			}
		}
		if firstUnused != nil {
			return firstUnused
		}
		return lastUsed
	}

	return waybtest.Adapter{
		Kind: wayBRefKind,
		GiantKeys: func(login, database string) []string {
			return []string{fmt.Sprintf("giant:%s:%s", login, database)}
		},
		EncodeRecording: func(spec waybtest.RecordingSpec) *models.Mock {
			reqBytes := encodeRefReq(refPayload{
				Login:    spec.Login,
				Database: spec.Database,
				Worker:   spec.Worker,
				Kind:     spec.Kind.String(),
				Seq:      spec.Seq,
				BatchIDs: spec.BatchIDs,
				Pad:      pad,
			})
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    spec.Name,
				Kind:    wayBRefKind,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":   "WayBRef",
						"login":  spec.Login,
						"db":     spec.Database,
						"worker": spec.Worker,
					},
					ReqTimestampMock: spec.Timestamp,
					ResTimestampMock: spec.Timestamp.Add(time.Millisecond),
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: models.String, Data: string(reqBytes)}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: models.String, Data: spec.AnswerTag}},
					}},
				},
				TestModeInfo: models.TestModeInfo{
					Lifetime: spec.Lifetime,
				},
			}
		},
		Execute: func(ctx context.Context, db *proxy.MockManager, call waybtest.CallSpec) waybtest.Result {
			var keys []string
			if call.Kind == waybtest.CallChangedWrite || call.Kind == waybtest.CallNoFitWrite {
				keys = []string{fmt.Sprintf("giant:%s:%s", call.Login, call.Database)}
			} else {
				keys = []string{fmt.Sprintf("op:%s:%s:%s:%s", call.Login, call.Database, call.Worker, call.Kind.String())}
			}

			winActive := integrations.WindowKindActive(db, wayBRefKind)
			if winActive {
				if err := integrations.EnsureWindowCohort(db, wayBRefKind, keys...); err != nil {
					return waybtest.Result{Err: err}
				}
			}

			bg := spentBgSet(db)

			// In open test, try filtered own mocks first (matching real protocol behavior).
			if call.Phase == waybtest.PhaseOpenTest {
				if own, err := db.GetFilteredMocks(); err == nil && len(own) > 0 {
					if pick := pickWinner(db, bg, call, own); pick != nil {
						markUsed(db, pick)
						var ans []byte
						if len(pick.Spec.GenericResponses) > 0 && len(pick.Spec.GenericResponses[0].Message) > 0 {
							ans = []byte(pick.Spec.GenericResponses[0].Message[0].Data)
						}
						return waybtest.Result{Answered: true, MockName: pick.Name, Answer: ans}
					}
				}
			}

			// Deferred giant streaming path (disk arm) using partitioned streaming
			// so already-spent recordings are skipped by name before disk decode.
			// Combine resident admitted mocks with streamed off-heap mocks so
			// already-admitted reusable recordings (e.g. open-test LifetimeSession)
			// remain visible alongside off-heap recordings, matching memory arm.
			if winActive && integrations.HasDeferredGiantCohort(db, wayBRefKind, keys...) {
				if faults.pinOnStream {
					_ = integrations.PinWindowKind(db, wayBRefKind, "fault_inject_pin")
				}
				if faults.dropNoFitOnDisk && call.Kind == waybtest.CallNoFitWrite {
					return waybtest.Result{Answered: false}
				}
				var bestUnused, lastUsed *models.Mock
				var bestUnusedFromStream, lastUsedFromStream bool

				consider := func(m *models.Mock, fromStream bool) {
					if m == nil || m.Kind != wayBRefKind {
						return
					}
					if m.Spec.Metadata["login"] != call.Login || m.Spec.Metadata["db"] != call.Database {
						return
					}
					p, ok := decodeRefReq(m)
					if !ok || !matchesCall(call, p) {
						return
					}
					if !isUsedName(db, bg, m.Name) {
						if bestUnused == nil || m.Spec.ReqTimestampMock.Before(bestUnused.Spec.ReqTimestampMock) ||
							(m.Spec.ReqTimestampMock.Equal(bestUnused.Spec.ReqTimestampMock) && m.Name < bestUnused.Name) {
							bestUnused = m
							bestUnusedFromStream = fromStream
						}
					} else if lastUsed == nil || lastUsed.Spec.ReqTimestampMock.Before(m.Spec.ReqTimestampMock) ||
						(lastUsed.Spec.ReqTimestampMock.Equal(m.Spec.ReqTimestampMock) && lastUsed.Name < m.Name) {
						lastUsed = m
						lastUsedFromStream = fromStream
					}
				}

				if pool, _, okPool := db.OutsideTestPool(wayBRefKind); okPool && len(pool) > 0 {
					for _, m := range pool {
						consider(m, false)
					}
				} else if unf, err := db.GetUnFilteredMocks(); err == nil && len(unf) > 0 {
					for _, m := range unf {
						consider(m, false)
					}
				}

				deferUsed := func(name string) bool {
					if faults.leakDecodeCache {
						return false
					}
					return isUsedName(db, bg, name)
				}
				err := integrations.StreamWindowOffHeapCohortPartitioned(
					db, wayBRefKind, keys, 64,
					deferUsed,
					func(chunk []*models.Mock) bool {
						for _, m := range chunk {
							if m == nil || m.Kind != wayBRefKind {
								continue
							}
							if faults.leakDecodeCache {
								leakMu.Lock()
								leakedCache[m] = make([]byte, 8*1024)
								leakMu.Unlock()
							}
							consider(m, true)
							if bestUnused != nil && !faults.leakDecodeCache && !m.Spec.ReqTimestampMock.Before(bestUnused.Spec.ReqTimestampMock) {
								return false
							}
						}
						return true
					},
					func() bool {
						return bestUnused == nil
					},
					func(chunk []*models.Mock) bool {
						for _, m := range chunk {
							consider(m, true)
						}
						return true
					},
				)
				if err != nil {
					return waybtest.Result{Err: err}
				}
				pick := bestUnused
				fromStream := bestUnusedFromStream
				if pick == nil {
					pick = lastUsed
					fromStream = lastUsedFromStream
				}
				if pick == nil {
					return waybtest.Result{Answered: false}
				}
				if !faults.skipMarkUsed {
					if fromStream {
						if admErr := integrations.AdmitWindowMock(db, pick); admErr != nil {
							return waybtest.Result{Err: admErr}
						}
					}
					markUsed(db, pick)
				}
				var ans []byte
				if len(pick.Spec.GenericResponses) > 0 && len(pick.Spec.GenericResponses[0].Message) > 0 {
					ans = []byte(pick.Spec.GenericResponses[0].Message[0].Data)
				}
				return waybtest.Result{Answered: true, MockName: pick.Name, Answer: ans}
			}

			// Resident memory path (memory arm + non-giant cohorts on disk arm).
			var cands []*models.Mock
			if pool, _, okPool := db.OutsideTestPool(wayBRefKind); okPool && len(pool) > 0 {
				cands = pool
			} else if unf, err := db.GetUnFilteredMocks(); err == nil && len(unf) > 0 {
				cands = unf
			}
			pick := pickWinner(db, bg, call, cands)
			if pick == nil {
				return waybtest.Result{Answered: false}
			}
			markUsed(db, pick)
			var ans []byte
			if len(pick.Spec.GenericResponses) > 0 && len(pick.Spec.GenericResponses[0].Message) > 0 {
				ans = []byte(pick.Spec.GenericResponses[0].Message[0].Data)
			}
			return waybtest.Result{Answered: true, MockName: pick.Name, Answer: ans}
		},
	}
}

func TestWayBTest_ReferenceStreamingAdapter_ParityAndFlatHeap(t *testing.T) {
	adapter := newRefAdapter(t, refFaults{})

	cfg := waybtest.Config{
		DifferingCount:    4200,
		RandomSteps:       60,
		ChangedWriteCount: 200,
	}
	m0, m1 := waybtest.RunParityBothModes(t, cfg, adapter)
	if m0.DiskStreamLoads == 0 || !m0.GiantDeferred || !m0.KindActive {
		t.Fatalf("unexpected M0 parity report: %+v", m0)
	}
	if m1.DiskStreamLoads == 0 || !m1.GiantDeferred || !m1.KindActive {
		t.Fatalf("unexpected M1 parity report: %+v", m1)
	}

	heapRep := waybtest.RunFlatHeap200ChangedWrites(t, cfg, adapter)
	if heapRep.DiskStreamLoads == 0 || !heapRep.GiantDeferred || !heapRep.KindActive {
		t.Fatalf("unexpected heap report: %+v", heapRep)
	}

	aabRep := waybtest.RunAABFitsTrueRealGap(t, cfg, adapter)
	if aabRep.DiskStreamLoads == 0 || !aabRep.GiantDeferred || !aabRep.KindActive {
		t.Fatalf("unexpected AAB report: %+v", aabRep)
	}
}

func TestWayBTest_CatchesAllFiveWayBFaults(t *testing.T) {
	ctx := context.Background()
	baseCfg := waybtest.Config{
		DifferingCount:         4200,
		RandomSteps:            30,
		ChangedWriteCount:      4,
		WarmupCalls:            1,
		MaxLiveHeapGrowthBytes: 4 << 20,
	}

	t.Run("catches_pointer_keyed_decode_cache_leak", func(t *testing.T) {
		adapter := newRefAdapter(t, refFaults{leakDecodeCache: true})
		_, err := waybtest.RunFlatHeap200ChangedWritesWithError(ctx, baseCfg, adapter)
		if err == nil || !strings.Contains(err.Error(), "live heap grew") {
			t.Fatalf("expected live heap growth failure on pointer-keyed cache leak, got err=%v", err)
		}
	})

	t.Run("catches_used_name_set_divergence", func(t *testing.T) {
		adapter := newRefAdapter(t, refFaults{skipMarkUsed: true})
		_, err := waybtest.RunParitySuiteWithError(ctx, baseCfg, adapter)
		if err == nil || !strings.Contains(err.Error(), "used-name set mismatch") {
			t.Fatalf("expected used-name set mismatch failure, got err=%v", err)
		}
	})

	t.Run("catches_pinned_kind_instead_of_streaming", func(t *testing.T) {
		adapter := newRefAdapter(t, refFaults{pinOnStream: true})
		_, err := waybtest.RunParitySuiteWithError(ctx, baseCfg, adapter)
		if err == nil || !strings.Contains(err.Error(), "pinned kind") {
			t.Fatalf("expected pinned-kind failure, got err=%v", err)
		}
	})

	t.Run("catches_nofit_changed_write_refusal_on_disk", func(t *testing.T) {
		adapter := newRefAdapter(t, refFaults{dropNoFitOnDisk: true})
		_, err := waybtest.RunParitySuiteWithError(ctx, baseCfg, adapter)
		if err == nil || !strings.Contains(err.Error(), "Answered mismatch") {
			t.Fatalf("expected Answered mismatch on no-fit refusal, got err=%v", err)
		}
	})

	t.Run("catches_aab_second_A_stealing_B", func(t *testing.T) {
		adapter := newRefAdapter(t, refFaults{stealOtherOnAAB: true})
		_, err := waybtest.RunAABFitsTrueRealGapWithError(ctx, baseCfg, adapter)
		if err == nil || (!strings.Contains(err.Error(), "stole other worker") && !strings.Contains(err.Error(), "wrong worker answer")) {
			t.Fatalf("expected A,A,B stealing failure, got err=%v", err)
		}
	})
}
