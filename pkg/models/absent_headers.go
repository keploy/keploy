package models

import (
	"fmt"
	"slices"
	"strings"
)

// Validation bounds for absent agent-header excusal payloads sent on
// POST /agent/updatemockparams (MockFilterParams).
const (
	MaxAbsentAgentHeaderCount = 128
	MaxAbsentHeaderNameBytes  = 256
	MaxAbsentHeaderValueBytes = 8192
	MaxAbsentTotalBytes       = 64 * 1024
)

// protectedHeaderPrefixes lists lowercased header name prefixes on Keploy's
// single canonical protect list that must never be auto-excused.
var protectedHeaderPrefixes = []string{
	":",
	"keploy",
	"grpc-",
	"x-amz-",
}

// protectedHeaderNames lists exact lowercased header names (53 entries) on
// Keploy's single canonical protect list that must never be auto-excused by
// any header excusal rule (agent_headers, pod_identity_value, env_name_key,
// or learned_value_shape).
var protectedHeaderNames = map[string]struct{}{
	"authorization":             {},
	"proxy-authorization":       {},
	"cookie":                    {},
	"set-cookie":                {},
	"host":                      {},
	"content-type":              {},
	"content-length":            {},
	"content-encoding":          {},
	"transfer-encoding":         {},
	"content-md5":               {},
	"content-language":          {},
	"content-disposition":       {},
	"content-range":             {},
	"content-location":          {},
	"etag":                      {},
	"digest":                    {},
	"content-digest":            {},
	"connection":                {},
	"keep-alive":                {},
	"upgrade":                   {},
	"te":                        {},
	"trailer":                   {},
	"accept":                    {},
	"accept-encoding":           {},
	"accept-language":           {},
	"accept-charset":            {},
	"range":                     {},
	"if-match":                  {},
	"if-none-match":             {},
	"if-modified-since":         {},
	"if-unmodified-since":       {},
	"cache-control":             {},
	"pragma":                    {},
	"expect":                    {},
	"user-agent":                {},
	"origin":                    {},
	"referer":                   {},
	"x-forwarded-for":           {},
	"x-forwarded-host":          {},
	"x-forwarded-proto":         {},
	"idempotency-key":           {},
	"x-idempotency-key":         {},
	"x-csrf-token":              {},
	"x-xsrf-token":              {},
	"x-api-key":                 {},
	"api-key":                   {},
	"x-auth-token":              {},
	"x-access-token":            {},
	"x-goog-api-key":            {},
	"www-authenticate":          {},
	"x-forwarded-authorization": {},
	"soapaction":                {},
	"x-rpc-method":              {},
}

// sensitiveHeaderSubstrings lists substrings in lowercased header names (19
// entries) that indicate credentials, secrets, authentication material,
// signatures, or session state.
var sensitiveHeaderSubstrings = []string{
	"secret",
	"password",
	"passwd",
	"credential",
	"api-key",
	"apikey",
	"auth-token",
	"access-token",
	"private-key",
	"private",
	"session-token",
	"cookie",
	"token",
	"auth",
	"signature",
	"hmac",
	"session",
	"jwt",
	"bearer",
}

// IsProtectedHeader reports whether name is on Keploy's single canonical
// fail-closed protect list and must never be auto-excused. Empty or
// whitespace-only names return true (fail-closed).
func IsProtectedHeader(name string) bool {
	lk := strings.ToLower(strings.TrimSpace(name))
	if lk == "" {
		return true
	}
	for _, prefix := range protectedHeaderPrefixes {
		if strings.HasPrefix(lk, prefix) {
			return true
		}
	}
	if _, ok := protectedHeaderNames[lk]; ok {
		return true
	}
	for _, sub := range sensitiveHeaderSubstrings {
		if strings.Contains(lk, sub) {
			return true
		}
	}
	return false
}

// IsProtectedAbsentHeader reports whether key is on Keploy's canonical
// fail-closed protect list. It delegates directly to IsProtectedHeader.
func IsProtectedAbsentHeader(key string) bool {
	return IsProtectedHeader(key)
}

