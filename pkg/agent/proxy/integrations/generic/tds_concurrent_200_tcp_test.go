package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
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

func readTDSResponsePacket(conn net.Conn, timeout time.Duration) ([]byte, error) {
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	hdr := make([]byte, 8)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		return nil, err
	}
	pktLen := int(binary.BigEndian.Uint16(hdr[2:4]))
	if pktLen < 8 {
		return hdr, fmt.Errorf("short tds packet len %d", pktLen)
	}
	full := make([]byte, pktLen)
	copy(full[:8], hdr)
	if pktLen > 8 {
		if _, err := io.ReadFull(conn, full[8:]); err != nil {
			return nil, err
		}
	}
	return full, nil
}

// TestTDS_Live200RealTCPConns_PreLogin_Login7_Query exercises the full live
// 200-caller connection path over real TCP sockets through Generic.MockOutgoing
// (PreLogin 0x12 -> masked Login7 0x10 -> masked OPENJSON RPC 0x03) against
// the recorded fixture containing only 2 perTest Login7 mocks (mock-2, mock-8)
// with empty keployPIIFields.
func TestTDS_Live200RealTCPConns_PreLogin_Login7_Query(t *testing.T) {
	fx := loadReal1025Fixture(t)
	preloginMock := fx.byName["mock-0"]
	login7Mock := fx.byName["mock-2"]
	if preloginMock == nil || login7Mock == nil {
		t.Fatalf("missing mock-0 or mock-2 in tds_sample fixture")
	}
	preloginRaw := decodeReal1025ReqBytes(t, preloginMock)
	login7Raw := decodeReal1025ReqBytes(t, login7Mock)

	// Mutate HostName, ClientPID, ClientID MAC, and Password to simulate a
	// different replay host and live password (matching today's Login7 rules).
	mutateLogin7ReplayHostAndPassword := func(src []byte, xorByte byte) []byte {
		out := append([]byte(nil), src...)
		if len(out) < 8+86 {
			return out
		}
		body := out[8:]
		// Mutate ClientPID (bytes 16..20) and ClientID MAC (bytes 72..78).
		body[16] ^= 0x5a
		body[17] ^= 0x3c
		body[72] ^= 0x11
		body[73] ^= 0x22
		// Mutate HostName (slot 36) UTF-16LE characters in-place.
		hnOff := int(binary.LittleEndian.Uint16(body[36:38]))
		hnChars := int(binary.LittleEndian.Uint16(body[38:40]))
		if hnChars > 0 && hnOff >= 86 && hnOff+hnChars*2 <= len(body) {
			body[hnOff] = 'z'
			body[hnOff+1] = 0
		}
		// Mutate XOR-obfuscated Password (slot 44).
		pwOff := int(binary.LittleEndian.Uint16(body[44:46]))
		pwChars := int(binary.LittleEndian.Uint16(body[46:48]))
		if pwChars > 0 && pwOff >= 86 && pwOff+pwChars*2 <= len(body) {
			body[pwOff] ^= xorByte
		}
		return out
	}
	mutateLogin7PasswordOnly := func(src []byte, xorByte byte) []byte {
		out := append([]byte(nil), src...)
		if len(out) < 8+86 {
			return out
		}
		body := out[8:]
		pwOff := int(binary.LittleEndian.Uint16(body[44:46]))
		pwChars := int(binary.LittleEndian.Uint16(body[46:48]))
		if pwChars > 0 && pwOff >= 86 && pwOff+pwChars*2 <= len(body) {
			body[pwOff] ^= xorByte
		}
		return out
	}
	liveLogin7 := mutateLogin7ReplayHostAndPassword(login7Raw, 0x10)
	unrecordedDBLogin7 := replaceUTF16LE1025(t, liveLogin7, "shop", "xxxx")
	unrecordedUserLogin7 := replaceUTF16LE1025(t, liveLogin7, "sa", "xx")

	samples := extractReal1025CustomerCases(t, fx, 200)

	openTC := fx.windows[3].TestCase
	openOwn := fx.openMocks[openTC]
	if len(openOwn) == 0 {
		t.Fatalf("no open test mocks for %s", openTC)
	}
	liveNow := fx.windows[len(fx.windows)-1].End.Add(5 * time.Minute)

	cases := []struct {
		name              string
		includeLoginInRAM bool
		openTest          bool
		withPayloadHook   bool
		loginOverride     []byte
		expectRefuseLogin bool
		conns             int
	}{
		{name: "gap_login7_in_RAM", includeLoginInRAM: true, openTest: false, conns: 200},
		{name: "gap_login7_evicted", includeLoginInRAM: false, openTest: false, conns: 200},
		{name: "gap_login7_with_payload_hook", includeLoginInRAM: true, openTest: false, withPayloadHook: true, conns: 200},
		{name: "open_login7_in_RAM", includeLoginInRAM: true, openTest: true, conns: 200},
		{name: "open_login7_evicted", includeLoginInRAM: false, openTest: true, conns: 200},
		{name: "open_login7_with_payload_hook", includeLoginInRAM: false, openTest: true, withPayloadHook: true, conns: 200},
		{name: "gap_different_db_login7_refused", includeLoginInRAM: true, openTest: false, loginOverride: unrecordedDBLogin7, expectRefuseLogin: true, conns: 20},
		{name: "open_different_db_login7_refused", includeLoginInRAM: true, openTest: true, loginOverride: unrecordedDBLogin7, expectRefuseLogin: true, conns: 20},
		{name: "gap_different_user_login7_refused", includeLoginInRAM: true, openTest: false, loginOverride: unrecordedUserLogin7, expectRefuseLogin: true, conns: 20},
		{name: "open_different_user_login7_refused", includeLoginInRAM: true, openTest: true, loginOverride: unrecordedUserLogin7, expectRefuseLogin: true, conns: 20},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if tc.withPayloadHook {
				// Simulate a runtime payload masking hook that produces a
				// different masked password salt than the recorded Login7 mock
				// while mock-2/mock-8 carry keployPII with empty keployPIIFields.
				generic.SetPayloadHook(func(kind models.Kind, msg models.OutputBinary) (models.OutputBinary, bool) {
					if kind != models.GENERIC || msg.Type != "binary" {
						return models.OutputBinary{}, false
					}
					raw, err := base64.StdEncoding.DecodeString(msg.Data)
					if err != nil || len(raw) < 8 || raw[0] != 0x10 {
						return models.OutputBinary{}, false
					}
					rewritten := mutateLogin7PasswordOnly(raw, 0x20)
					return models.OutputBinary{
						Type: "binary",
						Data: base64.StdEncoding.EncodeToString(rewritten),
					}, true
				})
				t.Cleanup(func() { generic.SetPayloadHook(nil) })
			} else {
				generic.SetPayloadHook(nil)
			}

			var ramPool []*models.Mock
			for _, m := range fx.mocks {
				if fx.ownerByName[m.Name] != "" {
					continue
				}
				if !tc.includeLoginInRAM && (m.Name == "mock-2" || m.Name == "mock-8") {
					continue
				}
				ramPool = append(ramPool, cloneReal1025Mock(m))
			}
			var ownClones []*models.Mock
			if tc.openTest {
				for _, m := range openOwn {
					ownClones = append(ownClones, cloneReal1025Mock(m))
				}
			}

			var rangeAllCnt, byNameCnt atomic.Int64
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(fx.windows)
			mm.SetColdCacheOwners(fx.ownerByName, fx.testNames, nil, false)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				rangeAllCnt.Add(1)
				for _, m := range fx.mocks {
					cp := cloneReal1025Mock(m)
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetRecordedByName(func(name string) (*models.Mock, error) {
				byNameCnt.Add(1)
				if m, ok := fx.byName[name]; ok {
					return cloneReal1025Mock(m), nil
				}
				return nil, nil
			})

			mm.SetMocksWithWindow(ownClones, ramPool, models.BaseTime, liveNow.Add(time.Hour))
			ramNames := make([]string, len(ramPool))
			for i, m := range ramPool {
				ramNames[i] = m.Name
			}
			mm.ServeExactBackground(models.RecordedWithS12Routing, ramNames, nil)
			if tc.openTest {
				mm.ServeExactTest(openTC, ownClones)
			} else {
				mm.ServeExactTest(fx.windows[2].TestCase, nil)
				mm.ServeExactPool("gap-3", ramNames)
			}

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			t.Cleanup(func() { _ = ln.Close() })

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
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

			liveQueries := make([][]byte, tc.conns)
			for i := 0; i < tc.conns; i++ {
				liveQueries[i] = buildLiveReal1025Call(t, samples[i], 800000+i, "")
			}

			var preOK, preFail, loginOK, loginFail, queryRight, queryWrong, queryFail atomic.Int64
			var wg sync.WaitGroup
			startGate := make(chan struct{})
			t0 := time.Now()
			for i := 0; i < tc.conns; i++ {
				smp := samples[i]
				q := liveQueries[i]
				wg.Add(1)
				go func(s real1025CustomerCase, queryPkt []byte) {
					defer wg.Done()
					<-startGate
					cli, err := net.DialTimeout("tcp", ln.Addr().String(), 4*time.Second)
					if err != nil {
						preFail.Add(1)
						return
					}
					defer func() { _ = cli.Close() }()
					if _, err := cli.Write(preloginRaw); err != nil {
						preFail.Add(1)
						return
					}
					readTimeout := 12 * time.Second
					if tc.expectRefuseLogin {
						readTimeout = 4 * time.Second
					}
					if _, err := readTDSResponsePacket(cli, readTimeout); err != nil {
						preFail.Add(1)
						return
					}
					preOK.Add(1)

					l7 := liveLogin7
					if len(tc.loginOverride) > 0 {
						l7 = tc.loginOverride
					}
					if _, err := cli.Write(l7); err != nil {
						loginFail.Add(1)
						return
					}
					if _, err := readTDSResponsePacket(cli, readTimeout); err != nil {
						loginFail.Add(1)
						return
					}
					loginOK.Add(1)
					if tc.expectRefuseLogin {
						return
					}

					if _, err := cli.Write(queryPkt); err != nil {
						queryFail.Add(1)
						return
					}
					resp, err := readTDSResponsePacket(cli, readTimeout)
					if err != nil {
						queryFail.Add(1)
						return
					}
					if strings.Contains(extractUTF16LEASCII1025(resp), s.wantOwn) {
						queryRight.Add(1)
					} else {
						queryWrong.Add(1)
					}
				}(smp, q)
			}
			close(startGate)
			wg.Wait()
			wall := time.Since(t0)
			cancel()
			_ = ln.Close()
			srvWg.Wait()

			t.Logf("[%s] wall=%v preOK=%d preFail=%d loginOK=%d loginFail=%d queryRight=%d queryWrong=%d queryFail=%d rangeAll=%d byName=%d",
				tc.name, wall, preOK.Load(), preFail.Load(), loginOK.Load(), loginFail.Load(),
				queryRight.Load(), queryWrong.Load(), queryFail.Load(), rangeAllCnt.Load(), byNameCnt.Load())

			if preOK.Load() != int64(tc.conns) {
				t.Fatalf("%s: preOK=%d want %d", tc.name, preOK.Load(), tc.conns)
			}
			if tc.expectRefuseLogin {
				if loginOK.Load() != 0 || loginFail.Load() != int64(tc.conns) {
					t.Fatalf("%s: different user/db login must refuse cleanly: loginOK=%d loginFail=%d", tc.name, loginOK.Load(), loginFail.Load())
				}
				return
			}
			if loginOK.Load() != int64(tc.conns) || loginFail.Load() != 0 {
				t.Fatalf("%s: loginOK=%d loginFail=%d want %d/0", tc.name, loginOK.Load(), loginFail.Load(), tc.conns)
			}
			if queryRight.Load() != int64(tc.conns) || queryWrong.Load() != 0 || queryFail.Load() != 0 {
				t.Fatalf("%s: queryRight=%d queryWrong=%d queryFail=%d want %d/0/0",
					tc.name, queryRight.Load(), queryWrong.Load(), queryFail.Load(), tc.conns)
			}
			if rangeAllCnt.Load() > 4 {
				t.Fatalf("%s: rangeAll=%d exceeds singleflight cap 4", tc.name, rangeAllCnt.Load())
			}
		})
	}
}
