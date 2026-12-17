module noiseidkeys

go 1.27.3

require go.keploy.io/server/v3 v3.0.0

// The lane builds against the keploy checkout it runs in: learn calls the
// learner (pkg/matcher) of the code under test. The app imports nothing of
// keploy's.
replace go.keploy.io/server/v3 => ../../../../..

// keploy's yaml fork (learn reads keploy's report with the decoder keploy
// writes it with) is replaced by the lane script from keploy's own go.mod,
// which also writes go.sum, in a copy of this directory: build it with
// noise-id-keys-linux.sh, not in place.
