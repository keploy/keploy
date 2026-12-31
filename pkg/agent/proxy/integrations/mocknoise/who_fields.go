package mocknoise

import "strings"

// whoFieldTokens lists canonical entity, actor, party, and credential field
// tokens used to identify WHO fields (customers, users, tenants, accounts,
// organizations, credentials, and similar party identifiers).
//
// Structural container and routing names (key, path, table, collection, topic,
// queue, op) are intentionally excluded so job identifiers carried inside
// structural paths (such as Redis key.seg.1 or HTTP url.path.1) are not
// misclassified as WHO fields.
var whoFieldTokens = map[string]struct{}{
	"tenant":        {},
	"tenants":       {},
	"tenantid":      {},
	"customer":      {},
	"customers":     {},
	"customerid":    {},
	"cust":          {},
	"custid":        {},
	"org":           {},
	"orgs":          {},
	"orgid":         {},
	"organization":  {},
	"organizations": {},
	"organisation":  {},
	"organisations": {},
	"company":       {},
	"companies":     {},
	"companyid":     {},
	"account":       {},
	"accounts":      {},
	"accountid":     {},
	"acct":          {},
	"accts":         {},
	"acctid":        {},
	"workspace":     {},
	"workspaces":    {},
	"workspaceid":   {},
	"client":        {},
	"clients":       {},
	"clientid":      {},
	"merchant":      {},
	"merchants":     {},
	"merchantid":    {},
	"partner":       {},
	"partners":      {},
	"partnerid":     {},
	"owner":         {},
	"owners":        {},
	"ownerid":       {},
	"user":          {},
	"users":         {},
	"userid":        {},
	"username":      {},
	"usernames":     {},
	"member":        {},
	"members":       {},
	"memberid":      {},
	"actor":         {},
	"actors":        {},
	"actorid":       {},
	"subject":       {},
	"subjects":      {},
	"principal":     {},
	"principals":    {},
	"project":       {},
	"projects":      {},
	"projectid":     {},
	"namespace":     {},
	"namespaces":    {},
	"namespaceid":   {},
	"team":          {},
	"teams":         {},
	"teamid":        {},
	"group":         {},
	"groups":        {},
	"groupid":       {},
	"realm":         {},
	"realms":        {},
	"shop":          {},
	"shops":         {},
	"shopid":        {},
	"store":         {},
	"stores":        {},
	"storeid":       {},
	"seller":        {},
	"sellers":       {},
	"sellerid":      {},
	"buyer":         {},
	"buyers":        {},
	"buyerid":       {},
	"payer":         {},
	"payers":        {},
	"payerid":       {},
	"payee":         {},
	"payees":        {},
	"payeeid":       {},
	"recipient":     {},
	"recipients":    {},
	"recipientid":   {},
	"sender":        {},
	"senders":       {},
	"senderid":      {},
	"subscriber":    {},
	"subscribers":   {},
	"subscriberid":  {},
	"brand":         {},
	"brands":        {},
	"brandid":       {},
	"slug":          {},
	"slugs":         {},
	"author":        {},
	"authors":       {},
	"authorid":      {},
	"profile":       {},
	"profiles":      {},
	"profileid":     {},
	"person":        {},
	"persons":       {},
	"employee":      {},
	"employees":     {},
	"vendor":        {},
	"vendors":       {},
	"supplier":      {},
	"suppliers":     {},
	"consumer":      {},
	"consumers":     {},
	"visitor":       {},
	"visitors":      {},
	"contact":       {},
	"contacts":      {},
	"beneficiary":   {},
	"beneficiaries": {},
	"patient":       {},
	"patients":      {},
	"driver":        {},
	"drivers":       {},
	"guest":         {},
	"guests":        {},
	"passenger":     {},
	"passengers":    {},
	"device":        {},
	"devices":       {},
	"deviceid":      {},
	"who":           {},
	"caller":        {},
	"callers":       {},
	"identity":      {},
	"identities":    {},
	"corp":          {},
	"corporation":   {},
	"corporations":  {},
	"entity":        {},
	"entities":      {},
	"party":         {},
	"parties":       {},
	"counterparty":  {},
	"holder":        {},
	"holders":       {},
	"branch":        {},
	"branches":      {},
	"email":         {},
	"emails":        {},
	"phone":         {},
	"phones":        {},
	"phonenumber":   {},
	"mobile":        {},
	"ssn":           {},
	"role":          {},
	"roles":         {},
	"scope":         {},
	"scopes":        {},
	"permission":    {},
	"permissions":   {},
	"token":         {},
	"tokens":        {},
	"secret":        {},
	"secrets":       {},
	"password":      {},
	"passwords":     {},
	"passwd":        {},
	"passphrase":    {},
	"pwd":           {},
	"session":       {},
	"sessions":      {},
	"sessionid":     {},
	"cookie":        {},
	"cookies":       {},
	"apikey":        {},
	"privatekey":    {},
	"auth":          {},
	"authid":        {},
	"authorization": {},
	"authorized":    {},
	"login":         {},
	"credential":    {},
	"credentials":   {},
	"signature":     {},
	"hmac":          {},
	"otp":           {},
	"jwt":           {},
	"bearer":        {},
	"assertion":     {},
	"uname":         {},
}

