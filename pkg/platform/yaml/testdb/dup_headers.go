package testdb

import (
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

// normalizeDuplicateHTTPHeaders inspects spec's req.header and resp.header
// YAML mapping nodes for duplicate header keys (e.g. legacy Keploy 2-dev
// rerecordings that wrote identical duplicate header entries, or hand-edited
// files with repeated HTTP header lines) before yaml.v3 decodes the mapping
// into map[string]string (which otherwise rejects any duplicate key).
//
// Read semantics per repeated header key k with values v_0..v_{m-1}:
//   - If every occurrence of k has the exact same string value (the Keploy
//     2-dev rerecord duplicate bug, where curl confirms the header appeared
//     once), keep the single value rather than corrupting single-value headers
//     such as Cookie or Keploy-Test-Id.
//   - If occurrences of k carry distinct values (HTTP repeated headers such as
//     Set-Cookie or X-Custom), fold them in arrival order with "," (RFC 9110
//     §5.3 — Keploy's canonical Header form) and return per-line byte lengths
//     so pkg.ToWireHTTPHeader replays each line separately on the wire.
//
// Non-header duplicate keys (such as duplicate spec/method/status_code keys)
// are left untouched so yaml.v3 continues rejecting malformed YAML.
//
// If no duplicate header keys exist, spec is returned unchanged with zero
// allocations.
func normalizeDuplicateHTTPHeaders(spec *yamlLib.Node, tcName string, logger *zap.Logger) (work *yamlLib.Node, reqLines, respLines models.HeaderLineLengths) {
	if spec == nil {
		return spec, nil, nil
	}
	root := spec
	if root.Kind == yamlLib.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	if root.Kind != yamlLib.MappingNode {
		return spec, nil, nil
	}

	reqHdr := findHeaderMapNode(root, "req")
	respHdr := findHeaderMapNode(root, "resp")
	reqDup := hasDuplicateScalarKeys(reqHdr)
	respDup := hasDuplicateScalarKeys(respHdr)
	if !reqDup && !respDup {
		return spec, nil, nil
	}

	// Clone only the minimal mapping path so the caller's yaml.Node is never
	// mutated in place.
	cloned := cloneYAMLNode(spec)
	cRoot := cloned
	if cRoot.Kind == yamlLib.DocumentNode && len(cRoot.Content) == 1 {
		cRoot = cRoot.Content[0]
	}
	if reqDup {
		reqLines = collapseDuplicateHeaderMap(findHeaderMapNode(cRoot, "req"), tcName, "req.header", logger)
	}
	if respDup {
		respLines = collapseDuplicateHeaderMap(findHeaderMapNode(cRoot, "resp"), tcName, "resp.header", logger)
	}
	return cloned, reqLines, respLines
}

func findHeaderMapNode(specMap *yamlLib.Node, section string) *yamlLib.Node {
	if specMap == nil || specMap.Kind != yamlLib.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(specMap.Content); i += 2 {
		if specMap.Content[i].Kind == yamlLib.ScalarNode && specMap.Content[i].Value == section {
			sec := specMap.Content[i+1]
			if sec.Kind != yamlLib.MappingNode {
				return nil
			}
			for j := 0; j+1 < len(sec.Content); j += 2 {
				if sec.Content[j].Kind == yamlLib.ScalarNode && sec.Content[j].Value == "header" {
					hdr := sec.Content[j+1]
					if hdr.Kind == yamlLib.MappingNode {
						return hdr
					}
					return nil
				}
			}
		}
	}
	return nil
}

func isCollapsibleHeaderKey(k *yamlLib.Node) bool {
	return k != nil && k.Kind == yamlLib.ScalarNode && k.Tag != "!!merge" && k.Tag != "!!null"
}

func resolveAlias(n *yamlLib.Node) *yamlLib.Node {
	for depth := 0; depth < 32 && n != nil && n.Kind == yamlLib.AliasNode && n.Alias != nil; depth++ {
		n = n.Alias
	}
	return n
}

func hasDuplicateScalarKeys(m *yamlLib.Node) bool {
	if m == nil || m.Kind != yamlLib.MappingNode || len(m.Content) < 4 {
		return false
	}
	seen := make(map[string]struct{}, len(m.Content)/2)
	for i := 0; i+1 < len(m.Content); i += 2 {
		k := m.Content[i]
		if !isCollapsibleHeaderKey(k) {
			continue
		}
		if _, exists := seen[k.Value]; exists {
			return true
		}
		seen[k.Value] = struct{}{}
	}
	return false
}

func collapseDuplicateHeaderMap(m *yamlLib.Node, tcName, section string, logger *zap.Logger) models.HeaderLineLengths {
	if m == nil || m.Kind != yamlLib.MappingNode {
		return nil
	}
	type entry struct {
		keyNode *yamlLib.Node
		valNode *yamlLib.Node
		vals    []string
	}
	type item struct {
		isPass  bool
		passK   *yamlLib.Node
		passV   *yamlLib.Node
		keyName string
	}

	var items []item
	byKey := make(map[string]*entry, len(m.Content)/2)

	for i := 0; i+1 < len(m.Content); i += 2 {
		kn, vn := m.Content[i], m.Content[i+1]
		resolved := resolveAlias(vn)
		if !isCollapsibleHeaderKey(kn) || resolved == nil || resolved.Kind != yamlLib.ScalarNode {
			items = append(items, item{isPass: true, passK: kn, passV: vn})
			continue
		}
		var val string
		if err := resolved.Decode(&val); err != nil {
			items = append(items, item{isPass: true, passK: kn, passV: vn})
			continue
		}
		if e, ok := byKey[kn.Value]; ok {
			e.vals = append(e.vals, val)
		} else {
			items = append(items, item{keyName: kn.Value})
			byKey[kn.Value] = &entry{keyNode: kn, valNode: vn, vals: []string{val}}
		}
	}

	var lines models.HeaderLineLengths
	newContent := make([]*yamlLib.Node, 0, len(items)*2)
	for _, it := range items {
		if it.isPass {
			newContent = append(newContent, it.passK, it.passV)
			continue
		}
		k := it.keyName
		e := byKey[k]
		if len(e.vals) == 1 {
			newContent = append(newContent, e.keyNode, e.valNode)
			continue
		}
		allSame := true
		for _, v := range e.vals[1:] {
			if v != e.vals[0] {
				allSame = false
				break
			}
		}
		if allSame {
			if logger != nil {
				logger.Warn("deduplicated identical repeated YAML header key from legacy recording",
					zap.String("testcase", tcName),
					zap.String("section", section),
					zap.String("header", k),
					zap.Int("occurrences", len(e.vals)))
			}
			newContent = append(newContent, e.keyNode, e.valNode)
			continue
		}
		joined := strings.Join(e.vals, ",")
		lens := make([]int, len(e.vals))
		for idx, v := range e.vals {
			lens[idx] = len(v)
		}
		if lines == nil {
			lines = make(models.HeaderLineLengths)
		}
		lines[k] = lens
		if logger != nil {
			logger.Warn("merged distinct repeated YAML header keys into multi-value header",
				zap.String("testcase", tcName),
				zap.String("section", section),
				zap.String("header", k),
				zap.Int("occurrences", len(e.vals)))
		}
		mergedVal := &yamlLib.Node{
			Kind:  yamlLib.ScalarNode,
			Tag:   "!!str",
			Value: joined,
		}
		newContent = append(newContent, e.keyNode, mergedVal)
	}
	m.Content = newContent
	return lines
}

func cloneYAMLNode(n *yamlLib.Node) *yamlLib.Node {
	if n == nil {
		return nil
	}
	return cloneYAMLNodeWithMap(n, make(map[*yamlLib.Node]*yamlLib.Node))
}

func cloneYAMLNodeWithMap(n *yamlLib.Node, seen map[*yamlLib.Node]*yamlLib.Node) *yamlLib.Node {
	if n == nil {
		return nil
	}
	if existing, ok := seen[n]; ok {
		return existing
	}
	cp := *n
	seen[n] = &cp
	if n.Alias != nil {
		cp.Alias = cloneYAMLNodeWithMap(n.Alias, seen)
	}
	if len(n.Content) > 0 {
		cp.Content = make([]*yamlLib.Node, len(n.Content))
		for i, c := range n.Content {
			cp.Content[i] = cloneYAMLNodeWithMap(c, seen)
		}
	}
	return &cp
}
