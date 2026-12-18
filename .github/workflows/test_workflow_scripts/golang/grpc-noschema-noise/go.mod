module grpcnoschemanoise

go 1.27.3

require go.keploy.io/server/v3 v3.0.0

// The lane builds against the keploy checkout it runs in: verdict calls the
// learner (pkg/matcher/grpc) of the code under test.
replace go.keploy.io/server/v3 => ../../../../..

// keploy's yaml fork (verdict rewrites test cases with the emitter keploy
// writes them with) is replaced by the lane script from keploy's own go.mod.
