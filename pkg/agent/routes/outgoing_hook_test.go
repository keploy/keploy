package routes

import (
	"crypto/rand"
	"encoding/gob"
	"io"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestHandleOutgoing_BeforeStreamOutgoingMock(t *testing.T) {
	prev := BeforeStreamOutgoingMock
	t.Cleanup(func() { BeforeStreamOutgoingMock = prev })

	BeforeStreamOutgoingMock = func(m *models.Mock) bool {
		if m.Name == "drop-me" {
			return false
		}
		m.Spec.HTTPResp.Body = "transformed:" + m.Spec.HTTPResp.Body
		return true
	}

	svc := streamsSvc{
		tc:    make(chan *models.TestCase),
		mocks: make(chan *models.Mock, 4),
		maps:  make(chan models.TestMockMapping),
	}
	a := &Agent{logger: zap.NewNop(), svc: svc}
	tok := rand.Text()
	resp, done := openHeldStream(t, a.HandleOutgoing, models.OutgoingReq{}, tok)
	defer done()

	svc.mocks <- &models.Mock{Name: "keep-1", Kind: models.HTTP, Spec: models.MockSpec{HTTPResp: &models.HTTPResp{Body: "a"}}}
	svc.mocks <- &models.Mock{Name: "drop-me", Kind: models.HTTP, Spec: models.MockSpec{HTTPResp: &models.HTTPResp{Body: "omit"}}}
	svc.mocks <- &models.Mock{Name: "keep-2", Kind: models.HTTP, Spec: models.MockSpec{HTTPResp: &models.HTTPResp{Body: "b"}}}
	endRecordingStreams(tok)

	dec := gob.NewDecoder(resp.Body)
	var got []models.Mock
	for {
		var m models.Mock
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("stream ended before marker after %d mocks: %v", len(got), err)
		}
		if m.Kind == models.StreamEndKind {
			break
		}
		got = append(got, m)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("stream did not close after marker: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d mocks, want 2: %+v", len(got), got)
	}
	if got[0].Name != "keep-1" || got[0].Spec.HTTPResp.Body != "transformed:a" {
		t.Fatalf("mock[0] = (%q, %q), want (keep-1, transformed:a)", got[0].Name, got[0].Spec.HTTPResp.Body)
	}
	if got[1].Name != "keep-2" || got[1].Spec.HTTPResp.Body != "transformed:b" {
		t.Fatalf("mock[1] = (%q, %q), want (keep-2, transformed:b)", got[1].Name, got[1].Spec.HTTPResp.Body)
	}
}
