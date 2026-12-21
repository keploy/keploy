package mock

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	JudgeReplays()
	os.Exit(m.Run())
}