// ProtectedHeaderSpecs returns sorted defensive copies of Keploy's canonical
// protect-list rules: lowercased header prefixes (4), exact header names (53),
// and sensitive name substrings (19). Callers (including enterprise learn-time
// checks) can use this as the single source of truth without duplicating tables.
func ProtectedHeaderSpecs() (prefixes, exactNames, sensitiveSubstrings []string) {
	prefixes = slices.Clone(protectedHeaderPrefixes)
	slices.Sort(prefixes)

	exactNames = make([]string, 0, len(protectedHeaderNames))
	for name := range protectedHeaderNames {
		exactNames = append(exactNames, name)
	}
	slices.Sort(exactNames)

	sensitiveSubstrings = slices.Clone(sensitiveHeaderSubstrings)
	slices.Sort(sensitiveSubstrings)
	return prefixes, exactNames, sensitiveSubstrings
}

// IsValidAbsentHeaderName reports whether key is a non-empty RFC 7230 / 9110
// HTTP header field-name token within MaxAbsentHeaderNameBytes (no whitespace,
// CR/LF, control characters, or non-token bytes).
func IsValidAbsentHeaderName(key string) bool {
	if len(key) == 0 || len(key) > MaxAbsentHeaderNameBytes {
		return false
	}
	for i := 0; i < len(key); i++ {
		if !isAbsentHeaderTokenChar(key[i]) {
			return false
		}
	}
	return true
}

func isAbsentHeaderTokenChar(b byte) bool {
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

// ValidateAbsentAgentHeaders checks that any absent agent-header excusal rules
// carried by p contain only valid, non-protected header names, non-empty valid
// map values, and stay within count and byte-size limits.
func (p MockFilterParams) ValidateAbsentAgentHeaders() error {
	totalCount := len(p.AbsentPropagatedHeaders) + len(p.AbsentHopMintedHeaders) + len(p.AbsentMintedAgentKeys)
	if totalCount == 0 {
		return nil
	}
	if totalCount > MaxAbsentAgentHeaderCount {
		return fmt.Errorf("absent agent headers exceed maximum count of %d (got %d)", MaxAbsentAgentHeaderCount, totalCount)
	}
	totalBytes := 0
	validateKey := func(field, k string) error {
		if IsProtectedHeader(k) {
			return fmt.Errorf("%s contains protected header %q", field, strings.ToLower(strings.TrimSpace(k)))
		}
		if !IsValidAbsentHeaderName(k) {
			return fmt.Errorf("%s contains malformed header name %q", field, k)
		}
		totalBytes += len(k)
		if totalBytes > MaxAbsentTotalBytes {
			return fmt.Errorf("absent agent headers exceed maximum total size of %d bytes", MaxAbsentTotalBytes)
		}
		return nil
	}
	validateMap := func(field string, m map[string]string) error {
		for k, v := range m {
			if err := validateKey(field, k); err != nil {
				return err
			}
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("%s header %q has empty value", field, k)
			}
			if strings.ContainsAny(v, "\r\n\x00") {
				return fmt.Errorf("%s header %q contains invalid control character in value", field, k)
			}
			if len(v) > MaxAbsentHeaderValueBytes {
				return fmt.Errorf("%s header %q value exceeds maximum length of %d bytes", field, k, MaxAbsentHeaderValueBytes)
			}
			totalBytes += len(v)
			if totalBytes > MaxAbsentTotalBytes {
				return fmt.Errorf("absent agent headers exceed maximum total size of %d bytes", MaxAbsentTotalBytes)
			}
		}
		return nil
	}
	if err := validateMap("absentPropagatedHeaders", p.AbsentPropagatedHeaders); err != nil {
		return err
	}
	if err := validateMap("absentHopMintedHeaders", p.AbsentHopMintedHeaders); err != nil {
		return err
	}
	for _, k := range p.AbsentMintedAgentKeys {
		if err := validateKey("absentMintedAgentKeys", k); err != nil {
			return err
		}
	}
	return nil
}