// exactSegmentOnlyWHOTokens holds short WHO/auth abbreviations that match only
// when they are an entire normalized path segment (avoiding false positives on
// compound names such as timestamp_ns, elapsed_ns, sub_region, or pin_count).
var exactSegmentOnlyWHOTokens = map[string]struct{}{
	"ns":  {},
	"sub": {},
	"sig": {},
	"pin": {},
	"sid": {},
	"uid": {},
}

// extraWHOValuePrefixes lists short entity prefixes that commonly appear before
// a separator or digit run in positional values (for example "usr-4711" or
// "acc-99") in addition to every token in whoFieldTokens.
var extraWHOValuePrefixes = map[string]struct{}{
	"usr":   {},
	"acc":   {},
	"mbr":   {},
	"merch": {},
	"comp":  {},
	"vend":  {},
	"supp":  {},
	"sub":   {},
}

// IsWHOField reports whether path names a WHO, entity, actor, party, or
// credential field. It checks every path segment and camelCase/delimited word
// (including adjacent two-word compounds such as "api"+"key" for X-Api-Key and
// exact-segment abbreviations such as "uid"/"sub"/"sid"/"ns"/"sig"/"pin")
// while intentionally excluding structural container names (key, path, table,
// collection, topic, queue, op).
func IsWHOField(path string) bool {
	s := strings.TrimSpace(path)
	if s == "" {
		return false
	}
	if hasExactWHOSegment(s) {
		return true
	}
	var match bool
	var prev string
	scanPathWordTokens(s, func(tok string) bool {
		if _, ok := whoFieldTokens[tok]; ok {
			match = true
			return false
		}
		if prev != "" {
			if _, ok := whoFieldTokens[prev+tok]; ok {
				match = true
				return false
			}
		}
		prev = tok
		return true
	})
	return match
}

func hasExactWHOSegment(path string) bool {
	n := len(path)
	i := 0
	var buf [16]byte
	for i < n {
		for i < n && (path[i] == '.' || path[i] == '/' || path[i] == ':' || path[i] == ' ' || path[i] == '\t') {
			i++
		}
		start := i
		for i < n && path[i] != '.' && path[i] != '/' && path[i] != ':' && path[i] != '[' {
			i++
		}
		seg := strings.TrimSpace(path[start:i])
		if segLen := len(seg); segLen > 0 && segLen <= len(buf) {
			for j := 0; j < segLen; j++ {
				buf[j] = toASCIILower(seg[j])
			}
			if _, ok := exactSegmentOnlyWHOTokens[string(buf[:segLen])]; ok {
				return true
			}
		}
		for i < n && path[i] != '.' && path[i] != '/' && path[i] != ':' {
			i++
		}
	}
	return false
}

func isASCIIHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isStandardUUIDString(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if s[i] != '-' {
				return false
			}
			continue
		}
		if !isASCIIHex(s[i]) {
			return false
		}
	}
	return true
}

func isAllASCIIHex(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isASCIIHex(s[i]) {
			return false
		}
	}
	return true
}

func isAllASCIIAlpha(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isASCIIAlpha(s[i]) {
			return false
		}
	}
	return true
}

func unwrapHexOrBracedUUID(s string) string {
	if len(s) >= 2 && s[0] == '{' && s[len(s)-1] == '}' {
		return s[1 : len(s)-1]
	}
	if len(s) >= 3 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		return s[2:]
	}
	return s
}

