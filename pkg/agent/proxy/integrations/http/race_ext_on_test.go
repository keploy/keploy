//go:build race

package http_test

// httpTestRaceOn is true when tests run under -race; under -race we verify
// answers, race freedom, and work counters rather than unscaled wall time.
const httpTestRaceOn = true
