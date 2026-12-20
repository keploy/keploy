package reportdb

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/safeyaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb/internal/yamlstream"
	"go.keploy.io/server/v3/utils"
	yamlLib "gopkg.in/yaml.v3"
)

const (
	yamlLongTagPrefix = "tag:yaml.org,2002:"

	// yamlNodeMemOverhead approximates the real Go heap footprint of one
	// yaml.Node struct plus its slice/string headers (~200-256 B on amd64),
	// preventing small-scalar documents from building multi-hundred-MiB trees
	// under the per-item byte cap.
	yamlNodeMemOverhead = 256

	maxTrackedItemAnchors     = 4096
	maxTrackedItemAnchorBytes = 4 << 20 // 4 MiB total across tracked item anchor names
)

type itemAnchorTracker struct {
	seen      map[string]struct{}
	nameBytes int64
	overflow  bool
}

func newItemAnchorTracker() *itemAnchorTracker {
	return &itemAnchorTracker{seen: make(map[string]struct{})}
}

func (t *itemAnchorTracker) record(name string) {
	if t == nil || name == "" {
		return
	}
	if _, ok := t.seen[name]; ok {
		return
	}
	if len(t.seen) < maxTrackedItemAnchors && t.nameBytes+int64(len(name)) <= maxTrackedItemAnchorBytes {
		t.seen[name] = struct{}{}
		t.nameBytes += int64(len(name))
		return
	}
	t.overflow = true
}

func (t *itemAnchorTracker) mayHaveSeen(name string) bool {
	if t == nil {
		return false
	}
	if t.overflow {
		return true
	}
	_, ok := t.seen[name]
	return ok
}

// errCrossItemAnchor signals that a test item or tail head key aliased an
// anchor defined in an earlier test item (which streaming discarded to keep
// O(1) memory). StreamReport falls back to bounded whole-file decode when the
// file fits boundedFallbackBytes.
var errCrossItemAnchor = errors.New("cross-item YAML anchor")

// errRootMergeTests signals that a root-level YAML merge key (<<:) provides a
// "tests" entry. StreamReport falls back to bounded whole-file decode when the
// file fits boundedFallbackBytes.
var errRootMergeTests = errors.New("root merge key defines tests")

type yamlCallbackError struct {
	err error
}

func (e yamlCallbackError) Error() string { return e.err.Error() }
func (e yamlCallbackError) Unwrap() error { return e.err }

type ctxReader struct {
	ctx     context.Context
	r       io.Reader
	lastErr error
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		c.lastErr = err
		return 0, err
	}
	n, err := c.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		c.lastErr = err
	}
	return n, err
}

