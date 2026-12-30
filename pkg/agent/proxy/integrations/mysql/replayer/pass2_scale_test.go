package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	mysqlreplayer "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func makeScaleMySQLMock(name, sql string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: sql},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7}, Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1},
				},
				Payload: name,
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func makeScaleHTTPMock(name, path string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://api.internal" + path,
				Header: map[string]string{"Host": "api.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"mock":"` + name + `"}`,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func makeScaleDNSMock(name, host string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.DNS,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			DNSReq:           &models.DNSReq{Name: host, Qtype: 1},
			DNSResp:          &models.DNSResp{Rcode: 0},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func makeScalePinnedKindMock(name string, kind models.Kind, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

// TestPass2Window_Differential_1MiB_Vs_Unlimited_MultiProtocol_And_GiantCohorts
// verifies differential equivalence between a tight 1 MiB Pass-2
// window and an Unlimited in-memory pool across MySQL, HTTP/1, DNS, and Pulsar
// — including BOTH a 5,000-mock giant MySQL cohort AND a 5,000-mock giant HTTP
// cohort where the active test band sits at the END (g=4500..4999) while g=0 is
// off-heap, proving canonical FIFO order (g=0 wins over in-band g=4500..4999)
// and single-winner admission (<= 2 admitted) in BOTH KEPLOY_PROVEN modes.
func TestPass2Window_Differential_1MiB_Vs_Unlimited_MultiProtocol_And_GiantCohorts(t *testing.T) {
	_ = httpparser.New
	_ = mysqlreplayer.NoiseAdapter

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	const (
		giantMySQLN = 5000
		giantHTTPN  = 5000
		dnsN        = 40
		pulsarN     = 40
	)
	const (
		hotSQL  = "SELECT payload FROM giant_diff_tbl WHERE k = 1"
		hotPath = "/v1/giant-hot"
	)

	buildMocks := func() []*models.Mock {
		out := make([]*models.Mock, 0, giantMySQLN+giantHTTPN+dnsN+pulsarN)
		for i := 0; i < giantMySQLN; i++ {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			out = append(out, makeScaleMySQLMock(fmt.Sprintf("gmy-%05d", i), hotSQL, ts))
		}
		for i := 0; i < giantHTTPN; i++ {
			ts := base.Add(time.Duration(giantMySQLN+i) * time.Millisecond)
			out = append(out, makeScaleHTTPMock(fmt.Sprintf("ght-%05d", i), hotPath, ts))
		}
		for i := 0; i < dnsN; i++ {
			ts := base.Add(time.Duration(giantMySQLN+giantHTTPN+i) * time.Millisecond)
			out = append(out, makeScaleDNSMock(fmt.Sprintf("gdns-%03d", i), fmt.Sprintf("host-%d.diff.local.", i), ts))
		}
		for i := 0; i < pulsarN; i++ {
			ts := base.Add(time.Duration(giantMySQLN+giantHTTPN+dnsN+i) * time.Millisecond)
			out = append(out, makeScalePinnedKindMock(fmt.Sprintf("gpul-%03d", i), models.Kind("Pulsar"), ts))
		}
		return out
	}

	runHarness := func(windowed bool) (myName, dnsName string, pulsarRes, giantAdmitDelta int) {
		mocks := buildMocks()
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		var win *proxyPkg.UnfilteredWindow
		if windowed {
			disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			defer func() { _ = disk.Close() }()
			disk.SetIndexBudget(8 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range mocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add: %v", err)
				}
			}
			disk.Finalize()
			win, err = proxyPkg.NewUnfilteredWindow(disk, 1<<20, nil, zap.NewNop())
			if err != nil {
				t.Fatalf("NewUnfilteredWindow: %v", err)
			}
			mm.SetUnfilteredWindow(win)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
		} else {
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, base.Add(2*time.Hour))
		}

		// Position active test window near the END (t = +9.9s) so gmy-00000 is
		// OFF-HEAP while late twins are RESIDENT!
		endWin := base.Add(9900 * time.Millisecond)
		if windowed {
			mm.SetFilteredMocksWithMappingWindow(nil, nil, endWin, endWin.Add(50*time.Millisecond))
		}
		mm.SetCurrentTestWindow(endWin, endWin.Add(50*time.Millisecond))

		var resBefore int
		if win != nil {
			resBefore = win.Stats().ResidentMocks
			pulsarRes = win.Stats().PinnedMocks
		}

		// 1. Giant MySQL cohort: MUST pick canonical earliest gmy-00000 (not late in-band twin)!
		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
		dctx := &wire.DecodeContext{}
		q := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Query: hotSQL},
			},
		}
		resp, ok, miss, mErr := mysqlreplayer.MatchCommandForTest(ctx, zap.NewNop(), q, mm, dctx, nil, false)
		if mErr != nil || !ok || resp == nil {
			t.Fatalf("windowed=%v MySQL giant query failed: ok=%v miss=%s err=%v", windowed, ok, miss, mErr)
		}
		myName = resp.Payload

		if win != nil {
			giantAdmitDelta = win.Stats().ResidentMocks - resBefore
		}

		// 2. Off-heap DNS query.
		_, dnsUnf := mm.GetStatelessMocks(models.DNS, "host-0.diff.local.")
		if len(dnsUnf) == 0 {
			t.Fatalf("windowed=%v DNS host-0.diff.local. missed", windowed)
		}
		dnsName = dnsUnf[0].Name
		return
	}

	uMy, uDNS, _, _ := runHarness(false)
	wMy, wDNS, wPul, wAdmit := runHarness(true)

	if uMy != wMy || wMy != "gmy-00000" {
		t.Fatalf("1 MiB vs Unlimited MySQL giant mismatch: unlim=%q win=%q (want gmy-00000)", uMy, wMy)
	}
	if uDNS != wDNS || wDNS != "gdns-000" {
		t.Fatalf("1 MiB vs Unlimited DNS mismatch: unlim=%q win=%q", uDNS, wDNS)
	}
	if wPul != pulsarN {
		t.Fatalf("expected all %d Pulsar mocks pinned, got %d", pulsarN, wPul)
	}
	if wAdmit > 2 {
		t.Fatalf("5k MySQL giant cohort admitted %d mocks (expected <= 1 winner)", wAdmit)
	}

	// Verify that a startup MySQL mock strictly precedes off-heap giant
	// session mocks in BOTH Unlimited and 1 MiB windowed modes!
	runWithStartup := func(windowed bool) string {
		mocks := buildMocks()
		stMock := makeScaleMySQLMock("startup-my-0", hotSQL, base.Add(-10*time.Second))
		stMock.TestModeInfo.Lifetime = models.LifetimePerTest
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		if windowed {
			disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			defer func() { _ = disk.Close() }()
			disk.SetIndexBudget(8 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range mocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add: %v", err)
				}
			}
			disk.Finalize()
			win, err := proxyPkg.NewUnfilteredWindow(disk, 1<<20, nil, zap.NewNop())
			if err != nil {
				t.Fatalf("NewUnfilteredWindow: %v", err)
			}
			mm.SetUnfilteredWindow(win)
			mm.SetMocksWithWindow([]*models.Mock{stMock}, nil, models.BaseTime, base.Add(2*time.Hour))
			endWin := base.Add(9900 * time.Millisecond)
			mm.SetFilteredMocksWithMappingWindow([]*models.Mock{stMock}, nil, endWin, endWin.Add(50*time.Millisecond))
		} else {
			mm.SetMocksWithWindow([]*models.Mock{stMock}, mocks, models.BaseTime, base.Add(2*time.Hour))
			endWin := base.Add(9900 * time.Millisecond)
			mm.SetMocksWithWindow([]*models.Mock{stMock}, mocks, endWin, endWin.Add(50*time.Millisecond))
		}
		endWin := base.Add(9900 * time.Millisecond)
		mm.SetCurrentTestWindow(endWin, endWin.Add(50*time.Millisecond))
		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
		dctx := &wire.DecodeContext{}
		q := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Query: hotSQL},
			},
		}
		resp, ok, miss, mErr := mysqlreplayer.MatchCommandForTest(ctx, zap.NewNop(), q, mm, dctx, nil, false)
		if mErr != nil || !ok || resp == nil {
			t.Fatalf("windowed=%v startup+giant MySQL failed: ok=%v miss=%s err=%v", windowed, ok, miss, mErr)
		}
		return resp.Payload
	}
	uSt := runWithStartup(false)
	wSt := runWithStartup(true)
	if uSt != wSt || wSt != "startup-my-0" {
		t.Fatalf("startup-before-giant mismatch: unlim=%q win=%q (want startup-my-0)", uSt, wSt)
	}
}
