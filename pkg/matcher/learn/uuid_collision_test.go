package learn

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestUUIDBirthdayCollisionsNeverRefuse verifies that 4-hex sub-word
// birthday collisions between all-changed random UUIDs and unrelated served
// UUIDs never cause false test refusals, while preserving strict whole-ID
// and standalone-ID dataflow tracking.
func TestUUIDBirthdayCollisionsNeverRefuse(t *testing.T) {
	const (
		path = "body.requestId"
		// All 5 groups differ between rec and live.
		recUUID  = "a1b2c3d4-1111-48d1-8aaa-0123456789ab"
		liveUUID = "e5f60718-2222-4c9e-9bbb-fedcba987654"
		// Unrelated UUIDs colliding on 4-hex group 3 with rec ("48d1") and live ("4c9e").
		servedCollidingRec  = "bb7ed9ee-670e-48d1-982f-b54b2b73982f"
		servedCollidingLive = "cc8fe0ff-781f-4c9e-a930-c65c3c84a930"
	)

	t.Run("served_payload_as_recorded_or_untimed_does_not_refuse", func(t *testing.T) {
		raws := append(eStartup(),
			eJobs(servedCollidingRec, "5").ServedAs(6).ServedAsRecorded(),
			ePgAnswered("mock-7", 80*time.Millisecond, time.Time{}, "SELECT id FROM jobs", []models.PostgresV3Cells{{{Value: servedCollidingLive}}}, "SELECT 1").ServedAs(7).ServedAsRecorded(),
		)
		got := classifyF(t, recUUID, liveUUID, nil, raws, nil)
		if got.Kind != KindNoise {
			t.Fatalf("4-hex collision in served payloads refused: kind=%s from=%q why=%q, want KindNoise", got.Kind, got.From.Mock, got.Why)
		}
	})

	t.Run("two_sided_birthday_collision_in_tookElsewhere_does_not_refuse", func(t *testing.T) {
		before := eRecAt.Add(-50 * time.Millisecond)
		// Another test's answer holds recUUID's 4-hex group ("48d1"), while an
		// earlier served leaf holds liveUUID's 4-hex group ("4c9e") inside an
		// unrelated UUID (its recorded value is a distinct unrelated UUID).
		// tookElsewhere must ignore both unrelated UUID fragments.
		const unrelatedRecUUID = "77001122-3344-4555-8666-778899aabbcc"
		earlier := []Earlier{{
			Mock:    "mock-8",
			At:      before,
			Payload: eLeaf(before, 6, "", "").Payload,
			Seen: []Seen{{
				Side: Request,
				Leaf: Leaf{Path: "body.otherId", Type: String, Value: unrelatedRecUUID},
				Live: servedCollidingLive,
			}},
		}}
		otherTestSrc := eJobs(servedCollidingRec, "5").ServedAs(3).ServedAsRecorded().OfAnotherTest()
		got := ClassifyFollowing(clockedDrifts(), []string{path},
			Shape{Leaves: map[string]Leaf{path: {Path: path, Type: String, Value: liveUUID}}},
			Shape{Leaves: map[string]Leaf{path: {Path: path, Type: String, Value: recUUID}}},
			eRecAt, earlier, []Raw{otherTestSrc}, nil, nil, nil)[0]
		if got.Kind != KindNoise {
			t.Fatalf("two-sided UUID birthday collision refused: kind=%s from=%q why=%q, want KindNoise", got.Kind, got.From.Mock, got.Why)
		}
	})

	t.Run("30_random_uuids_with_deterministic_4hex_collisions_all_learn_noise", func(t *testing.T) {
		var raws []Raw
		raws = append(raws, eStartup()...)
		for i := 0; i < 30; i++ {
			grp := fmt.Sprintf("4%03x", i)
			id := fmt.Sprintf("%08x-%04x-%s-8%03x-%012x", 0x1000+i, 0x2000+i, grp, 0x300+i, 0x40000+i)
			raws = append(raws, ePg(fmt.Sprintf("mock-bg-%d", i), time.Duration(150-i)*time.Millisecond,
				"SELECT id FROM items", []models.PostgresV3Cells{{{Value: id}}}, "SELECT 1").ServedAs(10+i).ServedAsRecorded())
		}
		// Collide rec on "4005" and live on "4019".
		r := "aaaa0001-bbbb-4005-9111-111111111111"
		l := "cccc0002-dddd-4019-a222-222222222222"
		got := classifyF(t, r, l, nil, raws, nil)
		if got.Kind != KindNoise {
			t.Fatalf("30-UUID pool birthday collision refused: kind=%s from=%q why=%q, want KindNoise", got.Kind, got.From.Mock, got.Why)
		}
	})

	t.Run("whole_uuid_dataflow_remains_strict", func(t *testing.T) {
		raws := append(eStartup(), eJobs(recUUID, "5").ServedAs(6).ServedLive(eJobs(liveUUID, "6")))
		got := classifyF(t, recUUID, liveUUID, nil, raws, nil)
		if got.Kind != KindVariable || got.From.Mock != "mock-6" {
			t.Fatalf("whole-UUID copy from served mock: kind=%s from=%q why=%q, want KindVariable from mock-6", got.Kind, got.From.Mock, got.Why)
		}
	})

	t.Run("standalone_4hex_id_dataflow_remains_strict", func(t *testing.T) {
		// Unserved standalone 4-hex ID: F did not serve it unchanged, so the
		// learner must not suppress it as a UUID birthday collision.
		unserved := append(eStartup(), eJobs("48d1", "5"))
		got := classifyF(t, recUUID, liveUUID, nil, unserved, nil)
		if got.Kind != KindVariable || got.From.Mock != "mock-6" {
			t.Fatalf("standalone 48d1 in unserved mock must stay tracked: kind=%s from=%q why=%q, want KindVariable from mock-6", got.Kind, got.From.Mock, got.Why)
		}
		// Served-live standalone 4-hex ID that moved with the request: must bind
		// as KindVariable from mock-6.
		servedLive := append(eStartup(), eJobs("48d1", "5").ServedAs(6).ServedLive(eJobs("4c9e", "5")))
		gotLive := classifyF(t, recUUID, liveUUID, nil, servedLive, nil)
		if gotLive.Kind != KindVariable || gotLive.From.Mock != "mock-6" {
			t.Fatalf("standalone 48d1->4c9e in served mock must stay tracked: kind=%s from=%q why=%q, want KindVariable from mock-6", gotLive.Kind, gotLive.From.Mock, gotLive.Why)
		}
		// Served-as-recorded standalone 4-hex ID: tracked (not suppressed by
		// insideAnotherID) and explicitly refuted by follows.refute naming mock-6.
		servedSame := append(eStartup(), eJobs("48d1", "5").ServedAs(6).ServedAsRecorded())
		gotSame := classifyF(t, recUUID, liveUUID, nil, servedSame, nil)
		if gotSame.Kind != KindNoise || !strings.Contains(gotSame.Why, "mock-6") {
			t.Fatalf("standalone 48d1 served unchanged must be explicitly refuted naming mock-6: kind=%s from=%q why=%q", gotSame.Kind, gotSame.From.Mock, gotSame.Why)
		}
	})
}
