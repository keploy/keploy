package proxy

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestStrictHTTP_OutsideStartWriteUnderUnseenReadableCILogin(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	basicAuth := func(user, pass string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	}
	sigA := strings.Repeat("a", 64)
	sigB := strings.Repeat("b", 64)
	sigC := strings.Repeat("c", 64)
	sigV4 := func(akid, sig string) string {
		return "AWS4-HMAC-SHA256 Credential=" + akid + "/20261226/us-east-1/sts/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + sig
	}

	newStartMM := func(t *testing.T, mocks []*models.Mock) *MockManager {
		t.Helper()
		names := make([]string, 0, len(mocks))
		for _, m := range mocks {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			names = append(names, m.Name)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, mocks)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, models.BaseTime)
		mm.ServeExactPool(models.PoolKeyNone, names)
		return mm
	}

	for _, proven := range []string{"", "1"} {
		modeName := "proven=0"
		if proven == "1" {
			modeName = "proven=1"
		}
		t.Run(modeName, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)

			loginCases := []struct {
				name     string
				host     string
				recAuth  string
				liveAuth string
				// liveAuthOtherRoute simulates the same live user having a
				// recording of its own (with rotated exp/signature for JWT/SigV4).
				liveOwnRecAuth string
			}{
				{
					name:           "basic",
					host:           "reg.local",
					recAuth:        basicAuth("dev", "dev-pass"),
					liveAuth:       basicAuth("ci", "ci-pass"),
					liveOwnRecAuth: basicAuth("ci", "ci-old-pass"),
				},
				{
					name:           "jwt",
					host:           "reg.local",
					recAuth:        makeNoonTestJWT("dev", 1900000001),
					liveAuth:       makeNoonTestJWT("ci", 1900000999),
					liveOwnRecAuth: makeNoonTestJWT("ci", 1900000111),
				},
				{
					name:           "aws_sigv4",
					host:           "sts.amazonaws.com",
					recAuth:        sigV4("AKIADEVUSER123456789", sigA),
					liveAuth:       sigV4("AKIACIUSER9876543210", sigB),
					liveOwnRecAuth: sigV4("AKIACIUSER9876543210", sigC),
				},
			}

			for _, tc := range loginCases {
				t.Run("unseen_ci_login_answered/"+tc.name, func(t *testing.T) {
					mRec := makeDynHTTPMock("start-reg-"+tc.name, http.MethodPost, tc.host, "/v1/register",
						"application/json", `{"node":"dev"}`, `{"ok":true,"node":"dev"}`, t0.Add(time.Second))
					mRec.Spec.HTTPReq.Header["Authorization"] = tc.recAuth
					mm := newStartMM(t, []*models.Mock{mRec})
					h := httpint.New(zap.NewNop())

					st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, tc.host, "/v1/register",
						"application/json", `{"node":"ci"}`, map[string]string{"Authorization": tc.liveAuth})
					if proven == "1" {
						if st != http.StatusBadGateway {
							t.Fatalf("PROVEN=1 %s changed start write under unseen CI login must refuse 502: got %d %q", tc.name, st, b)
						}
					} else if st != http.StatusOK || b != `{"ok":true,"node":"dev"}` {
						t.Fatalf("%s start write under unseen CI login must be answered (200): got %d %q", tc.name, st, b)
					}
				})

				t.Run("live_login_with_own_recording_on_route_refused/"+tc.name, func(t *testing.T) {
					mReg := makeDynHTTPMock("start-reg-"+tc.name, http.MethodPost, tc.host, "/v1/register",
						"application/json", `{"node":"dev"}`, `{"ok":true,"node":"dev"}`, t0.Add(time.Second))
					mReg.Spec.HTTPReq.Header["Authorization"] = tc.recAuth
					mOwn := makeDynHTTPMock("own-ci-"+tc.name, http.MethodPost, tc.host, "/v1/register",
						"application/json", `{"node":"ci-old"}`, `{"ok":true,"node":"ci"}`, t0.Add(2*time.Second))
					mOwn.Spec.HTTPReq.Header["Authorization"] = tc.liveOwnRecAuth
					mm := newStartMM(t, []*models.Mock{mReg, mOwn})
					h := httpint.New(zap.NewNop())

					// First call consumes ci's own recording on this route; a second
					// call as ci must NEVER cross over onto dev's recording.
					if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, tc.host, "/v1/register",
						"application/json", `{"node":"ci-old"}`, map[string]string{"Authorization": tc.liveOwnRecAuth}); st != http.StatusOK || b != `{"ok":true,"node":"ci"}` {
						t.Fatalf("%s own route call failed: %d %q", tc.name, st, b)
					}
					st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, tc.host, "/v1/register",
						"application/json", `{"node":"ci-new"}`, map[string]string{"Authorization": tc.liveAuth})
					if st == http.StatusOK && b == `{"ok":true,"node":"dev"}` {
						t.Fatalf("%s login with its own recording on route must never receive dev's answer: got %d %q", tc.name, st, b)
					}
				})

				t.Run("live_login_on_other_route_only_when_recorded_login_unseen/"+tc.name, func(t *testing.T) {
					mReg := makeDynHTTPMock("start-reg-"+tc.name, http.MethodPost, tc.host, "/v1/register",
						"application/json", `{"node":"dev"}`, `{"ok":true,"node":"dev"}`, t0.Add(time.Second))
					mReg.Spec.HTTPReq.Header["Authorization"] = tc.recAuth
					mOther := makeDynHTTPMock("other-ci-"+tc.name, http.MethodGet, tc.host, "/v1/profile",
						"", "", `{"user":"ci"}`, t0.Add(2*time.Second))
					mOther.Spec.HTTPReq.Header["Authorization"] = tc.liveOwnRecAuth
					mm := newStartMM(t, []*models.Mock{mReg, mOther})
					h := httpint.New(zap.NewNop())

					st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, tc.host, "/v1/register",
						"application/json", `{"node":"ci"}`, map[string]string{"Authorization": tc.liveAuth})
					if proven == "1" {
						if st != http.StatusBadGateway {
							t.Fatalf("PROVEN=1 %s changed start write with login on other route must refuse 502: got %d %q", tc.name, st, b)
						}
					} else if st != http.StatusOK || b != `{"ok":true,"node":"dev"}` {
						t.Fatalf("%s login recorded only on another route while dev unseen must be answered (200): got %d %q", tc.name, st, b)
					}
				})

				t.Run("recorded_login_already_seen_live_refuses_second_user/"+tc.name, func(t *testing.T) {
					mPing := makeDynHTTPMock("ping-dev-"+tc.name, http.MethodGet, tc.host, "/v1/ping",
						"", "", `{"pong":true}`, t0.Add(time.Second))
					mPing.Spec.HTTPReq.Header["Authorization"] = tc.recAuth
					mReg := makeDynHTTPMock("start-reg-"+tc.name, http.MethodPost, tc.host, "/v1/register",
						"application/json", `{"node":"dev"}`, `{"ok":true,"node":"dev"}`, t0.Add(2*time.Second))
					mReg.Spec.HTTPReq.Header["Authorization"] = tc.recAuth
					mm := newStartMM(t, []*models.Mock{mPing, mReg})
					h := httpint.New(zap.NewNop())

					if st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, tc.host, "/v1/ping",
						"", "", map[string]string{"Authorization": tc.recAuth}); st != http.StatusOK {
						t.Fatalf("%s dev ping failed: %d", tc.name, st)
					}
					st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, tc.host, "/v1/register",
						"application/json", `{"node":"ci"}`, map[string]string{"Authorization": tc.liveAuth})
					if st != http.StatusBadGateway {
						t.Fatalf("%s after dev is seen live, ci must be refused (502): got %d %q", tc.name, st, b)
					}
				})
			}

			t.Run("two_recorded_logins_on_route_refuses_unseen_third_login", func(t *testing.T) {
				mAlice := makeDynHTTPMock("reg-alice", http.MethodPost, "reg.local", "/v1/register",
					"application/json", `{"node":"alice"}`, `{"who":"alice"}`, t0.Add(time.Second))
				mAlice.Spec.HTTPReq.Header["Authorization"] = basicAuth("alice", "pw-a")
				mBob := makeDynHTTPMock("reg-bob", http.MethodPost, "reg.local", "/v1/register",
					"application/json", `{"node":"bob"}`, `{"who":"bob"}`, t0.Add(2*time.Second))
				mBob.Spec.HTTPReq.Header["Authorization"] = basicAuth("bob", "pw-b")
				mm := newStartMM(t, []*models.Mock{mAlice, mBob})
				h := httpint.New(zap.NewNop())

				st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "reg.local", "/v1/register",
					"application/json", `{"node":"charlie"}`, map[string]string{"Authorization": basicAuth("charlie", "pw-c")})
				if st != http.StatusBadGateway {
					t.Fatalf("multi-user route must refuse unseen third login charlie (502): got %d %q", st, b)
				}
			})
		})
	}
}
