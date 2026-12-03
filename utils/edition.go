package utils

import (
	"net/http"
	"strings"
)

// DefaultEdition is the distribution edition reported by the open-source binary
// unless a downstream distribution overrides Edition at startup.
const DefaultEdition = "oss"

// Edition identifies the build's distribution ("oss" by default).
var Edition = DefaultEdition

// Outbound client identity headers sent on CLI requests to remote services.
const (
	ClientTypeHeader    = "X-Keploy-Client-Type"
	ClientVersionHeader = "X-Keploy-Client-Version"
	ClientEditionHeader = "X-Keploy-Client-Edition"
)

// CurrentEdition returns the normalized build edition, defaulting to
// DefaultEdition when Edition is blank.
func CurrentEdition() string {
	e := strings.ToLower(strings.TrimSpace(Edition))
	if e == "" {
		return DefaultEdition
	}
	return e
}

// VersionWithEdition returns Version tagged with SemVer 2.0.0 build metadata
// for CurrentEdition (for example "3.8.0+oss"), or "" when Version is blank.
// If Version already carries build metadata, CurrentEdition is appended as a
// dot-separated identifier unless already present.
func VersionWithEdition() string {
	return FormatVersionWithEdition(Version, CurrentEdition())
}

// FormatVersionWithEdition tags version with SemVer 2.0.0 build metadata for
// edition, returning "" when version is blank.
func FormatVersionWithEdition(version, edition string) string {
	v := strings.TrimSpace(version)
	if v == "" {
		return ""
	}
	ed := strings.ToLower(strings.TrimSpace(edition))
	if ed == "" {
		ed = DefaultEdition
	}
	if i := strings.IndexByte(v, '+'); i >= 0 {
		meta := v[i+1:]
		for _, part := range strings.Split(meta, ".") {
			if strings.EqualFold(part, ed) {
				return v
			}
		}
		if meta == "" {
			return v + ed
		}
		return v + "." + ed
	}
	return v + "+" + ed
}

// SetClientVersionHeaders sets the client type, version (with edition build
// metadata), and edition headers on h for outbound CLI requests using the
// package-level Version and Edition globals.
func SetClientVersionHeaders(h http.Header) {
	SetClientVersionHeadersFor(h, Version, CurrentEdition())
}

// SetClientVersionHeadersFor sets the client identity headers on h for an
// explicit version and edition, falling back to DevVersion and CurrentEdition
// when blank.
func SetClientVersionHeadersFor(h http.Header, version, edition string) {
	if h == nil {
		return
	}
	ed := strings.ToLower(strings.TrimSpace(edition))
	if ed == "" {
		ed = CurrentEdition()
	}
	h.Set(ClientTypeHeader, ed+"-cli")
	h.Set(ClientEditionHeader, ed)
	ver := FormatVersionWithEdition(version, ed)
	if ver == "" {
		ver = FormatVersionWithEdition(DevVersion, ed)
	}
	h.Set(ClientVersionHeader, ver)
}