func streamYAMLReport(
	ctx context.Context,
	r io.Reader,
	maxItem int64,
	onTest func(*models.TestResult) error,
) (*models.TestReport, streamMeta, error) {
	var meta streamMeta
	if maxItem <= 0 {
		maxItem = DefaultMaxItemBytes
	}

	cr := &ctxReader{ctx: ctx, r: r}
	sp := yamlstream.NewParser(cr)
	defer sp.Close()
	sp.SetMaxScalarBytes(maxItem)

	ev, err := sp.NextEvent()
	if err != nil {
		return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
	}
	if ev.Type != yamlstream.StreamStartEvent {
		return nil, meta, fmt.Errorf("%s failed to decode the report file. error: unexpected YAML stream start", utils.Emoji)
	}

	ev, err = sp.NextEvent()
	if err != nil {
		return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
	}
	if ev.Type == yamlstream.StreamEndEvent {
		// Empty YAML file returns io.EOF in yaml.NewDecoder.Decode(&doc).
		return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, io.EOF)
	}
	if ev.Type != yamlstream.DocumentStartEvent {
		return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected YAML document start", utils.Emoji)
	}

	rootEv, err := sp.NextEvent()
	if err != nil {
		return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
	}
	if rootEv.Type == yamlstream.DocumentEndEvent {
		return &models.TestReport{}, meta, nil
	}
	if isYAMLNullEvent(rootEv) {
		if _, err := sp.NextEvent(); err != nil {
			return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
		}
		return &models.TestReport{}, meta, nil
	}
	if rootEv.Type != yamlstream.MappingStartEvent {
		sp.SetMaxScalarBytes(maxItem)
		var used int64
		node, berr := buildYAMLNode(ctx, sp, rootEv, nil, nil, maxItem, &used)
		if berr != nil {
			return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, berr, maxItem)
		}
		var doc models.TestReport
		if derr := node.Decode(&doc); derr != nil {
			return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, derr)
		}
		return &doc, meta, nil
	}

	headMap := &yamlLib.Node{
		Kind:   yamlLib.MappingNode,
		Tag:    "!!map",
		Line:   rootEv.Line,
		Column: rootEv.Column,
	}
	if rootEv.FlowStyle {
		headMap.Style |= yamlLib.FlowStyle
	}
	headAnchors := make(map[string]*yamlLib.Node)
	if rootEv.Anchor != "" {
		headMap.Anchor = rootEv.Anchor
		headAnchors[rootEv.Anchor] = headMap
	}

	var headUsed int64
	seenTestsKey := false
	seenItemAnchors := newItemAnchorTracker()
	for {
		if err := ctx.Err(); err != nil {
			return nil, meta, err
		}
		sp.SetMaxScalarBytes(maxItem)

		keyEv, err := sp.NextEvent()
		if err != nil {
			return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
		}
		if keyEv.Type == yamlstream.MappingEndEvent {
			break
		}
		keyNode, _, err := buildYAMLNodeWithEnd(ctx, sp, keyEv, headAnchors, nil, seenItemAnchors, maxItem, &headUsed)
		if err != nil {
			return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
		}

		isTestsKey, keyErr := isYAMLTestsKey(keyNode)
		if keyErr != nil {
			return nil, meta, keyErr
		}
		if isTestsKey {
			if seenTestsKey {
				return nil, meta, fmt.Errorf("%s failed to decode the report file. error: yaml: mapping key \"tests\" already defined", utils.Emoji)
			}
			seenTestsKey = true
			valEv, err := sp.NextEvent()
			if err != nil {
				return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
			}
			switch valEv.Type {
			case yamlstream.SequenceStartEvent:
				meta.hasTests = true
				if valEv.Anchor != "" {
					delete(headAnchors, valEv.Anchor)
					seenItemAnchors.record(valEv.Anchor)
				}
				if err := streamYAMLTestsSequence(ctx, sp, headAnchors, seenItemAnchors, maxItem, &meta, onTest); err != nil {
					var cbErr yamlCallbackError
					if errors.As(err, &cbErr) {
						return nil, meta, cbErr.err
					}
					if errors.Is(err, ErrItemTooLarge) || errors.Is(err, errCrossItemAnchor) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						return nil, meta, err
					}
					return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
				}
				if meta.stoppedEarly {
					return decodeYAMLHead(headMap, meta)
				}
			case yamlstream.ScalarEvent:
				if isYAMLNullEvent(valEv) {
					if valEv.Anchor != "" {
						n := scalarEventToNode(valEv)
						n.Anchor = valEv.Anchor
						headAnchors[valEv.Anchor] = n
					}
					continue
				}
				valNode := scalarEventToNode(valEv)
				var tmp []models.TestResult
				if derr := valNode.Decode(&tmp); derr != nil {
					return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, derr)
				}
			case yamlstream.AliasEvent:
				target := headAnchors[valEv.Value]
				if target == nil {
					return nil, meta, fmt.Errorf("%s failed to decode the report file. error: unknown anchor %q", utils.Emoji, valEv.Value)
				}
				if target.Kind == yamlLib.SequenceNode {
					meta.hasTests = true
					emitted := 0
					for _, child := range target.Content {
						if err := ctx.Err(); err != nil {
							return nil, meta, err
						}
						if isYAMLNullNode(child) {
							continue
						}
						var tc models.TestResult
						if derr := child.Decode(&tc); derr != nil {
							return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, derr)
						}
						emitted++
						if onTest != nil {
							if err := onTest(&tc); err != nil {
								if errors.Is(err, ErrStopIteration) {
									meta.stoppedEarly = true
									return decodeYAMLHead(headMap, meta)
								}
								return nil, meta, err
							}
						}
					}
					if emitted == 0 {
						meta.nonNilEmpty = true
					}
				} else {
					var tmp []models.TestResult
					if derr := target.Decode(&tmp); derr != nil {
						return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, derr)
					}
				}
			default:
				var used int64
				badNode, berr := buildYAMLNode(ctx, sp, valEv, headAnchors, nil, maxItem, &used)
				if berr != nil {
					return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, berr, maxItem)
				}
				var tmp []models.TestResult
				if derr := badNode.Decode(&tmp); derr != nil {
					return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, derr)
				}
			}
			continue
		}

		valEv, err := sp.NextEvent()
		if err != nil {
			return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
		}
		valNode, _, err := buildYAMLNodeWithEnd(ctx, sp, valEv, headAnchors, nil, seenItemAnchors, maxItem, &headUsed)
		if err != nil {
			return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
		}
		if keyNode.Kind == yamlLib.ScalarNode && keyNode.Tag == "!!merge" {
			hasMergedTests, merr := mappingContainsTestsKey(valNode, 0)
			if merr != nil {
				return nil, meta, merr
			}
			if hasMergedTests {
				return nil, meta, errRootMergeTests
			}
		}
		headMap.Content = append(headMap.Content, keyNode, valNode)
	}

	if _, err := sp.NextEvent(); err != nil {
		return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
	}

	return decodeYAMLHead(headMap, meta)
}

