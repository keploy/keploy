#!/bin/bash
# Shared local HTTPS PokeAPI fixture for all http-pokeapi E2E lanes
# (http_pokeapi, mock_mismatch, proven_record_mappings, client_mock_memory).
#
# Nothing in these lanes reaches the public internet. We serve the exact
# PokeAPI endpoints samples-go/http-pokeapi consumes over real HTTPS from an
# in-runner fixture bound to 127.0.0.1 under an RFC 6761 .test name (cannot
# resolve publicly), minting an ephemeral CA trusted only for the run, serving
# gzip-compressed JSON when the client sends Accept-Encoding: gzip (matching
# live pokeapi.co so Keploy's gzip record/replay path stays exercised), and
# stopping the fixture before replay so replay is proven offline.

POKEAPI_FIXTURE_HOST="${POKEAPI_FIXTURE_HOST:-pokeapi.e2e.test}"
POKEAPI_FIXTURE_PORT="${POKEAPI_FIXTURE_PORT:-8443}"
POKEAPI_FIXTURE_CA_FILE="/tmp/pokeapi-fixture-ca.crt"
POKEAPI_FIXTURE_CA_TRUST_PATH="/usr/local/share/ca-certificates/keploy-pokeapi-e2e.crt"
POKEAPI_FIXTURE_HOSTS_TAG="# keploy-pokeapi-e2e"
POKEAPI_FIXTURE_PID=""
POKEAPI_FIXTURE_CA_INSTALLED=""
POKEAPI_FIXTURE_HOSTS_ADDED=""
POKEAPI_REQ_FILE="internal/pokeapi/poke_req.go"
POKEAPI_REQ_BACKUP=""
POKEAPI_SUDO=""
if [ "$(id -u)" -ne 0 ]; then
    POKEAPI_SUDO="sudo"
fi

pokeapi_fixture_stop() {
    if [ -n "${POKEAPI_FIXTURE_PID:-}" ] && kill -0 "$POKEAPI_FIXTURE_PID" 2>/dev/null; then
        kill "$POKEAPI_FIXTURE_PID" 2>/dev/null || true
        wait "$POKEAPI_FIXTURE_PID" 2>/dev/null || true
    fi
    POKEAPI_FIXTURE_PID=""
}

pokeapi_fixture_cleanup() {
    pokeapi_fixture_stop
    if [ -n "${POKEAPI_REQ_BACKUP:-}" ] && [ -f "$POKEAPI_REQ_BACKUP" ]; then
        cp "$POKEAPI_REQ_BACKUP" "$POKEAPI_REQ_FILE" || true
        rm -f "$POKEAPI_REQ_BACKUP" || true
    fi
    if [ -n "${POKEAPI_FIXTURE_HOSTS_ADDED:-}" ]; then
        local grep_rc=0
        grep -v "$POKEAPI_FIXTURE_HOSTS_TAG" /etc/hosts > /tmp/pokeapi-hosts.clean || grep_rc=$?
        if [ "$grep_rc" -le 1 ] && [ -s /tmp/pokeapi-hosts.clean ]; then
            ${POKEAPI_SUDO:+$POKEAPI_SUDO }cp /tmp/pokeapi-hosts.clean /etc/hosts || true
        fi
        rm -f /tmp/pokeapi-hosts.clean || true
    fi
    if [ -n "${POKEAPI_FIXTURE_CA_INSTALLED:-}" ]; then
        ${POKEAPI_SUDO:+$POKEAPI_SUDO }rm -f "$POKEAPI_FIXTURE_CA_TRUST_PATH" || true
        ${POKEAPI_SUDO:+$POKEAPI_SUDO }update-ca-certificates --fresh >/dev/null 2>&1 || true
    fi
    rm -f /tmp/pokeapi-fixture /tmp/pokeapi-fixture.go "$POKEAPI_FIXTURE_CA_FILE" "${POKEAPI_FIXTURE_CA_FILE}.tmp" || true
}

