// Package main tests for the PPROF_PORT server: dedicated mux, explicit
// timeouts, and only the pprof routes served.
package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPprofServerBounds(t *testing.T) {
	srv := newPprofServer()
	assert.Positive(t, srv.ReadHeaderTimeout, "headers must time out (Slowloris guard)")
	assert.Positive(t, srv.IdleTimeout)
	assert.Positive(t, srv.MaxHeaderBytes)
	require.NotNil(t, srv.Handler)
	assert.NotSame(t, http.DefaultServeMux, srv.Handler, "must not serve the process-wide DefaultServeMux")
}

func TestPprofServerRoutes(t *testing.T) {
	srv := httptest.NewServer(newPprofServer().Handler)
	defer srv.Close()

	index, err := http.Get(srv.URL + "/debug/pprof/")
	require.NoError(t, err)
	defer func() { _ = index.Body.Close() }()
	assert.Equal(t, http.StatusOK, index.StatusCode)

	cmdline, err := http.Get(srv.URL + "/debug/pprof/cmdline")
	require.NoError(t, err)
	defer func() { _ = cmdline.Body.Close() }()
	assert.Equal(t, http.StatusOK, cmdline.StatusCode)
	assert.True(t, strings.Contains(srv.URL, "127.0.0.1"), "test server sanity")

	notPprof, err := http.Get(srv.URL + "/")
	require.NoError(t, err)
	defer func() { _ = notPprof.Body.Close() }()
	assert.Equal(t, http.StatusNotFound, notPprof.StatusCode, "only /debug/pprof routes are served")
}
