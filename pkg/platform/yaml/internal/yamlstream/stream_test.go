package yamlstream

import "testing"

func TestReleaseInputAndResetBytesClearTokensAndDropOversizedBuffers(t *testing.T) {
	sp := NewParserBytes([]byte("a: 1\nb: 2\n"))
	defer sp.Close()

	// Seed tokens with stale values past len (between len and cap) to verify
	// clear operates up to cap(tokens).
	sp.p.tokens = make([]yaml_token_t, 4, 16)
	for i := range sp.p.tokens[:cap(sp.p.tokens)] {
		sp.p.tokens[:cap(sp.p.tokens)][i].value = []byte("stale-payload")
	}
	sp.p.tokens = sp.p.tokens[:1]
	sp.p.raw_buffer = make([]byte, 32, 128<<10)
	sp.p.buffer = make([]byte, 32, 128<<10)

	sp.ReleaseInput()

	if sp.p.input_bytes != nil || sp.p.input_reader != nil {
		t.Fatalf("ReleaseInput did not clear input references")
	}
	if len(sp.p.tokens) != 0 {
		t.Fatalf("expected len(tokens)=0, got %d", len(sp.p.tokens))
	}
	for i, tok := range sp.p.tokens[:cap(sp.p.tokens)] {
		if tok.value != nil {
			t.Fatalf("tokens[%d].value not cleared up to cap", i)
		}
	}
	if cap(sp.p.raw_buffer) != 0 || cap(sp.p.buffer) != 0 {
		t.Fatalf("ReleaseInput did not drop oversized buffers: raw=%d buf=%d", cap(sp.p.raw_buffer), cap(sp.p.buffer))
	}

	// Oversized token slice (> 256 cap) must also be dropped in ReleaseInput.
	sp.p.tokens = make([]yaml_token_t, 1, 512)
	sp.ReleaseInput()
	if cap(sp.p.tokens) != 0 {
		t.Fatalf("ReleaseInput did not drop oversized tokens slice: cap=%d", cap(sp.p.tokens))
	}

	// ResetBytes must also clear tokens up to cap when reusing a modest slice.
	sp.p.tokens = make([]yaml_token_t, 2, 16)
	sp.p.tokens[:cap(sp.p.tokens)][10].value = []byte("stale-past-len")
	sp.p.tokens = sp.p.tokens[:0]
	sp.ResetBytes([]byte("k: v\n"))
	for i, tok := range sp.p.tokens[:cap(sp.p.tokens)] {
		if tok.value != nil {
			t.Fatalf("ResetBytes did not clear tokens[%d].value past len", i)
		}
	}
}
