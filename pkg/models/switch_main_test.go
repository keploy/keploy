package models

import (
	"testing"

	"go.keploy.io/server/v3/pkg/provenswitch/switchtest"
)

func TestMain(m *testing.M) { switchtest.Main(m) }

func TestARowStartsWithTheProvenSwitchOff(t *testing.T) { switchtest.OffAtEveryRowsStart(t) }