pokeapi_fixture_start() {
    trap pokeapi_fixture_cleanup EXIT

    cat > /tmp/pokeapi-fixture.go <<'FIXTURE_EOF'
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

type namedURL struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type locationListResp struct {
	Count    int        `json:"count"`
	Next     *string    `json:"next"`
	Previous *string    `json:"previous"`
	Results  []namedURL `json:"results"`
}

type versionRate struct {
	Rate    int      `json:"rate"`
	Version namedURL `json:"version"`
}

type encounterMethodRate struct {
	EncounterMethod namedURL      `json:"encounter_method"`
	VersionDetails  []versionRate `json:"version_details"`
}

type encounterDetail struct {
	Chance          int      `json:"chance"`
	ConditionValues []any    `json:"condition_values"`
	MaxLevel        int      `json:"max_level"`
	Method          namedURL `json:"method"`
	MinLevel        int      `json:"min_level"`
}

type pokemonVersionDetail struct {
	EncounterDetails []encounterDetail `json:"encounter_details"`
	MaxChance        int               `json:"max_chance"`
	Version          namedURL          `json:"version"`
}

type pokemonEncounter struct {
	Pokemon        namedURL               `json:"pokemon"`
	VersionDetails []pokemonVersionDetail `json:"version_details"`
}

type locationAreaResp struct {
	EncounterMethodRates []encounterMethodRate `json:"encounter_method_rates"`
	GameIndex            int                   `json:"game_index"`
	ID                   int                   `json:"id"`
	Location             namedURL              `json:"location"`
	Name                 string                `json:"name"`
	Names                []struct {
		Language namedURL `json:"language"`
		Name     string   `json:"name"`
	} `json:"names"`
	PokemonEncounters []pokemonEncounter `json:"pokemon_encounters"`
}

type pokemonResp struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Height int    `json:"height"`
	Weight int    `json:"weight"`
	Stats  []struct {
		BaseStat int      `json:"base_stat"`
		Effort   int      `json:"effort"`
		Stat     namedURL `json:"stat"`
	} `json:"stats"`
	Types []struct {
		Slot int      `json:"slot"`
		Type namedURL `json:"type"`
	} `json:"types"`
}

// buildLocationArea returns a realistic PokeAPI location-area JSON body of
// ~27 KiB (>= 8 KiB) so strict mock-window replays exercise response spilling.
func buildLocationArea(base, area string) []byte {
	methods := []string{"walk", "old-rod", "good-rod", "super-rod", "surf"}
	versions := []string{"diamond", "pearl", "platinum", "heartgold", "soulsilver"}
	var rates []encounterMethodRate
	for i, m := range methods {
		var vds []versionRate
		for j, v := range versions {
			vds = append(vds, versionRate{
				Rate:    10 + i*5 + j,
				Version: namedURL{Name: v, URL: fmt.Sprintf("%s/version/%d/", base, j+1)},
			})
		}
		rates = append(rates, encounterMethodRate{
			EncounterMethod: namedURL{Name: m, URL: fmt.Sprintf("%s/encounter-method/%d/", base, i+1)},
			VersionDetails:  vds,
		})
	}
	species := []string{
		"tentacool", "tentacruel", "staryu", "magikarp", "gyarados",
		"pelipper", "wingull", "shellos", "gastrodon", "finneon",
		"lumineon", "buizel", "floatzel", "psyduck", "golduck",
		"bibarel", "bidoof", "starly", "staravia", "shinx",
		"luxio", "budew", "roselia", "kricketot", "kricketune",
	}
	var encs []pokemonEncounter
	for i, p := range species {
		var vds []pokemonVersionDetail
		for j, v := range versions[:3] {
			vds = append(vds, pokemonVersionDetail{
				MaxChance: 30 + (i+j)%50,
				Version:   namedURL{Name: v, URL: fmt.Sprintf("%s/version/%d/", base, j+1)},
				EncounterDetails: []encounterDetail{
					{
						Chance:          20,
						ConditionValues: []any{},
						MaxLevel:        20 + (i % 15),
						MinLevel:        10 + (i % 10),
						Method:          namedURL{Name: methods[i%len(methods)], URL: fmt.Sprintf("%s/encounter-method/%d/", base, (i%len(methods))+1)},
					},
				},
			})
		}
		encs = append(encs, pokemonEncounter{
			Pokemon:        namedURL{Name: p, URL: fmt.Sprintf("%s/pokemon/%d/", base, i+1)},
			VersionDetails: vds,
		})
	}
	resp := locationAreaResp{
		EncounterMethodRates: rates,
		GameIndex:            1,
		ID:                   1,
		Location:             namedURL{Name: strings.TrimSuffix(area, "-area"), URL: base + "/location/1/"},
		Name:                 area,
		PokemonEncounters:    encs,
	}
	b, err := json.Marshal(resp)
	check(err)
	return b
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		coding, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(coding), "gzip") {
			continue
		}
		rejected := false
		for _, param := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q == 0 {
					rejected = true
				}
			}
		}
		if !rejected {
			return true
		}
	}
	return false
}