// IsWHOValuePrefix reports whether val starts with a WHO/entity prefix followed
// by a delimiter ("-", "_", ":", "/", ".") and a non-empty tail, or followed
// directly by digits (for example "cust-24567", "user-4711", "tenant-<uuid>",
// "acct:99", "customer24567", "cust12345a"). Standard or braced UUIDs, 0x-hex,
// pure-hex runs (e.g. "2ef5acc8-0351-47b8-a812-b80ceb3a79c9",
// "{2ef5acc8-0351-47b8-a812-b80ceb3a79c9}", "0xacc01234", "acc02345"), and
// digit-split non-WHO prefixes ("job1acc2-foo") return false: pure-hex prefixes
// like "acc" require a separator ("acc-", "acc_").
func IsWHOValuePrefix(val string) bool {
	s := strings.TrimSpace(val)
	if len(s) < 2 {
		return false
	}
	unwrapped := unwrapHexOrBracedUUID(s)
	if isStandardUUIDString(s) || isAllASCIIHex(s) || isStandardUUIDString(unwrapped) || isAllASCIIHex(unwrapped) {
		return false
	}
	sepIdx := strings.IndexAny(s, "-_:/.")
	if sepIdx > 0 && sepIdx+1 < len(s) {
		prefix := s[:sepIdx]
		if isAllASCIIAlpha(prefix) && hasWHOValuePrefixWord(prefix) {
			return true
		}
		lEnd := 0
		for lEnd < len(prefix) && isASCIIAlpha(prefix[lEnd]) {
			lEnd++
		}
		if lEnd >= 2 && lEnd < len(prefix) && isASCIIDigit(prefix[lEnd]) {
			head := prefix[:lEnd]
			if !isAllASCIIHex(head) && isWHOValuePrefixToken(strings.ToLower(head)) {
				return true
			}
		}
	}
	// Also check non-hex leading ASCII letters followed immediately by a digit
	// (e.g. "cust24567", "cust12345a", "user4711", "tenant99").
	letterEnd := 0
	for letterEnd < len(s) && isASCIIAlpha(s[letterEnd]) {
		letterEnd++
	}
	if letterEnd >= 2 && letterEnd < len(s) && isASCIIDigit(s[letterEnd]) {
		head := s[:letterEnd]
		if !isAllASCIIHex(head) {
			return isWHOValuePrefixToken(strings.ToLower(head))
		}
	}
	return false
}

func hasWHOValuePrefixWord(prefix string) bool {
	var match bool
	scanPathWordTokens(prefix, func(tok string) bool {
		if isWHOValuePrefixToken(tok) {
			match = true
			return false
		}
		return true
	})
	return match
}

func isWHOValuePrefixToken(tok string) bool {
	if _, ok := whoFieldTokens[tok]; ok {
		return true
	}
	_, ok := extraWHOValuePrefixes[tok]
	return ok
}

// scanPathWordTokens splits s into lowercased ASCII word tokens across
// punctuation, digits, and camelCase boundaries and passes each token to fn
// until fn returns false.
func scanPathWordTokens(s string, fn func(tok string) bool) {
	n := len(s)
	i := 0
	var buf [64]byte
	for i < n {
		for i < n && !isASCIIAlpha(s[i]) {
			i++
		}
		if i >= n {
			break
		}
		start := i
		if isASCIIUpper(s[i]) {
			i++
			// Consume either an acronym run ("ID", "HTTP") or TitleCase ("Tenant").
			if i < n && isASCIIUpper(s[i]) {
				for i < n && isASCIIUpper(s[i]) {
					// Keep the last uppercase letter as the start of a following
					// TitleCase word (e.g. "HTTPClient" -> "HTTP", "Client").
					if i+1 < n && isASCIILower(s[i+1]) {
						break
					}
					i++
				}
			} else {
				for i < n && isASCIILower(s[i]) {
					i++
				}
			}
		} else {
			for i < n && isASCIILower(s[i]) {
				i++
			}
		}
		wordLen := i - start
		if wordLen == 0 {
			continue
		}
		var tok string
		if wordLen <= len(buf) {
			for j := 0; j < wordLen; j++ {
				buf[j] = toASCIILower(s[start+j])
			}
			tok = string(buf[:wordLen])
		} else {
			tok = strings.ToLower(s[start:i])
		}
		if !fn(tok) {
			return
		}
	}
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIUpper(b byte) bool {
	return b >= 'A' && b <= 'Z'
}

func isASCIILower(b byte) bool {
	return b >= 'a' && b <= 'z'
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func toASCIILower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}