func decodeYAMLHead(headMap *yamlLib.Node, meta streamMeta) (*models.TestReport, streamMeta, error) {
	var head models.TestReport
	if err := headMap.Decode(&head); err != nil {
		return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, err)
	}
	return &head, meta, nil
}

func isYAMLNullEvent(ev yamlstream.Event) bool {
	if ev.Type != yamlstream.ScalarEvent {
		return false
	}
	if ev.Tag != "" && ev.Tag != "!" {
		return shortYAMLTag(ev.Tag) == "!!null"
	}
	return ev.ScalarStyle == yamlstream.PlainScalarStyle && isYAMLNull(ev.Value)
}

func resolveYAMLAlias(n *yamlLib.Node) *yamlLib.Node {
	for i := 0; n != nil && n.Kind == yamlLib.AliasNode && i < 64; i++ {
		n = n.Alias
	}
	return n
}

func isYAMLTestsKey(keyNode *yamlLib.Node) (bool, error) {
	resolved := resolveYAMLAlias(keyNode)
	if resolved == nil || resolved.Kind != yamlLib.ScalarNode {
		return false, nil
	}
	if resolved.Tag == "!!null" {
		return false, nil
	}
	if resolved.Tag == "!!binary" {
		decoded, err := base64.StdEncoding.DecodeString(resolved.Value)
		if err != nil {
			return false, fmt.Errorf("%s failed to decode the report file. error: yaml: cannot decode !!binary key: %w", utils.Emoji, err)
		}
		return string(decoded) == "tests", nil
	}
	var decoded string
	if err := resolved.Decode(&decoded); err != nil {
		return false, nil
	}
	return decoded == "tests", nil
}

func mappingContainsTestsKey(n *yamlLib.Node, depth int) (bool, error) {
	if n == nil || depth > 32 {
		return false, nil
	}
	n = resolveYAMLAlias(n)
	if n == nil {
		return false, nil
	}
	switch n.Kind {
	case yamlLib.SequenceNode:
		for _, elem := range n.Content {
			has, err := mappingContainsTestsKey(elem, depth+1)
			if err != nil || has {
				return has, err
			}
		}
	case yamlLib.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			isT, err := isYAMLTestsKey(k)
			if err != nil || isT {
				return isT, err
			}
			rk := resolveYAMLAlias(k)
			if rk != nil && rk.Kind == yamlLib.ScalarNode && rk.Tag == "!!merge" {
				has, err := mappingContainsTestsKey(v, depth+1)
				if err != nil || has {
					return has, err
				}
			}
		}
	}
	return false, nil
}

// isYAMLNullNode reports whether n (following aliases) resolves to YAML null,
// which gopkg.in/yaml.v3 skips when unmarshaling elements of []TestResult.
func isYAMLNullNode(n *yamlLib.Node) bool {
	resolved := resolveYAMLAlias(n)
	return resolved != nil && resolved.Kind == yamlLib.ScalarNode && resolved.Tag == "!!null"
}