func writeChunked(w http.ResponseWriter, payload []byte) {
	// Write in at least two parts with a Flush after the first so net/http
	// always frames the response with Transfer-Encoding: chunked and never
	// synthesizes a Content-Length header, matching live pokeapi.co.
	split := len(payload) / 2
	if split == 0 {
		_, _ = w.Write(payload)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return
	}
	_, _ = w.Write(payload[:split])
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	_, _ = w.Write(payload[split:])
}

func writeJSON(w http.ResponseWriter, r *http.Request, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Vary", "Accept-Encoding")
	if acceptsGzip(r.Header.Get("Accept-Encoding")) {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, err := zw.Write(body)
		check(err)
		check(zw.Close())
		w.Header().Set("Content-Encoding", "gzip")
		writeChunked(w, buf.Bytes())
		return
	}
	writeChunked(w, body)
}

func main() {
	if len(os.Args) != 4 {
		log.Fatal("usage: pokeapi-fixture <listen-addr> <server-name> <ca-cert-out>")
	}
	listenAddr, serverName, caOut := os.Args[1], os.Args[2], os.Args[3]
	notBefore, notAfter := time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(err)
	caTmpl := &x509.Certificate{
		SerialNumber:                serial(),
		Subject:                     pkix.Name{CommonName: "keploy pokeapi e2e CA"},
		NotBefore:                   notBefore,
		NotAfter:                    notAfter,
		IsCA:                        true,
		BasicConstraintsValid:       true,
		MaxPathLenZero:              true,
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{serverName},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	check(err)
	caCert, err := x509.ParseCertificate(caDER)
	check(err)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(err)
	leafTmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: serverName},
		DNSNames:     []string{serverName},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	check(err)

	_, port, err := net.SplitHostPort(listenAddr)
	check(err)
	base := fmt.Sprintf("https://%s:%s/api/v2", serverName, port)
	areas := []string{
		"canalave-city-area",
		"eterna-city-area",
		"pastoria-city-area",
		"sunyshore-city-area",
		"sinnoh-pokemon-league-area",
	}
	var listResults []namedURL
	areaBodies := make(map[string][]byte, len(areas))
	for i, a := range areas {
		listResults = append(listResults, namedURL{
			Name: a,
			URL:  fmt.Sprintf("%s/location-area/%d/", base, i+1),
		})
		areaBodies[a] = buildLocationArea(base, a)
	}
	listBody, err := json.Marshal(locationListResp{
		Count:   len(listResults),
		Results: listResults,
	})
	check(err)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/location-area", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, r, listBody)
	})
	mux.HandleFunc("/api/v2/location-area/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/api/v2/location-area/")
		name = strings.TrimSuffix(name, "/")
		body, ok := areaBodies[name]
		if !ok {
			body = buildLocationArea(base, name)
		}
		writeJSON(w, r, body)
	})
	mux.HandleFunc("/api/v2/pokemon/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/api/v2/pokemon/")
		name = strings.TrimSuffix(name, "/")
		var resp pokemonResp
		resp.ID = 72
		resp.Name = name
		resp.Height = 9
		resp.Weight = 455
		resp.Stats = append(resp.Stats, struct {
			BaseStat int      `json:"base_stat"`
			Effort   int      `json:"effort"`
			Stat     namedURL `json:"stat"`
		}{BaseStat: 40, Stat: namedURL{Name: "hp", URL: base + "/stat/1/"}})
		resp.Types = append(resp.Types, struct {
			Slot int      `json:"slot"`
			Type namedURL `json:"type"`
		}{Slot: 1, Type: namedURL{Name: "water", URL: base + "/type/11/"}})
		body, err := json.Marshal(resp)
		check(err)
		writeJSON(w, r, body)
	})

	tlsCert := tls.Certificate{
		Certificate: [][]byte{leafDER, caDER},
		PrivateKey:  leafKey,
	}
	ln, err := net.Listen("tcp4", listenAddr)
	check(err)
	srv := &http.Server{
		Handler:      mux,
		TLSConfig:    &tls.Config{Certificates: []tls.Certificate{tlsCert}},
		TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	check(os.WriteFile(caOut+".tmp", caPEM, 0o644))
	check(os.Rename(caOut+".tmp", caOut))
	log.Printf("HTTPS pokeapi fixture for %s listening on %s", serverName, listenAddr)
	if err := srv.ServeTLS(ln, "", ""); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	check(err)
	return n.Add(n, big.NewInt(1))
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
FIXTURE_EOF

    (cd /tmp && go build -o /tmp/pokeapi-fixture /tmp/pokeapi-fixture.go) || {
        echo "::error::failed to build local HTTPS pokeapi fixture"
        exit 1
    }
    rm -f "$POKEAPI_FIXTURE_CA_FILE" "${POKEAPI_FIXTURE_CA_FILE}.tmp"
    /tmp/pokeapi-fixture "127.0.0.1:${POKEAPI_FIXTURE_PORT}" "$POKEAPI_FIXTURE_HOST" "$POKEAPI_FIXTURE_CA_FILE" &
    POKEAPI_FIXTURE_PID=$!

    local _i
    for _i in $(seq 1 50); do
        if [ -s "$POKEAPI_FIXTURE_CA_FILE" ]; then
            break
        fi
        if ! kill -0 "$POKEAPI_FIXTURE_PID" 2>/dev/null; then
            echo "::error::local HTTPS pokeapi fixture exited before writing its CA certificate"
            exit 1
        fi
        sleep 0.1
    done
    if [ ! -s "$POKEAPI_FIXTURE_CA_FILE" ]; then
        echo "::error::local HTTPS pokeapi fixture did not write its CA certificate"
        exit 1
    fi

    ${POKEAPI_SUDO:+$POKEAPI_SUDO }cp "$POKEAPI_FIXTURE_CA_FILE" "$POKEAPI_FIXTURE_CA_TRUST_PATH" || {
        echo "::error::failed to install local pokeapi fixture CA certificate"
        exit 1
    }
    POKEAPI_FIXTURE_CA_INSTALLED=1
    ${POKEAPI_SUDO:+$POKEAPI_SUDO }update-ca-certificates >/dev/null || {
        echo "::error::failed to refresh CA trust store for local pokeapi fixture"
        exit 1
    }

    if ! grep -q "$POKEAPI_FIXTURE_HOSTS_TAG" /etc/hosts; then
        printf '127.0.0.1 %s %s\n' "$POKEAPI_FIXTURE_HOST" "$POKEAPI_FIXTURE_HOSTS_TAG" | ${POKEAPI_SUDO:+$POKEAPI_SUDO }tee -a /etc/hosts >/dev/null
    fi
    POKEAPI_FIXTURE_HOSTS_ADDED=1

    # Verify the fixture serves valid HTTPS with gzip + chunked framing (no Content-Length).
    local probe_headers
    probe_headers=$(curl -fsS --http1.1 --compressed -D - -o /dev/null "https://${POKEAPI_FIXTURE_HOST}:${POKEAPI_FIXTURE_PORT}/api/v2/location-area") || {
        echo "::error::local HTTPS pokeapi fixture readiness probe failed"
        exit 1
    }
    if ! printf '%s\n' "$probe_headers" | grep -iq '^content-encoding:[[:space:]]*gzip'; then
        echo "::error::local HTTPS pokeapi fixture did not respond with Content-Encoding: gzip"
        printf '%s\n' "$probe_headers"
        exit 1
    fi
    if ! printf '%s\n' "$probe_headers" | grep -iq '^transfer-encoding:[[:space:]]*chunked'; then
        echo "::error::local HTTPS pokeapi fixture did not respond with Transfer-Encoding: chunked"
        printf '%s\n' "$probe_headers"
        exit 1
    fi
    if printf '%s\n' "$probe_headers" | grep -iq '^content-length:'; then
        echo "::error::local HTTPS pokeapi fixture unexpectedly sent Content-Length on a chunked response"
        printf '%s\n' "$probe_headers"
        exit 1
    fi

    # Point the sample at the local HTTPS fixture instead of live pokeapi.co.
    POKEAPI_REQ_BACKUP="/tmp/poke_req.go.orig.$$"
    cp "$POKEAPI_REQ_FILE" "$POKEAPI_REQ_BACKUP"
    sed -i "s|https://pokeapi.co/api/v2|https://${POKEAPI_FIXTURE_HOST}:${POKEAPI_FIXTURE_PORT}/api/v2|g" "$POKEAPI_REQ_FILE" || exit 1
    if ! grep -q "https://${POKEAPI_FIXTURE_HOST}:${POKEAPI_FIXTURE_PORT}/api/v2" "$POKEAPI_REQ_FILE"; then
        echo "::error::failed to rewrite baseURL in ${POKEAPI_REQ_FILE} to local HTTPS fixture"
        exit 1
    fi
}
