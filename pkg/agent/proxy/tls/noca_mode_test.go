package tls

import "testing"

func TestNoCAModeIsReversibleAndDoesNotMutateCAReadyChannel(t *testing.T) {
	ResetCAReadyForTest()
	t.Cleanup(ResetCAReadyForTest)

	if IsNoCAMode() {
		t.Fatal("expected IsNoCAMode() to be false after reset")
	}
	if ready, err := CAStatus(); ready || err != nil {
		t.Fatalf("expected unready baseline, got ready=%v err=%v", ready, err)
	}

	SetNoCAMode(true)
	if !IsNoCAMode() {
		t.Fatal("expected IsNoCAMode() to be true after SetNoCAMode(true)")
	}
	if ready, err := CAStatus(); !ready || err != nil {
		t.Fatalf("expected CAStatus ready=true err=nil in no-CA mode, got ready=%v err=%v", ready, err)
	}
	select {
	case <-CAReady():
	default:
		t.Fatal("expected CAReady() to be closed while no-CA mode is enabled")
	}

	// Clearing no-CA mode must restore the real unlatched caReadyCh barrier
	// so a subsequent replay phase still waits for real CA setup.
	SetNoCAMode(false)
	if IsNoCAMode() {
		t.Fatal("expected IsNoCAMode() to be false after SetNoCAMode(false)")
	}
	if ready, err := CAStatus(); ready || err != nil {
		t.Fatalf("expected unready CAStatus after clearing no-CA mode, got ready=%v err=%v", ready, err)
	}
	select {
	case <-CAReady():
		t.Fatal("CAReady() must not remain closed after SetNoCAMode(false)")
	default:
	}
}
