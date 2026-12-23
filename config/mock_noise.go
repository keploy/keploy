package config

// NoiseStrict reports whether strict enforcement of learned request-body noise
// is enabled under either spelling. Nil-safe.
func (t *Test) NoiseStrict() bool {
	if t == nil {
		return false
	}
	return t.MockNoiseStrict || t.SchemaNoiseStrict
}

// NormalizeMockNoise makes the two strict-noise spellings agree so any reader
// gets the same answer. Idempotent.
func (t *Test) NormalizeMockNoise() {
	if t == nil {
		return
	}
	strict := t.NoiseStrict()
	t.MockNoiseStrict, t.SchemaNoiseStrict = strict, strict
}