func streamYAMLTestsSequence(
	ctx context.Context,
	sp *yamlstream.Parser,
	headAnchors map[string]*yamlLib.Node,
	seenItemAnchors *itemAnchorTracker,
	maxItem int64,
	meta *streamMeta,
	onTest func(*models.TestResult) error,
) error {
	count := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		sp.SetMaxScalarBytes(maxItem)

		ev, err := sp.NextEvent()
		if err != nil {
			return err
		}
		if ev.Type == yamlstream.SequenceEndEvent {
			if count == 0 {
				meta.nonNilEmpty = true
			}
			return nil
		}

		var tc models.TestResult
		{
			itemStart := ev.StartIndex
			var itemUsed int64
			itemAnchors := make(map[string]*yamlLib.Node)
			itemNode, endIndex, err := buildYAMLNodeWithEnd(ctx, sp, ev, headAnchors, itemAnchors, seenItemAnchors, maxItem, &itemUsed)
			if err != nil {
				return err
			}
			for name := range itemAnchors {
				delete(headAnchors, name)
				seenItemAnchors.record(name)
			}
			span := int64(endIndex - itemStart)
			if span > maxItem {
				return fmt.Errorf("%w: exceeds %s per-item limit", ErrItemTooLarge, formatByteSize(maxItem))
			}
			if isYAMLNullNode(itemNode) {
				continue
			}

			if derr := itemNode.Decode(&tc); derr != nil {
				return derr
			}
			count++
		}

		if onTest != nil {
			if err := onTest(&tc); err != nil {
				if errors.Is(err, ErrStopIteration) {
					meta.stoppedEarly = true
					return nil
				}
				return yamlCallbackError{err: err}
			}
		}
	}
}

func buildYAMLNode(
	ctx context.Context,
	sp *yamlstream.Parser,
	first yamlstream.Event,
	headAnchors map[string]*yamlLib.Node,
	localAnchors map[string]*yamlLib.Node,
	maxBytes int64,
	used *int64,
) (*yamlLib.Node, error) {
	n, _, err := buildYAMLNodeWithEnd(ctx, sp, first, headAnchors, localAnchors, nil, maxBytes, used)
	return n, err
}

func buildYAMLNodeWithEnd(
	ctx context.Context,
	sp *yamlstream.Parser,
	first yamlstream.Event,
	headAnchors map[string]*yamlLib.Node,
	localAnchors map[string]*yamlLib.Node,
	priorItemAnchors *itemAnchorTracker,
	maxBytes int64,
	used *int64,
) (*yamlLib.Node, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	recordAnchor := func(n *yamlLib.Node, name string) {
		if name == "" {
			return
		}
		n.Anchor = name
		if localAnchors != nil {
			localAnchors[name] = n
		} else if headAnchors != nil {
			headAnchors[name] = n
		}
	}
	chargeBytes := func(n int64) error {
		if used == nil || maxBytes <= 0 {
			return nil
		}
		*used += n
		if *used > maxBytes {
			return fmt.Errorf("%w: exceeds %s per-item limit", ErrItemTooLarge, formatByteSize(maxBytes))
		}
		return nil
	}

	switch first.Type {
	case yamlstream.ScalarEvent:
		if err := chargeBytes(yamlNodeMemOverhead + int64(len(first.Value)) + int64(len(first.Tag)) + int64(len(first.Anchor))); err != nil {
			return nil, 0, err
		}
		n := scalarEventToNode(first)
		recordAnchor(n, first.Anchor)
		return n, first.EndIndex, nil

	case yamlstream.AliasEvent:
		if err := chargeBytes(yamlNodeMemOverhead + int64(len(first.Value))); err != nil {
			return nil, 0, err
		}
		var target *yamlLib.Node
		if localAnchors != nil {
			target = localAnchors[first.Value]
		}
		if target == nil && headAnchors != nil {
			target = headAnchors[first.Value]
		}
		if target == nil {
			if priorItemAnchors.mayHaveSeen(first.Value) {
				return nil, 0, fmt.Errorf("%w: yaml: cross-item anchor '%s' referenced", errCrossItemAnchor, first.Value)
			}
			return nil, 0, fmt.Errorf("yaml: unknown anchor '%s' referenced", first.Value)
		}
		n := &yamlLib.Node{
			Kind:   yamlLib.AliasNode,
			Value:  first.Value,
			Alias:  target,
			Line:   first.Line,
			Column: first.Column,
		}
		return n, first.EndIndex, nil

	case yamlstream.SequenceStartEvent:
		if err := chargeBytes(yamlNodeMemOverhead + int64(len(first.Tag)) + int64(len(first.Anchor))); err != nil {
			return nil, 0, err
		}
		n := &yamlLib.Node{
			Kind:   yamlLib.SequenceNode,
			Tag:    "!!seq",
			Line:   first.Line,
			Column: first.Column,
		}
		if first.Tag != "" && first.Tag != "!" {
			n.Tag = shortYAMLTag(first.Tag)
			n.Style |= yamlLib.TaggedStyle
		}
		if first.FlowStyle {
			n.Style |= yamlLib.FlowStyle
		}
		recordAnchor(n, first.Anchor)
		for {
			ev, err := sp.NextEvent()
			if err != nil {
				return nil, 0, err
			}
			if ev.Type == yamlstream.SequenceEndEvent {
				return n, ev.EndIndex, nil
			}
			child, _, err := buildYAMLNodeWithEnd(ctx, sp, ev, headAnchors, localAnchors, priorItemAnchors, maxBytes, used)
			if err != nil {
				return nil, 0, err
			}
			n.Content = append(n.Content, child)
		}

	case yamlstream.MappingStartEvent:
		if err := chargeBytes(yamlNodeMemOverhead + int64(len(first.Tag)) + int64(len(first.Anchor))); err != nil {
			return nil, 0, err
		}
		n := &yamlLib.Node{
			Kind:   yamlLib.MappingNode,
			Tag:    "!!map",
			Line:   first.Line,
			Column: first.Column,
		}
		if first.Tag != "" && first.Tag != "!" {
			n.Tag = shortYAMLTag(first.Tag)
			n.Style |= yamlLib.TaggedStyle
		}
		if first.FlowStyle {
			n.Style |= yamlLib.FlowStyle
		}
		recordAnchor(n, first.Anchor)
		for {
			kEv, err := sp.NextEvent()
			if err != nil {
				return nil, 0, err
			}
			if kEv.Type == yamlstream.MappingEndEvent {
				return n, kEv.EndIndex, nil
			}
			kNode, _, err := buildYAMLNodeWithEnd(ctx, sp, kEv, headAnchors, localAnchors, priorItemAnchors, maxBytes, used)
			if err != nil {
				return nil, 0, err
			}
			vEv, err := sp.NextEvent()
			if err != nil {
				return nil, 0, err
			}
			vNode, _, err := buildYAMLNodeWithEnd(ctx, sp, vEv, headAnchors, localAnchors, priorItemAnchors, maxBytes, used)
			if err != nil {
				return nil, 0, err
			}
			n.Content = append(n.Content, kNode, vNode)
		}

	default:
		return nil, 0, fmt.Errorf("yaml: unexpected event type %d", first.Type)
	}
}

