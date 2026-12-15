package models

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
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

// presenceDiscriminatorHeaders lists exact lowercased header names whose
// presence or absence changes request semantics (API versioning, pagination
// continuation, multi-tenancy, method override, preference negotiation) and
// must never be tolerated by the Pass-1 absent-header-key fallback tier.
var presenceDiscriminatorHeaders = map[string]struct{}{
	"prefer":                 {},
	"api-version":            {},
	"x-api-version":          {},
	"x-ms-continuation":      {},
	"x-tenant-id":            {},
	"x-http-method-override": {},
}

// IsPresenceDiscriminatorHeader reports whether name is on the presence-
// discriminator deny list and must never be tolerated as an absent recorded
// header key in the Pass-1 guarded fallback tier. Empty or whitespace-only
// names return true (fail-closed).
func IsPresenceDiscriminatorHeader(name string) bool {
	lk := strings.ToLower(strings.TrimSpace(name))
	if lk == "" {
		return true
	}
	norm := strings.ReplaceAll(lk, "_", "-")
	if _, ok := presenceDiscriminatorHeaders[norm]; ok {
		return true
	}
	if strings.Contains(norm, "continuation") || strings.Contains(norm, "tenant") {
		return true
	}
	return false
}

// IsPass1AbsentHeaderDenied reports whether name must never be tolerated as an
// absent recorded header key in the Pass-1 guarded fallback tier: either it is
// refused by the registered AbsentHeaderNamePolicy (fail-closed refuse-all
// when no policy is registered) or it is a presence discriminator
// (IsPresenceDiscriminatorHeader).
func IsPass1AbsentHeaderDenied(name string) bool {
	return !AllowsAbsentHeaderName(name, nil) || IsPresenceDiscriminatorHeader(name)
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

// AbsentHeaderNamePolicy reports whether an outgoing request header name may
// be excused when absent by name alone (per-test ExcusedAbsentHeaderNames and
// requestheader bucket entries). entryVals carries any raw noise-bucket values
// associated with the entry (nil for per-test lists). The registered predicate
// must be safe for concurrent calls and must not panic.
//
// Fail-closed default: when no policy is registered (or nil is registered),
// AllowsAbsentHeaderName refuses every header name.
type AbsentHeaderNamePolicy func(name string, entryVals []string) bool

var absentHeaderNamePolicy atomic.Pointer[AbsentHeaderNamePolicy]

// absentHeaderNamePolicyGen counts the registrations, so what was parsed under
// one policy is not read under another (AbsentHeaderNamePolicyGeneration).
var absentHeaderNamePolicyGen atomic.Uint64

// AbsentHeaderNamePolicyGeneration changes with every
// RegisterAbsentHeaderNamePolicy call. A cache of anything
// AllowsAbsentHeaderName decided reads it before it decides, and is stale once
// it differs.
func AbsentHeaderNamePolicyGeneration() uint64 { return absentHeaderNamePolicyGen.Load() }

// RegisterAbsentHeaderNamePolicy installs the process-wide predicate that
// decides whether an outgoing request header name may be excused when absent
// by name alone. Passing nil restores the fail-closed default (refuse all).
func RegisterAbsentHeaderNamePolicy(fn AbsentHeaderNamePolicy) {
	// After the store: a reader that saw the new count sees the new policy.
	defer absentHeaderNamePolicyGen.Add(1)
	if fn == nil {
		absentHeaderNamePolicy.Store(nil)
		return
	}
	p := fn
	absentHeaderNamePolicy.Store(&p)
}

// AllowsAbsentHeaderName reports whether name may be excused when absent by
// name alone according to the registered AbsentHeaderNamePolicy. Empty names
// and HTTP/2 pseudo-headers (starting with ":") are always refused
// fail-closed, and when no policy is registered every header name is refused.
func AllowsAbsentHeaderName(name string, entryVals []string) bool {
	lk := strings.ToLower(strings.TrimSpace(name))
	if lk == "" || strings.HasPrefix(lk, ":") {
		return false
	}
	p := absentHeaderNamePolicy.Load()
	if p == nil || *p == nil {
		return false
	}
	return (*p)(lk, entryVals)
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

// ValidateAbsentAgentHeaderShape validates that any absent agent-header
// excusal rules carried by p contain only valid RFC 7230/9110 header names,
// non-empty valid map values, and stay within count and byte-size limits.
// Unlike ValidateAbsentAgentHeaders, it does not reject valid-token protected
// or policy-refused header names so the agent route can drop them with a
// warning instead of returning HTTP 422 and aborting the whole test set.
func (p MockFilterParams) ValidateAbsentAgentHeaderShape() error {
	return p.validateAbsentAgentHeaders(false)
}

// ValidateAbsentAgentHeaders checks that any absent agent-header excusal rules
// carried by p contain only valid, allowed header names, non-empty valid map
// values, and stay within count and byte-size limits.
func (p MockFilterParams) ValidateAbsentAgentHeaders() error {
	return p.validateAbsentAgentHeaders(true)
}

func (p MockFilterParams) validateAbsentAgentHeaders(rejectDisallowed bool) error {
	totalCount := len(p.AbsentPropagatedHeaders) + len(p.AbsentHopMintedHeaders) + len(p.AbsentMintedAgentKeys)
	if totalCount == 0 && len(p.ExcusedAbsentHeaderNames) == 0 {
		return nil
	}
	if totalCount > MaxAbsentAgentHeaderCount {
		return fmt.Errorf("absent agent headers exceed maximum count (%d > %d)", totalCount, MaxAbsentAgentHeaderCount)
	}
	if len(p.ExcusedAbsentHeaderNames) > MaxAbsentAgentHeaderCount {
		return fmt.Errorf("excusedAbsentHeaderNames exceeds maximum count (%d > %d)", len(p.ExcusedAbsentHeaderNames), MaxAbsentAgentHeaderCount)
	}
	totalBytes := 0
	validateKey := func(field, k string, byteCounter *int, checkProtected bool) error {
		if rejectDisallowed && checkProtected && IsProtectedHeader(k) {
			return fmt.Errorf("%s contains protected header %q", field, strings.ToLower(strings.TrimSpace(k)))
		}
		if !IsValidAbsentHeaderName(k) {
			return fmt.Errorf("%s contains invalid header name %q", field, k)
		}
		*byteCounter += len(k)
		if *byteCounter > MaxAbsentTotalBytes {
			return fmt.Errorf("%s exceeds maximum total size (%d bytes)", field, MaxAbsentTotalBytes)
		}
		return nil
	}
	validateMap := func(field string, m map[string]string) error {
		for k, v := range m {
			if err := validateKey(field, k, &totalBytes, true); err != nil {
				return err
			}
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				return fmt.Errorf("%s[%q] value must be non-empty", field, k)
			}
			if len(v) > MaxAbsentHeaderValueBytes {
				return fmt.Errorf("%s[%q] value exceeds maximum length (%d > %d)", field, k, len(v), MaxAbsentHeaderValueBytes)
			}
			for i := 0; i < len(v); i++ {
				if v[i] == '\r' || v[i] == '\n' || v[i] == 0 {
					return fmt.Errorf("%s[%q] value contains invalid control character", field, k)
				}
			}
			totalBytes += len(v)
			if totalBytes > MaxAbsentTotalBytes {
				return fmt.Errorf("absent agent headers exceed maximum total size (%d bytes)", MaxAbsentTotalBytes)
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
		if err := validateKey("absentMintedAgentKeys", k, &totalBytes, true); err != nil {
			return err
		}
	}
	excusedBytes := 0
	for _, k := range p.ExcusedAbsentHeaderNames {
		if err := validateKey("excusedAbsentHeaderNames", k, &excusedBytes, false); err != nil {
			return err
		}
		if rejectDisallowed && !AllowsAbsentHeaderName(k, nil) {
			return fmt.Errorf("excusedAbsentHeaderNames contains disallowed header %q", strings.ToLower(strings.TrimSpace(k)))
		}
	}
	return nil
}

// DropProtectedAbsentAgentHeaders removes disallowed header names in place
// (allocating replacement maps/slices when modified so caller-owned inputs are
// not mutated) and returns the sorted unique list of lowercased dropped names:
//   - AbsentPropagatedHeaders, AbsentHopMintedHeaders, AbsentMintedAgentKeys:
//     drops names matched by IsProtectedHeader.
//   - ExcusedAbsentHeaderNames: drops names refused by AllowsAbsentHeaderName
//     (which refuses every name fail-closed when no policy is registered).
//
// Call ValidateAbsentAgentHeaderShape first so malformed or over-limit
// payloads still fail closed with HTTP 422.
func (p *MockFilterParams) DropProtectedAbsentAgentHeaders() []string {
	if p == nil {
		return nil
	}
	var droppedSet map[string]struct{}
	recordDrop := func(k string) {
		if droppedSet == nil {
			droppedSet = make(map[string]struct{})
		}
		droppedSet[strings.ToLower(strings.TrimSpace(k))] = struct{}{}
	}
	filterMap := func(m map[string]string) map[string]string {
		if len(m) == 0 {
			return m
		}
		hasProtected := false
		for k := range m {
			if IsProtectedHeader(k) {
				hasProtected = true
				break
			}
		}
		if !hasProtected {
			return m
		}
		kept := make(map[string]string, len(m))
		for k, v := range m {
			if IsProtectedHeader(k) {
				recordDrop(k)
				continue
			}
			kept[k] = v
		}
		if len(kept) == 0 {
			return nil
		}
		return kept
	}
	filterSlice := func(s []string, deny func(string) bool) []string {
		if len(s) == 0 {
			return s
		}
		hasDenied := false
		for _, k := range s {
			if deny(k) {
				hasDenied = true
				break
			}
		}
		if !hasDenied {
			return s
		}
		kept := make([]string, 0, len(s))
		for _, k := range s {
			if deny(k) {
				recordDrop(k)
				continue
			}
			kept = append(kept, k)
		}
		if len(kept) == 0 {
			return nil
		}
		return kept
	}
	p.AbsentPropagatedHeaders = filterMap(p.AbsentPropagatedHeaders)
	p.AbsentHopMintedHeaders = filterMap(p.AbsentHopMintedHeaders)
	p.AbsentMintedAgentKeys = filterSlice(p.AbsentMintedAgentKeys, IsProtectedHeader)
	p.ExcusedAbsentHeaderNames = filterSlice(p.ExcusedAbsentHeaderNames, func(k string) bool {
		return !AllowsAbsentHeaderName(k, nil)
	})

	if len(droppedSet) == 0 {
		return nil
	}
	out := make([]string, 0, len(droppedSet))
	for k := range droppedSet {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
