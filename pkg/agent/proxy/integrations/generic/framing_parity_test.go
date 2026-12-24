package generic

import (
	"context"
	"math/rand"
	"net"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// Parity regression rows using ONLY helpers present on origin/main
// (eofStore, tcpPair, readAnswer, recordedAs, recordedExchange, heldPast,
// arriving, until, eachSwitch, awaitEnd, awaitMiss). Every row in this file
// passes on BOTH origin/main and HEAD.

type parityExactStore struct{ eofStore }

func (parityExactStore) ExactServing() bool { return true }

func parityRand(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func parityFlip(src []byte, at, n int) []byte {
	out := append([]byte(nil), src...)
	for i := at; i < at+n; i++ {
		out[i] ^= 0x01
	}
	return out
}

func parityMock(name string, req []byte, resp string, filtered bool) *models.Mock {
	m := recordedAs(name, req)
	m.TestModeInfo.IsFiltered = filtered
	m.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: models.String, Data: resp}}}}
	return m
}

func parityStart(t *testing.T, exact bool, mocks []*models.Mock, wrap func(net.Conn) net.Conn) (*net.TCPConn, chan error) {
	t.Helper()
	all := append([]*models.Mock{recordedExchange("mock-ping", "PING", "PONG")}, mocks...)
	var db integrations.MockMemDb = eofStore{mocks: all}
	if exact {
		db = parityExactStore{eofStore{mocks: all}}
	}
	app, proxySide := tcpPair(t)
	conn := proxySide
	if wrap != nil {
		conn = wrap(proxySide)
	}
	done := make(chan error, 1)
	go func() {
		err := decodeGeneric(context.Background(), zap.NewNop(), []byte("PING"), conn, nil, db, models.OutgoingOptions{})
		_ = proxySide.Close()
		done <- err
	}()
	readAnswer(t, app, "PONG")
	return app, done
}