func scalarEventToNode(ev yamlstream.Event) *yamlLib.Node {
	var style yamlLib.Style
	switch ev.ScalarStyle {
	case yamlstream.DoubleQuotedScalarStyle:
		style = yamlLib.DoubleQuotedStyle
	case yamlstream.SingleQuotedScalarStyle:
		style = yamlLib.SingleQuotedStyle
	case yamlstream.LiteralScalarStyle:
		style = yamlLib.LiteralStyle
	case yamlstream.FoldedScalarStyle:
		style = yamlLib.FoldedStyle
	}
	val := ev.Value
	tag := ""
	// Match gopkg.in/yaml.v3 parser.node: non-specific "!" is treated like an
	// untagged node (resolved by style/value), not forced to !!str.
	if ev.Tag != "" && ev.Tag != "!" {
		tag = shortYAMLTag(ev.Tag)
		style |= yamlLib.TaggedStyle
	} else if style != 0 {
		tag = "!!str"
	} else if val == "<<" {
		tag = "!!merge"
	} else if isYAMLNull(val) {
		tag = "!!null"
	}
	return &yamlLib.Node{
		Kind:   yamlLib.ScalarNode,
		Style:  style,
		Tag:    tag,
		Value:  val,
		Line:   ev.Line,
		Column: ev.Column,
	}
}

func shortYAMLTag(tag string) string {
	if strings.HasPrefix(tag, yamlLongTagPrefix) {
		return "!!" + tag[len(yamlLongTagPrefix):]
	}
	return tag
}

func isYAMLNull(v string) bool {
	switch v {
	case "", "~", "null", "Null", "NULL":
		return true
	default:
		return false
	}
}

func mapYAMLReadErr(ctx context.Context, readErr, err error, maxItem int64) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if readErr != nil {
		return readErr
	}
	if errors.Is(err, yamlstream.ErrScalarTooLarge) {
		return fmt.Errorf("%w: exceeds %s per-item limit", ErrItemTooLarge, formatByteSize(maxItem))
	}
	if errors.Is(err, ErrItemTooLarge) || errors.Is(err, safeyaml.ErrSizeChanged) || safeyaml.IsRefused(err) {
		return err
	}
	return fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, err)
}
