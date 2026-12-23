package manager

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestBufferOnFirstRequest_ForwardMappingChannelDoesNotClobberPerAppPolicy(t *testing.T) {
	global := New(zap.NewNop())
	appA := New(zap.NewNop())
	appB := New(zap.NewNop())

	mapCh := make(chan models.TestMockMapping, 4)
	global.SetMappingChannel(context.Background(), mapCh)
	global.SetCaptureIDs(true)

	// Case 1: global static dedup OFF, appA per-session static dedup ON.
	// ForwardMappingChannel on egress must NOT overwrite appA back to false.
	global.SetBufferOnFirstRequest(false)
	appA.SetBufferOnFirstRequest(true)
	global.ForwardMappingChannel(appA)
	if !appA.BufferOnFirstRequest() {
		t.Fatal("ForwardMappingChannel clobbered appA BufferOnFirstRequest from true to false")
	}

	// Case 2: global static dedup ON, appB per-session static dedup OFF.
	// ForwardMappingChannel on egress must NOT leak true onto appB.
	global.SetBufferOnFirstRequest(true)
	appB.SetBufferOnFirstRequest(false)
	global.ForwardMappingChannel(appB)
	if appB.BufferOnFirstRequest() {
		t.Fatal("ForwardMappingChannel leaked global BufferOnFirstRequest=true onto appB")
	}

	// StartRecordSession resets both firstReqSeen and BufferOnFirstRequest so
	// Session 1's static dedup never leaks onto a non-dedup Session 2 on a
	// reused global manager.
	appA.SetFirstRequestSignaled()
	if !appA.FirstReqSeenFast() {
		t.Fatal("expected FirstReqSeenFast to be true after SetFirstRequestSignaled")
	}
	appA.StartRecordSession()
	if appA.FirstReqSeenFast() {
		t.Fatal("StartRecordSession must reset FirstReqSeenFast")
	}
	if appA.BufferOnFirstRequest() {
		t.Fatal("StartRecordSession must reset BufferOnFirstRequest")
	}
}
