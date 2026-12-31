package proxy

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestDiskMocks_ReqKeyPinnedClassificationAndLoad(t *testing.T) {
	const testKind models.Kind = "ReqKeyPinTestProto"
	const unregKind models.Kind = "ReqKeyPinUnregProto"

	unregKeys := models.RegisterRequestKeys(testKind, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["rk"]; k != "" {
			return []string{k}
		}
		return nil
	})
	defer unregKeys()

	unregWinPin := models.RegisterWindowPin(testKind, func(m *models.Mock) bool {
		return m != nil && m.Spec.Metadata["pin_me"] == "true"
	})
	defer unregWinPin()

	// Curated read-only WindowKeyExtractor that returns pinned=true for writes
	// (matching PostgreSQL, MongoDB, and Redis).
	unregWinExt := integrations.RegisterWindowKeyExtractor(testKind, func(m *models.Mock) ([]string, bool, uint8) {
		if m != nil && m.Spec.Metadata["curated_ro"] == "true" {
			return []string{"ro:" + m.Spec.Metadata["rk"]}, false, 0
		}
		return nil, true, 0
	})
	defer unregWinExt()

	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	mkMock := func(name string, kind models.Kind, ts time.Time, meta map[string]string) *models.Mock {
		return &models.Mock{
			Version: models.V1Beta1,
			Name:    name,
			Kind:    kind,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
	}

	keyedWrite := mkMock("m-keyed-write", testKind, t0, map[string]string{"rk": "k1"})
	curatedRO := mkMock("m-curated-ro", testKind, t0.Add(time.Millisecond), map[string]string{"rk": "k2", "curated_ro": "true"})
	keyless := mkMock("m-keyless", testKind, t0.Add(2*time.Millisecond), map[string]string{})
	httpReadThrough := &models.Mock{
		Version: models.V1Beta1,
		Name:    "m-http-read-through",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc.internal/v1/config", Header: map[string]string{"Host": "svc.internal"}},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			Metadata:         map[string]string{"type": "data"},
			ReqTimestampMock: t0.Add(3 * time.Millisecond),
			ResTimestampMock: t0.Add(4 * time.Millisecond),
		},
	}
	require.True(t, models.MarkReadThrough(httpReadThrough))
	undated := mkMock("m-undated", testKind, time.Time{}, map[string]string{"rk": "k4"})
	oddTime := mkMock("m-odd-time", testKind, time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC), map[string]string{"rk": "k5"})
	winPinned := mkMock("m-win-pinned", testKind, t0.Add(4*time.Millisecond), map[string]string{"rk": "k6", "pin_me": "true"})
	unregMock := mkMock("m-unreg", unregKind, t0.Add(5*time.Millisecond), map[string]string{"rk": "k7"})

	// ExtractWindowKeys behavior for Pass-2 UnfilteredWindow stays unchanged:
	// writes still return pinned=true while IsUniversallyWindowPinned stays false.
	_, pinnedWrite, _ := integrations.ExtractWindowKeys(keyedWrite)
	require.True(t, pinnedWrite, "Pass-2 ExtractWindowKeys must keep non-curated write pinned")
	require.False(t, integrations.IsUniversallyWindowPinned(keyedWrite))
	require.True(t, integrations.IsUniversallyWindowPinned(httpReadThrough))
	require.True(t, integrations.IsUniversallyWindowPinned(undated))
	require.True(t, integrations.IsUniversallyWindowPinned(oddTime))
	require.True(t, integrations.IsUniversallyWindowPinned(winPinned))

	all := []*models.Mock{keyedWrite, curatedRO, keyless, httpReadThrough, undated, oddTime, winPinned, unregMock}

	for _, compact := range []bool{true, false} {
		label := "compact"
		if !compact {
			label = "non_compact"
		}
		t.Run(label, func(t *testing.T) {
			disk, err := NewDiskMocks(zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(func() { _ = disk.Close() })
			if compact {
				disk.SetIndexBudget(16 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			}
			for _, m := range all {
				require.NoError(t, disk.Add(m))
			}
			disk.Finalize()

			wantReqKeyPinned := map[string]bool{
				"m-keyed-write":       false,
				"m-curated-ro":        false,
				"m-keyless":           true,
				"m-http-read-through": true,
				"m-undated":           true,
				"m-odd-time":          true,
				"m-win-pinned":        true,
				"m-unreg":             true,
			}
			for name, want := range wantReqKeyPinned {
				meta, ok, err := disk.LookupEntryMetaByName(name)
				require.NoError(t, err)
				require.True(t, ok, "missing entry %s", name)
				require.Equal(t, want, meta.ReqKeyPinned, "name=%s ReqKeyPinned mismatch", name)
				if compact {
					metaAt, okAt, errAt := disk.LookupEntryMetaAt(meta.GlobalIdx)
					require.NoError(t, errAt)
					require.True(t, okAt)
					require.Equal(t, want, metaAt.ReqKeyPinned, "name=%s LookupEntryMetaAt ReqKeyPinned mismatch", name)
				}
			}

			if compact {
				// Keyed write keeps Pinned=true for Pass-2 UnfilteredWindow while
				// ReqKeyPinned=false for ExactPoolWindow request-key paging.
				metaW, ok, err := disk.LookupEntryMetaByName("m-keyed-write")
				require.NoError(t, err)
				require.True(t, ok)
				require.True(t, metaW.Pinned)
				require.False(t, metaW.ReqKeyPinned)

				loaded, ovf, err := disk.LoadReqKeyPinnedForKindsWithIdx(func(k models.Kind) bool { return k == testKind }, 1024)
				require.NoError(t, err)
				require.False(t, ovf)
				gotNames := make(map[string]bool, len(loaded))
				for _, im := range loaded {
					gotNames[im.Mock.Name] = true
				}
				require.Equal(t, map[string]bool{
					"m-keyless":    true,
					"m-undated":    true,
					"m-odd-time":   true,
					"m-win-pinned": true,
				}, gotNames)

				// Overflow check when limit is smaller than matching count.
				_, ovfSmall, err := disk.LoadReqKeyPinnedForKindsWithIdx(func(k models.Kind) bool { return k == testKind }, 3)
				require.NoError(t, err)
				require.True(t, ovfSmall)
			}
		})
	}
}
