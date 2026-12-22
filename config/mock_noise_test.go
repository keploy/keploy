package config

import "testing"

func TestTestNoiseAccessorsReadEitherSpelling(t *testing.T) {
	cases := []struct {
		name       string
		cfg        Test
		wantStrict bool
	}{
		{"unset", Test{}, false},
		{"canonical", Test{MockNoiseStrict: true}, true},
		{"pre-rename keploy.yml", Test{SchemaNoiseStrict: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.NoiseStrict(); got != tc.wantStrict {
				t.Errorf("NoiseStrict() = %v, want %v", got, tc.wantStrict)
			}
		})
	}
}

func TestTestNormalizeMockNoiseFillsBothDirections(t *testing.T) {
	c := Test{MockNoiseStrict: true}
	c.NormalizeMockNoise()
	if !c.SchemaNoiseStrict {
		t.Error("deprecated mirror not populated; a consumer still reading it would see strict off")
	}

	c = Test{SchemaNoiseStrict: true}
	c.NormalizeMockNoise()
	if !c.MockNoiseStrict {
		t.Error("canonical field not populated from the deprecated one")
	}

	c = Test{}
	c.NormalizeMockNoise()
	if c.NoiseStrict() {
		t.Error("normalize enabled a toggle that nothing had set")
	}
}

func TestTestNoiseAccessorsAreNilSafe(t *testing.T) {
	var c *Test
	if c.NoiseStrict() {
		t.Error("nil config reported noise enabled")
	}
	c.NormalizeMockNoise()
}

func TestYamlOnlyNoiseKeysAreNotClobberedByFlagDefaults(t *testing.T) {
	t.Run("yaml-only canonical key survives normalize", func(t *testing.T) {
		c := Test{MockNoiseStrict: true}
		c.NormalizeMockNoise()
		if !c.NoiseStrict() {
			t.Fatal("a keploy.yml-only mockNoiseStrict:true did not survive")
		}
	})

	t.Run("yaml-only deprecated key survives normalize", func(t *testing.T) {
		c := Test{SchemaNoiseStrict: true}
		c.NormalizeMockNoise()
		if !c.NoiseStrict() {
			t.Fatal("a keploy.yml-only schemaNoiseStrict:true did not survive")
		}
	})

	t.Run("an explicit false is not turned on by the other spelling's zero value", func(t *testing.T) {
		c := Test{MockNoiseStrict: false, SchemaNoiseStrict: false}
		c.NormalizeMockNoise()
		if c.NoiseStrict() {
			t.Fatal("normalize enabled strict that nothing had asked for")
		}
	})
}
