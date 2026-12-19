package reportdb

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/safeyaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb/internal/yamlstream"
	"go.keploy.io/server/v3/utils"
	yamlLib "gopkg.in/yaml.v3"
)

const yamlLongTagPrefix = "tag:yaml.org,2002:"

type yamlCallbackError struct {
	err error
}

func (e yamlCallbackError) Error() string { return e.err.Error() }
func (e yamlCallbackError) Unwrap() error { return e.err }

type yamlCtxReader struct {
	ctx     context.Context
	r       io.Reader
	lastErr error
}

func (c *yamlCtxReader) Read(p []byte) (int, error) {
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
	skipTests bool,
	onTest func(*models.TestResult) error,
) (*models.TestReport, streamMeta, error) {
	var meta streamMeta
	if maxItem <= 0 {
		maxItem = DefaultMaxItemBytes
	}

	cr := &yamlCtxReader{ctx: ctx, r: r}
	sp := yamlstream.NewParser(cr)
	defer sp.Close()

	ev, err := sp.NextEvent()
	if err != nil {
		return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
	}
	if ev.Type != yamlstream.StreamStartEvent {
		return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected YAML stream start", utils.Emoji)
	}

	ev, err = sp.NextEvent()
	if err != nil {
		return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
	}
	if ev.Type == yamlstream.StreamEndEvent {
		// Empty YAML file matches yaml.NewDecoder returning io.EOF.
		return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, io.EOF)
	}
	if ev.Type != yamlstream.DocumentStartEvent {
		return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected YAML document start", utils.Emoji)
	}

	rootEv, err := sp.NextEvent()
	if err != nil {
		return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
	}

	if rootEv.Type == yamlstream.ScalarEvent && rootEv.ScalarStyle == yamlstream.PlainScalarStyle && isYAMLNull(rootEv.Value) {
		if _, err := drainYAMLDocTail(sp); err != nil {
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
	headAnchors := make(map[string]*yamlLib.Node)
	var headUsed int64
	seenTestsKey := false

	for {
		if err := ctx.Err(); err != nil {
			return nil, meta, err
		}
		sp.ClearDiscardScalars()
		sp.SetMaxScalarBytes(maxItem)

		keyEv, err := sp.NextEvent()
		if err != nil {
			return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
		}
		if keyEv.Type == yamlstream.MappingEndEvent {
			break
		}

		keyNode, err := buildYAMLNode(ctx, sp, keyEv, headAnchors, nil, maxItem, &headUsed)
		if err != nil {
			return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
		}

		isTestsKey := keyNode.Kind == yamlLib.ScalarNode && keyNode.Value == "tests"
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
				rootIndent := keyEv.Column - 1
				if rootIndent < 0 {
					rootIndent = 0
				}
				if skipTests {
					if err := skipYAMLTestsSequence(ctx, sp, rootIndent, valEv.FlowStyle); err != nil {
						return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
					}
				} else {
					count, err := streamYAMLTestsSequence(ctx, sp, headAnchors, maxItem, &meta, onTest)
					if err != nil {
						var cbErr yamlCallbackError
						if errors.As(err, &cbErr) {
							return nil, meta, cbErr.err
						}
						if errors.Is(err, ErrItemTooLarge) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
							return nil, meta, err
						}
						return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
					}
					if count == 0 && !meta.stoppedEarly {
						meta.nonNilEmpty = true
					}
					if meta.stoppedEarly {
						return decodeYAMLHead(headMap, meta)
					}
				}
			case yamlstream.ScalarEvent:
				if valEv.ScalarStyle == yamlstream.PlainScalarStyle && isYAMLNull(valEv.Value) {
					continue
				}
				badNode := scalarEventToNode(valEv)
				var tmp struct {
					Tests []models.TestResult `yaml:"tests"`
				}
				wrapper := &yamlLib.Node{
					Kind:    yamlLib.MappingNode,
					Tag:     "!!map",
					Content: []*yamlLib.Node{keyNode, badNode},
				}
				if derr := wrapper.Decode(&tmp); derr != nil {
					return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, derr)
				}
			case yamlstream.AliasEvent:
				target := headAnchors[valEv.Value]
				if target == nil {
					return nil, meta, fmt.Errorf("%s failed to decode the report file. error: unknown anchor %q", utils.Emoji, valEv.Value)
				}
				if target.Kind != yamlLib.SequenceNode {
					return nil, meta, fmt.Errorf("%s failed to decode the report file. error: tests alias is not a sequence", utils.Emoji)
				}
				meta.hasTests = true
				if !skipTests {
					if len(target.Content) == 0 {
						meta.nonNilEmpty = true
					}
					for _, child := range target.Content {
						if err := ctx.Err(); err != nil {
							return nil, meta, err
						}
						var tc models.TestResult
						if derr := child.Decode(&tc); derr != nil {
							return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, derr)
						}
						if onTest != nil {
							if cbErr := onTest(&tc); cbErr != nil {
								if errors.Is(cbErr, ErrStopIteration) {
									meta.stoppedEarly = true
									return decodeYAMLHead(headMap, meta)
								}
								return nil, meta, cbErr
							}
						}
					}
				}
			default:
				var used int64
				badNode, berr := buildYAMLNode(ctx, sp, valEv, headAnchors, nil, maxItem, &used)
				if berr != nil {
					return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, berr, maxItem)
				}
				var tmp struct {
					Tests []models.TestResult `yaml:"tests"`
				}
				wrapper := &yamlLib.Node{
					Kind:    yamlLib.MappingNode,
					Tag:     "!!map",
					Content: []*yamlLib.Node{keyNode, badNode},
				}
				if derr := wrapper.Decode(&tmp); derr != nil {
					return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, derr)
				}
			}
			continue
		}

		valEv, err := sp.NextEvent()
		if err != nil {
			return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
		}
		valNode, err := buildYAMLNode(ctx, sp, valEv, headAnchors, nil, maxItem, &headUsed)
		if err != nil {
			return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
		}
		headMap.Content = append(headMap.Content, keyNode, valNode)
	}

	if _, err := drainYAMLDocTail(sp); err != nil {
		return nil, meta, mapYAMLReadErr(ctx, cr.lastErr, err, maxItem)
	}
	return decodeYAMLHead(headMap, meta)
}

