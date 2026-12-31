package generic

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

func TestGeneric_CutPiece_CodeToWordWholeValuesOnly(t *testing.T) {
	newSess := func() *dynamicMatchSession {
		return &dynamicMatchSession{
			ctx: context.Background(),
			opts: dynamicval.Options{
				RecordedAt: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC),
				Now:        time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			},
		}
	}

	t.Run("url_host_alnum_to_word_not_refused", func(t *testing.T) {
		sess := newSess()
		handled, v := matchURLOrPathStructured(
			sess,
			"callback_url",
			"http://web01:3000/hooks/paid",
			"http://localhost:3000/hooks/paid",
		)
		if !handled || v.isRefused() {
			t.Fatalf("matchURLOrPathStructured(web01 -> localhost): handled=%v verdict=%+v, want non-refused", handled, v)
		}
	})

	t.Run("delimited_prefix_alnum_to_word_not_refused", func(t *testing.T) {
		sess := newSess()
		_, refused := matchDelimitedNameDateOrMinuteSuffixStatus(
			sess,
			"name",
			"web01_20261223",
			"localhost_20261224",
		)
		if refused {
			t.Fatalf("matchDelimitedNameDateOrMinuteSuffixStatus(web01_20261223 -> localhost_20261224): refused=true, want false")
		}
	})

	t.Run("sentence_word_alnum_to_word_not_refused", func(t *testing.T) {
		sess := newSess()
		v := matchGenericFreeTextBody(
			sess,
			"msg",
			"hello web01 world",
			"hello localhost world",
		)
		if v.isRefused() {
			t.Fatalf("matchGenericFreeTextBody(hello web01 world -> hello localhost world): verdict=%+v, want non-refused", v)
		}
	})

	t.Run("whole_alnum_code_to_word_still_refused", func(t *testing.T) {
		sess := newSess()
		v := sess.matchDynamicValue("status", "1KI6", "shipped")
		if !v.isRefused() {
			t.Fatalf("matchDynamicValue(1KI6 -> shipped): verdict=%+v, want refused", v)
		}
	})

	t.Run("whole_plain_words_still_refused", func(t *testing.T) {
		sess := newSess()
		v := sess.matchDynamicValue("domain", "acme", "evil")
		if !v.isRefused() {
			t.Fatalf("matchDynamicValue(acme -> evil): verdict=%+v, want refused", v)
		}
	})

	makeMQTTPublish := func(topic, payload string) *preparedGenericPayload {
		remLen := 2 + len(topic) + len(payload)
		raw := make([]byte, 0, 2+remLen)
		raw = append(raw, 0x30)
		for x := remLen; ; {
			b := byte(x % 128)
			x /= 128
			if x > 0 {
				b |= 0x80
			}
			raw = append(raw, b)
			if x == 0 {
				break
			}
		}
		raw = append(raw, byte(len(topic)>>8), byte(len(topic)))
		raw = append(raw, topic...)
		raw = append(raw, payload...)
		return prepareGenericPayload(raw, false)
	}

	t.Run("mqtt_topic_cutpiece_does_not_leak_into_json_payload", func(t *testing.T) {
		sess := newSess()
		rec := makeMQTTPublish("tenants/550e8400-e29b-41d4-a716-446655440000/events", `{"status":"1KI6"}`)
		live := makeMQTTPublish("tenants/661f9511-f3ac-52e5-b827-557766551111/events", `{"status":"shipped"}`)
		handled, v := matchMQTTPublishPayloadsWithPrep(sess, rec, live)
		if !handled || !v.isRefused() {
			t.Fatalf("MQTT JSON payload status 1KI6->shipped after differing topic: handled=%v verdict=%+v, want refused", handled, v)
		}
		if sess.opts.CutPiece {
			t.Fatalf("sess.opts.CutPiece leaked as true after matchMQTTPublishPayloadsWithPrep")
		}
	})

	t.Run("mqtt_topic_cutpiece_does_not_leak_into_plain_text_payload", func(t *testing.T) {
		sess := newSess()
		rec := makeMQTTPublish("tenants/550e8400-e29b-41d4-a716-446655440000/events", "1KI6")
		live := makeMQTTPublish("tenants/661f9511-f3ac-52e5-b827-557766551111/events", "shipped")
		handled, v := matchMQTTPublishPayloadsWithPrep(sess, rec, live)
		if !handled || !v.isRefused() {
			t.Fatalf("MQTT plain-text payload 1KI6->shipped after differing topic: handled=%v verdict=%+v, want refused", handled, v)
		}
		if sess.opts.CutPiece {
			t.Fatalf("sess.opts.CutPiece leaked as true after matchMQTTPublishPayloadsWithPrep")
		}
	})

	t.Run("mqtt_topic_alnum_segment_not_refused_when_payload_equal", func(t *testing.T) {
		sess := newSess()
		rec := makeMQTTPublish("nodes/web01/events", `{"ok":true}`)
		live := makeMQTTPublish("nodes/localhost/events", `{"ok":true}`)
		handled, v := matchMQTTPublishPayloadsWithPrep(sess, rec, live)
		if !handled || v.isRefused() {
			t.Fatalf("MQTT topic segment web01->localhost with equal payload: handled=%v verdict=%+v, want non-refused", handled, v)
		}
		if sess.opts.CutPiece {
			t.Fatalf("sess.opts.CutPiece leaked as true after matchMQTTPublishPayloadsWithPrep")
		}
	})
}
