package http

import (
	"bufio"
	"context"
	"fmt"
	nethttp "net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type compareOneTestDB struct {
	integrations.MockMemDb
	mocks []*models.Mock
}

func (d *compareOneTestDB) OutsideTestView() (bool, bool) { return true, true }
func (d *compareOneTestDB) WindowSnapshot() models.WindowSnapshot {
	return models.WindowSnapshot{Active: false, FirstTestFired: true}
}
func (d *compareOneTestDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, m := range d.mocks {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}
func (d *compareOneTestDB) RecordedSetGen() uint64 { return 1 }

func TestHTTP_WhoServe_CompareOne_FreshUUIDBesideRemaskCustomCustomer(t *testing.T) {
	mocknoise.RegisterMaskedValueRemasker(func(_ *models.Mock, _, _, liveVal string) (string, bool) {
		switch liveVal {
		case "CUST-116863679":
			return "CUST-776726299", true
		case "CUST-158475820":
			return "CUST-775345097", true
		default:
			return "", false
		}
	})
	defer mocknoise.RegisterMaskedValueRemasker(nil)

	baseTS := time.Date(2026, 12, 30, 21, 58, 57, 0, time.UTC)
	targetBody := `{"request_id":"2ae1be88-6877-4859-adce-80638869e758","customer":"CUST-776726299","email":"none-shared@example.test","filters":[{"field":"status","op":"eq","value":"open"}]}`
	targetMock := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "mock-target",
		Noise:   []string{"^CUST-776726299$"},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":            "HTTP_CLIENT",
				"keployPII":       "v1:ffbefcf4295abc1cfdd771d3",
				"keployPIIFields": "custom: request.body.customer",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "/own/find",
				Header: map[string]string{
					"Host":           "127.0.0.1:8097",
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(targetBody)),
				},
				Body: targetBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       "own-target-answer",
			},
			ReqTimestampMock: baseTS,
			ResTimestampMock: baseTS.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}

	db := &compareOneTestDB{mocks: []*models.Mock{targetMock}}
	h := New(zap.NewNop()).(*HTTP)
	liveDest := destination{host: "127.0.0.1:8097", key: "127.0.0.1:8097"}

	makeAdapter := func(liveBody string) *httpWhoServeAdapter {
		rawReq := fmt.Sprintf("POST /own/find HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)
		parsed, err := nethttp.ReadRequest(bufio.NewReader(strings.NewReader(rawReq)))
		if err != nil {
			t.Fatalf("ReadRequest: %v", err)
		}
		in := &req{
			method: "POST",
			url:    parsed.URL,
			header: parsed.Header,
			body:   []byte(liveBody),
		}
		strict := h.newStrictNoiseFor(context.Background(), in, nil, nil, nil).withSources(db)
		return newHTTPWhoServeAdapter(context.Background(), h, in, liveDest, db, db, strict, false, true, nil, nil, nil)
	}

	// 1. Remask-proven customer + fresh UUID request_id + shared email -> WhoCompareServe.
	liveMatch := `{"request_id":"9a8b7c6d-1234-4abc-9def-001122334455","customer":"CUST-116863679","email":"none-shared@example.test","filters":[{"field":"status","op":"eq","value":"open"}]}`
	if got := makeAdapter(liveMatch).CompareOne(targetMock); got != integrations.WhoCompareServe {
		t.Fatalf("remask-proven custom customer + fresh UUID request_id: got %v, want WhoCompareServe", got)
	}

	// 2. Different customer (remasks to a different stand-in) + fresh UUID -> WhoCompareNoMatch (never falls through).
	liveOther := `{"request_id":"9a8b7c6d-1234-4abc-9def-001122334455","customer":"CUST-158475820","email":"none-shared@example.test","filters":[{"field":"status","op":"eq","value":"open"}]}`
	if got := makeAdapter(liveOther).CompareOne(targetMock); got != integrations.WhoCompareNoMatch {
		t.Fatalf("different remask customer: got %v, want WhoCompareNoMatch", got)
	}

	// 3. Remask-proven customer + changed second WHO field (email) -> MUST NOT serve.
	liveChangedEmail := `{"request_id":"9a8b7c6d-1234-4abc-9def-001122334455","customer":"CUST-116863679","email":"someone-else@example.test","filters":[{"field":"status","op":"eq","value":"open"}]}`
	if got := makeAdapter(liveChangedEmail).CompareOne(targetMock); got == integrations.WhoCompareServe {
		t.Fatalf("changed second WHO field email must not return WhoCompareServe, got %v", got)
	}
}
