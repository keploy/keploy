//go:build !race

package http_test

// httpTestRaceOn is false in non-race builds where exact wall-time bounds apply.
const httpTestRaceOn = false
