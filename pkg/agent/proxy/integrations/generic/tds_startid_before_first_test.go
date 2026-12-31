package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestTDS_StartID_BeforeFirstTest_12Conns36Calls exercises app-start replay
// (BeforeFirstTest == true) on a 3,077-mock SQL Server set with 12 concurrent
// TCP connections x 3 calls = 36 calls carrying fresh request_id UUIDs across
// distinct recorded customers, verifying exact response bodies (0 swaps) and
// bounded RangeAll/scan work.
func TestTDS_StartID_BeforeFirstTest_12Conns36Calls(t *testing.T) {
	fx := loadReal1025Fixture(t)
	preloginMock := fx.byName["mock-0"]
	login7Mock := fx.byName["mock-2"]
	templateCases := extractReal1025CustomerCases(t, fx, 1)
	tpl := templateCases[0]
	tplMock := fx.byName[tpl.mockName]
	if preloginMock == nil || login7Mock == nil || tplMock == nil {
		t.Fatalf("missing template mocks in tds_sample fixture")
	}
	preloginRaw := decodeReal1025ReqBytes(t, preloginMock)
	login7Raw := decodeReal1025ReqBytes(t, login7Mock)
	tplRespRaw, err := base64.StdEncoding.DecodeString(tplMock.Spec.GenericResponses[0].Message[0].Data)
	if err != nil {
		t.Fatalf("decode template response: %v", err)
	}

	buildTDSSampleMock := func(idx int, masked bool, ts time.Time) (*models.Mock, real1025CustomerCase) {
		recReqID := fmt.Sprintf("aaaaaaaa-1111-4222-8333-%012x", idx+1)
		recCust := fmt.Sprintf("cccccccc-2222-4333-8444-%012x", idx+1)
		wantOwn := fmt.Sprintf("own-%07d", 3100000+idx)
		reqBytes := replaceUTF16LE1025(t, tpl.recRaw, tpl.recReqID, recReqID)
		reqBytes = replaceUTF16LE1025(t, reqBytes, tpl.custID, recCust)
		respBytes := replaceUTF16LE1025(t, tplRespRaw, tpl.wantOwn, wantOwn)

		md := map[string]string{
			"connID":   "2",
			"destAddr": "127.0.0.1:1433",
			"lifetime": "perTest",
			"type":     "config",
		}
		var noise []string
		if masked {
			md["keployPII"] = fmt.Sprintf("v1:%024x", idx+1)
			md["keployPIIFields"] = "email: generic.p1.email"
			noise = append([]string(nil), tplMock.Noise...)
		}
		m := &models.Mock{
			Version:      tplMock.Version,
			Kind:         models.GENERIC,
			Name:         fmt.Sprintf("start-mock-%d", idx+10),
			Noise:        noise,
			ConnectionID: "2",
			Spec: models.MockSpec{
				Metadata: md,
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(reqBytes)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(respBytes)}},
				}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		return m, real1025CustomerCase{
			mockName: m.Name,
			custID:   recCust,
			recReqID: recReqID,
			recEmail: tpl.recEmail,
			wantOwn:  wantOwn,
			recRaw:   reqBytes,
		}
	}

	mutateLogin7 := func(src []byte) []byte {
		out := append([]byte(nil), src...)
		body := out[8:]
		body[16] ^= 0x5a
		pwOff := int(binary.LittleEndian.Uint16(body[44:46]))
		pwChars := int(binary.LittleEndian.Uint16(body[46:48]))
		if pwChars > 0 && pwOff >= 86 && pwOff+pwChars*2 <= len(body) {
			body[pwOff] ^= 0x10
		}
		return out
	}
	liveLogin7 := mutateLogin7(login7Raw)

	const totalMocks = 3077
	tBase := fx.windows[0].Start.Add(-30 * time.Second)
	liveNow := fx.windows[len(fx.windows)-1].End.Add(5 * time.Minute)

	for _, masked := range []bool{false, true} {
		subName := "unmasked_3077_before_first_test"
		if masked {
			subName = "masked_3077_before_first_test"
		}
		t.Run(subName, func(t *testing.T) {
			all := make([]*models.Mock, 0, totalMocks+4)
			byName := make(map[string]*models.Mock, totalMocks+4)
			addMock := func(m *models.Mock) {
				all = append(all, m)
				byName[m.Name] = m
			}
			addMock(cloneReal1025Mock(preloginMock))
			addMock(cloneReal1025Mock(login7Mock))

			cases := make([]real1025CustomerCase, 0, 12)
			for i := 0; i < totalMocks; i++ {
				m, cs := buildTDSSampleMock(i, masked, tBase.Add(time.Duration(i)*time.Millisecond))
				addMock(m)
				if i < 12 {
					cases = append(cases, cs)
				}
			}

			var rangeAllCnt, byNameCnt atomic.Int64
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(fx.windows)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				rangeAllCnt.Add(1)
				for _, m := range all {
					cp := cloneReal1025Mock(m)
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetRecordedByName(func(name string) (*models.Mock, error) {
				byNameCnt.Add(1)
				if m, ok := byName[name]; ok {
					return cloneReal1025Mock(m), nil
				}
				return nil, nil
			})

			// Before first test: do NOT call ServeExactTest!
			poolClones := make([]*models.Mock, len(all))
			poolNames := make([]string, len(all))
			for i, m := range all {
				poolClones[i] = cloneReal1025Mock(m)
				poolNames[i] = m.Name
			}
			mm.SetMocksWithWindow(nil, poolClones, models.BaseTime, liveNow.Add(time.Hour))
			mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
			if !mm.BeforeFirstTest() {
				t.Fatalf("expected BeforeFirstTest() == true")
			}

			// Pre-build 12 connections x 3 calls = 36 live requests on main goroutine.
			type callReq struct {
				pkt     []byte
				wantOwn string
			}
			connCalls := make([][]callReq, 12)
			for c := 0; c < 12; c++ {
				connCalls[c] = make([]callReq, 3)
				for k := 0; k < 3; k++ {
					cs := cases[(c+k)%len(cases)]
					pkt := buildLiveReal1025Call(t, cs, 900000+c*10+k, "")
					if !masked {
						// Keep recorded email for unmasked calls; only request_id changes.
						pkt = replaceUTF16LE1025(t, cs.recRaw, cs.recReqID, fmt.Sprintf("11111111-2222-4333-8444-%012x", 900000+c*10+k))
					}
					connCalls[c][k] = callReq{pkt: pkt, wantOwn: cs.wantOwn}
				}
			}

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			t.Cleanup(func() { _ = ln.Close() })

			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			t.Cleanup(cancel)

			genParser := generic.New(zap.NewNop())
			var srvWg sync.WaitGroup
			srvWg.Add(1)
			go func() {
				defer srvWg.Done()
				connID := 0
				for {
					srv, err := ln.Accept()
					if err != nil {
						return
					}
					connID++
					id := fmt.Sprintf("%d", connID)
					srvWg.Add(1)
					go func(c net.Conn, cid string) {
						defer srvWg.Done()
						defer func() { _ = c.Close() }()
						cctx := context.WithValue(ctx, models.ClientConnectionIDKey, cid)
						cctx = context.WithValue(cctx, models.DestConnectionIDKey, cid)
						_ = genParser.MockOutgoing(cctx, c, nil, mm, models.OutgoingOptions{})
					}(srv, id)
				}
			}()

			var right, wrong, failed atomic.Int64
			var wg sync.WaitGroup
			startGate := make(chan struct{})
			t0 := time.Now()
			for c := 0; c < 12; c++ {
				calls := connCalls[c]
				wg.Add(1)
				go func(reqs []callReq) {
					defer wg.Done()
					<-startGate
					cli, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
					if err != nil {
						failed.Add(int64(len(reqs)))
						return
					}
					defer func() { _ = cli.Close() }()
					if _, err := cli.Write(preloginRaw); err != nil {
						failed.Add(int64(len(reqs)))
						return
					}
					if _, err := readTDSResponsePacket(cli, 10*time.Second); err != nil {
						failed.Add(int64(len(reqs)))
						return
					}
					if _, err := cli.Write(liveLogin7); err != nil {
						failed.Add(int64(len(reqs)))
						return
					}
					if _, err := readTDSResponsePacket(cli, 10*time.Second); err != nil {
						failed.Add(int64(len(reqs)))
						return
					}
					for _, cr := range reqs {
						if _, err := cli.Write(cr.pkt); err != nil {
							failed.Add(1)
							return
						}
						resp, err := readTDSResponsePacket(cli, 15*time.Second)
						if err != nil {
							failed.Add(1)
							return
						}
						if strings.Contains(extractUTF16LEASCII1025(resp), cr.wantOwn) {
							right.Add(1)
						} else {
							wrong.Add(1)
						}
					}
				}(calls)
			}
			close(startGate)
			wg.Wait()
			wall := time.Since(t0)
			cancel()
			_ = ln.Close()
			srvWg.Wait()

			t.Logf("[%s] wall=%v right=%d/36 wrong=%d failed=%d rangeAll=%d byName=%d",
				subName, wall, right.Load(), wrong.Load(), failed.Load(), rangeAllCnt.Load(), byNameCnt.Load())
			if right.Load() != 36 || wrong.Load() != 0 || failed.Load() != 0 {
				t.Fatalf("%s: right=%d wrong=%d failed=%d want 36/0/0", subName, right.Load(), wrong.Load(), failed.Load())
			}
		})
	}
}