func decodeYAMLHead(headMap *yamlLib.Node, meta streamMeta) (*models.TestReport, streamMeta, error) {
	var head models.TestReport
	if len(headMap.Content) > 0 {
		if err := headMap.Decode(&head); err != nil {
			return nil, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, err)
		}
	}
	return &head, meta, nil
}

func skipYAMLTestsSequence(ctx context.Context, sp *yamlstream.Parser, rootIndent int, flowSeq bool) error {
	sp.SetMaxScalarBytes(0)
	sp.SetDiscardScalars(rootIndent, flowSeq)
	defer sp.ClearDiscardScalars()

	depth := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ev, err := sp.NextEvent()
		if err != nil {
			return err
		}
		switch ev.Type {
		case yamlstream.SequenceStartEvent, yamlstream.MappingStartEvent:
			depth++
		case yamlstream.SequenceEndEvent:
			if depth == 0 {
				return nil
			}
			depth--
		case yamlstream.MappingEndEvent:
			depth--
		case yamlstream.StreamEndEvent, yamlstream.DocumentEndEvent:
			return fmt.Errorf("unexpected end of YAML stream inside tests sequence")
		}
	}
}

func streamYAMLTestsSequence(
	ctx context.Context,
	sp *yamlstream.Parser,
	headAnchors map[string]*yamlLib.Node,
	maxItem int64,
	meta *streamMeta,
	onTest func(*models.TestResult) error,
) (int, error) {
	count := 0
	for {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		sp.ClearDiscardScalars()
		sp.SetMaxScalarBytes(maxItem)

		ev, err := sp.NextEvent()
		if err != nil {
			return count, err
		}
		if ev.Type == yamlstream.SequenceEndEvent {
			return count, nil
		}

		var tc models.TestResult
		{
			itemStart := ev.StartIndex
			var itemUsed int64
			itemAnchors := make(map[string]*yamlLib.Node)
			itemNode, endIndex, err := buildYAMLNodeWithEnd(ctx, sp, ev, headAnchors, itemAnchors, maxItem, &itemUsed)
			if err != nil {
				return count, err
			}
			span := int64(endIndex - itemStart)
			if span > maxItem {
				return count, fmt.Errorf("%w: exceeds %s per-item limit", ErrItemTooLarge, formatByteSize(maxItem))
			}
			if derr := itemNode.Decode(&tc); derr != nil {
				return count, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, derr)
			}
		}

		count++
		if onTest != nil {
			if err := onTest(&tc); err != nil {
				if errors.Is(err, ErrStopIteration) {
					meta.stoppedEarly = true
					return count, nil
				}
				return count, yamlCallbackError{err: err}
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
	n, _, err := buildYAMLNodeWithEnd(ctx, sp, first, headAnchors, localAnchors, maxBytes, used)
	return n, err
}

func buildYAMLNodeWithEnd(
	ctx context.Context,
	sp *yamlstream.Parser,
	first yamlstream.Event,
	headAnchors map[string]*yamlLib.Node,
	localAnchors map[string]*yamlLib.Node,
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
		if err := chargeBytes(int64(len(first.Value)) + int64(len(first.Tag)) + 8); err != nil {
			return nil, 0, err
		}
		n := scalarEventToNode(first)
		recordAnchor(n, first.Anchor)
		return n, first.EndIndex, nil

	case yamlstream.AliasEvent:
		if err := chargeBytes(int64(len(first.Value)) + 8); err != nil {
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
		if err := chargeBytes(16); err != nil {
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
			child, _, err := buildYAMLNodeWithEnd(ctx, sp, ev, headAnchors, localAnchors, maxBytes, used)
			if err != nil {
				return nil, 0, err
			}
			n.Content = append(n.Content, child)
		}

	case yamlstream.MappingStartEvent:
		if err := chargeBytes(16); err != nil {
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
			ev, err := sp.NextEvent()
			if err != nil {
				return nil, 0, err
			}
			if ev.Type == yamlstream.MappingEndEvent {
				return n, ev.EndIndex, nil
			}
			child, _, err := buildYAMLNodeWithEnd(ctx, sp, ev, headAnchors, localAnchors, maxBytes, used)
			if err != nil {
				return nil, 0, err
			}
			n.Content = append(n.Content, child)
		}

	default:
		return nil, 0, fmt.Errorf("unexpected YAML event %v", first.Type)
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
	tag := ""
	if ev.Tag == "!" {
		tag = "!!str"
	} else if ev.Tag != "" {
		tag = shortYAMLTag(ev.Tag)
		style |= yamlLib.TaggedStyle
	} else if style != 0 {
		tag = "!!str"
	} else if ev.Value == "<<" {
		tag = "!!merge"
	} else if isYAMLNull(ev.Value) {
		tag = "!!null"
	}
	return &yamlLib.Node{
		Kind:   yamlLib.ScalarNode,
		Style:  style,
		Tag:    tag,
		Value:  ev.Value,
		Line:   ev.Line,
		Column: ev.Column,
	}
}

func shortYAMLTag(tag string) string {
	if len(tag) >= len(yamlLongTagPrefix) && tag[:len(yamlLongTagPrefix)] == yamlLongTagPrefix {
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
	if errors.Is(err, yamlstream.ErrScalarTooLarge) {
		return fmt.Errorf("%w: exceeds %s per-item limit", ErrItemTooLarge, formatByteSize(maxItem))
	}
	if errors.Is(err, ErrItemTooLarge) {
		return err
	}
	if readErr != nil {
		if errors.Is(readErr, safeyaml.ErrSizeChanged) || safeyaml.IsRefused(readErr) || errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
			return readErr
		}
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	return fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, err)
}

func drainYAMLDocTail(sp *yamlstream.Parser) (bool, error) {
	ev, err := sp.NextEvent()
	if err != nil {
		return false, err
	}
	if ev.Type == yamlstream.DocumentEndEvent {
		ev, err = sp.NextEvent()
		if err != nil {
			return false, err
		}
	}
	return ev.Type == yamlstream.StreamEndEvent, nil
}