// TestFramingParityWithMain verifies framing shapes that must never regress
// relative to origin/main (every subtest passes identically on main and HEAD).
func TestFramingParityWithMain(t *testing.T) {
	t.Run("hold_36K_then_unfiltered_flip_at_38K", func(t *testing.T) {
		A := parityRand(201, 40<<10)
		B := parityRand(202, 4<<10)
		Af := parityFlip(A, 38<<10, 4)
		app, done := parityStart(t, false, []*models.Mock{
			parityMock("mock-a", A, "AOK", false),
			parityMock("mock-b", B, "BOK", true),
		}, func(c net.Conn) net.Conn {
			return &heldPast{Conn: arriving(c, len(Af)), cut: 36 << 10, rest: len(Af) - (36 << 10)}
		})
		if _, err := app.Write(Af); err != nil {
			t.Fatal(err)
		}
		readAnswer(t, app, "AOK")
		if _, err := app.Write(B); err != nil {
			t.Fatal(err)
		}
		readAnswer(t, app, "BOK")
		_ = app.Close()
		awaitEnd(t, done, "hold 36K flip 38K")
	})

	t.Run("header_then_body_never_split_prematurely", func(t *testing.T) {
		hdr := []byte("HDR-PREFIX-0123456789\r\n")
		body := append([]byte("status=paid\r\n"), parityRand(210, 4<<10)...)
		full := append(append([]byte(nil), hdr...), body...)
		unrecBody := append([]byte("status=void\r\n"), parityRand(211, 4<<10)...)
		unrecFull := append(append([]byte(nil), hdr...), unrecBody...)

		// Recorded H||body arrives in one write (or arriving whole): must match FULL, never split at H.
		t.Run("recorded_full_matches_full", func(t *testing.T) {
			app, done := parityStart(t, true, []*models.Mock{
				parityMock("mock-hdr", hdr, "HOK", true),
				parityMock("mock-full", full, "FOK", true),
			}, func(c net.Conn) net.Conn { return arriving(c, len(full)) })
			if _, err := app.Write(full); err != nil {
				t.Fatal(err)
			}
			readAnswer(t, app, "FOK")
			_ = app.Close()
			awaitEnd(t, done, "header+body full")
		})

		// Unrecorded H||body2 under exact serving: must stay whole and miss, never falsely serve H.
		t.Run("unrecorded_longer_variant_misses_under_exact", func(t *testing.T) {
			app, done := parityStart(t, true, []*models.Mock{
				parityMock("mock-hdr", hdr, "HOK", true),
				parityMock("mock-full", full, "FOK", true),
			}, func(c net.Conn) net.Conn { return arriving(c, len(unrecFull)) })
			if _, err := app.Write(unrecFull); err != nil {
				t.Fatal(err)
			}
			awaitMiss(t, done)
			_ = app.Close()
		})
	})

	t.Run("combined_recording_X_without_separate_parts_matches_XOK", func(t *testing.T) {
		partA := parityRand(215, 2<<10)
		partB := parityRand(216, 2<<10)
		combinedX := append(append([]byte(nil), partA...), partB...)
		for _, exact := range []bool{false, true} {
			mode := "fuzzy"
			if exact {
				mode = "exact"
			}
			t.Run(mode, func(t *testing.T) {
				app, done := parityStart(t, exact, []*models.Mock{
					parityMock("mock-x", combinedX, "XOK", exact),
				}, func(c net.Conn) net.Conn { return arriving(c, len(combinedX)) })
				if _, err := app.Write(partA); err != nil {
					t.Fatal(err)
				}
				if _, err := app.Write(partB); err != nil {
					t.Fatal(err)
				}
				readAnswer(t, app, "XOK")
				_ = app.Close()
				awaitEnd(t, done, "combined X without separate parts")
			})
		}
	})

	t.Run("shorter_completed_no_evidence_keeps_full_A", func(t *testing.T) {
		A := parityRand(220, 40<<10)
		S := append([]byte(nil), A[:36<<10]...)
		B := parityRand(221, 4<<10)
		for _, exact := range []bool{false, true} {
			name := "fuzzy"
			if exact {
				name = "exact"
			}
			t.Run(name, func(t *testing.T) {
				app, done := parityStart(t, exact, []*models.Mock{
					parityMock("mock-a", A, "AOK", exact),
					parityMock("mock-s", S, "SOK", exact),
					parityMock("mock-b", B, "BOK", true),
				}, func(c net.Conn) net.Conn {
					return &heldPast{Conn: arriving(c, len(A)), cut: 36 << 10, rest: len(A) - (36 << 10)}
				})
				if _, err := app.Write(A); err != nil {
					t.Fatal(err)
				}
				readAnswer(t, app, "AOK")
				if _, err := app.Write(B); err != nil {
					t.Fatal(err)
				}
				readAnswer(t, app, "BOK")
				_ = app.Close()
				awaitEnd(t, done, "shorter completed no evidence")
			})
		}
	})

	t.Run("pipelined_fuzzy_second_request_never_swallowed", func(t *testing.T) {
		a32 := parityRand(301, 32<<10)
		big := append(append([]byte(nil), a32...), parityRand(302, 108<<10)...)
		b4 := parityRand(303, 4<<10)
		b4f := parityFlip(b4, 4, 4)

		a128 := parityRand(311, 128<<10)
		b4b := parityRand(312, 4<<10)
		b4bf := parityFlip(b4b, 4, 4)

		a64 := parityRand(321, 64<<10)
		b4c := parityRand(322, 4<<10)
		b4cf := parityFlip(b4c, 4, 4)

		cases := []struct {
			name  string
			mocks []*models.Mock
			live  []byte
			bLive []byte
		}{
			{
				name: "short_exact_then_fuzzy_second",
				mocks: []*models.Mock{
					parityMock("mock-a", a32, "AOK", false),
					parityMock("mock-big", big, "GOK", false),
					parityMock("mock-b", b4, "BOK", true),
				},
				live:  big[:64<<10],
				bLive: b4f,
			},
			{
				name: "short_exact_then_longer_fuzzy_second",
				mocks: []*models.Mock{
					parityMock("mock-a", a128, "AOK", false),
					parityMock("mock-b", b4b, "BOK", true),
				},
				live:  a128[:64<<10],
				bLive: b4bf,
			},
			{
				name: "large_exact_then_fuzzy_second",
				mocks: []*models.Mock{
					parityMock("mock-a", a64, "AOK", true),
					parityMock("mock-b", b4c, "BOK", true),
				},
				live:  a64[:60<<10],
				bLive: b4cf,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				app, done := parityStart(t, false, tc.mocks, func(c net.Conn) net.Conn {
					return arriving(c, len(tc.live))
				})
				if _, err := app.Write(tc.live); err != nil {
					t.Fatal(err)
				}
				// Gate on AOK before sending B': proves live framed cleanly at
				// quietWindow without sleeping on a wall-clock margin.
				readAnswer(t, app, "AOK")
				if _, err := app.Write(tc.bLive); err != nil {
					t.Fatal(err)
				}
				readAnswer(t, app, "BOK")
				_ = app.Close()
				awaitEnd(t, done, tc.name)
			})
		}
	})
}
