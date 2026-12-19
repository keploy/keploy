package yamlstream

import (
	"errors"
	"fmt"
	"io"
	"strconv"
)

// ErrScalarTooLarge is returned when a scalar exceeds the active
// SetMaxScalarBytes bound during non-discarding streaming.
var ErrScalarTooLarge = errors.New("yaml scalar exceeds max size")

// EventType mirrors libyaml event kinds exposed to streaming consumers.
type EventType int

const (
	NoEvent EventType = iota
	StreamStartEvent
	StreamEndEvent
	DocumentStartEvent
	DocumentEndEvent
	AliasEvent
	ScalarEvent
	SequenceStartEvent
	SequenceEndEvent
	MappingStartEvent
	MappingEndEvent
)

// ScalarStyle mirrors libyaml scalar styles.
type ScalarStyle int

const (
	AnyScalarStyle ScalarStyle = iota
	PlainScalarStyle
	SingleQuotedScalarStyle
	DoubleQuotedScalarStyle
	LiteralScalarStyle
	FoldedScalarStyle
)

// Event is a single pull-parsed YAML event with byte offsets and line/column marks.
type Event struct {
	Type        EventType
	Anchor      string
	Tag         string
	Value       string
	ScalarStyle ScalarStyle
	FlowStyle   bool
	StartIndex  int
	EndIndex    int
	Line        int
	Column      int
}

// Parser wraps keploy/yaml's libyaml streaming pull-event parser so callers
// can stream top-level sequence elements in O(1) memory with exact yaml.v3
// grammar fidelity.
type Parser struct {
	p yaml_parser_t
}

// NewParser initializes a streaming pull-event YAML parser over r.
func NewParser(r io.Reader) *Parser {
	sp := &Parser{}
	if !yaml_parser_initialize(&sp.p) {
		panic("failed to initialize YAML streaming parser")
	}
	yaml_parser_set_input_reader(&sp.p, r)
	return sp
}

// Close releases parser buffers.
func (sp *Parser) Close() {
	yaml_parser_delete(&sp.p)
}

// SetDiscardScalars enables zero-buffering scalar skipping for tokens inside
// the sequence whose SequenceStartEvent was just consumed. The scanner
// automatically disarms scalar discarding as soon as the sequence closes
// (either on the matching flow ']' or on the first non-entry block token at
// column <= rootIndent) so lookahead never discards following root keys.
func (sp *Parser) SetDiscardScalars(rootIndent int, flowSeq bool) {
	p := &sp.p
	if flowSeq {
		// Note: parserc.go leaves yaml_FLOW_SEQUENCE_START_TOKEN at
		// p.tokens[p.tokens_head] when returning SequenceStartEvent, so start
		// flowDepth at 0 (or 1 if it was already consumed).
		flowDepth := 0
		seenStart := false
		for i := p.tokens_head; i < len(p.tokens); i++ {
			switch p.tokens[i].typ {
			case yaml_FLOW_SEQUENCE_START_TOKEN, yaml_FLOW_MAPPING_START_TOKEN:
				seenStart = true
				flowDepth++
			case yaml_FLOW_SEQUENCE_END_TOKEN, yaml_FLOW_MAPPING_END_TOKEN:
				if !seenStart {
					seenStart = true
					flowDepth = 1
				}
				flowDepth--
				if flowDepth == 0 {
					// Already closed in lookahead queue.
					return
				}
			}
		}
		if !seenStart {
			flowDepth = 1
		}
		target := p.flow_level - flowDepth
		if target < 0 {
			target = 0
		}
		p.discard_scalars = true
		p.discard_is_flow = true
		p.discard_flow_target = target
		p.discard_root_indent = rootIndent
		return
	}

	// Block sequence: check whether lookahead has already moved past it.
	qFlow := 0
	for i := p.tokens_head; i < len(p.tokens); i++ {
		tok := p.tokens[i]
		switch tok.typ {
		case yaml_FLOW_SEQUENCE_START_TOKEN, yaml_FLOW_MAPPING_START_TOKEN:
			qFlow++
		case yaml_FLOW_SEQUENCE_END_TOKEN, yaml_FLOW_MAPPING_END_TOKEN:
			if qFlow > 0 {
				qFlow--
			}
		case yaml_STREAM_END_TOKEN, yaml_DOCUMENT_START_TOKEN, yaml_DOCUMENT_END_TOKEN:
			return
		case yaml_BLOCK_ENTRY_TOKEN, yaml_BLOCK_SEQUENCE_START_TOKEN, yaml_BLOCK_END_TOKEN:
			// Still part of block structure.
		default:
			if qFlow == 0 && tok.start_mark.column <= rootIndent {
				return
			}
		}
	}
	p.discard_scalars = true
	p.discard_is_flow = false
	p.discard_flow_target = 0
	p.discard_root_indent = rootIndent
}

// ClearDiscardScalars disables scalar discarding.
func (sp *Parser) ClearDiscardScalars() {
	sp.p.discard_scalars = false
	sp.p.discard_is_flow = false
	sp.p.discard_flow_target = 0
	sp.p.discard_root_indent = 0
}

// SetMaxScalarBytes bounds the size of any single buffered scalar when not
// discarding. Passing <= 0 disables the bound.
func (sp *Parser) SetMaxScalarBytes(maxBytes int64) {
	sp.p.max_scalar_bytes = maxBytes
}

// NextEvent pulls the next YAML event from the stream.
func (sp *Parser) NextEvent() (Event, error) {
	var raw yaml_event_t
	if !yaml_parser_parse(&sp.p, &raw) || sp.p.error != yaml_NO_ERROR {
		if sp.p.scalar_limit_exceeded {
			return Event{}, ErrScalarTooLarge
		}
		return Event{}, sp.formatError()
	}
	ev := Event{
		StartIndex: raw.start_mark.index,
		EndIndex:   raw.end_mark.index,
		Line:       raw.start_mark.line + 1,
		Column:     raw.start_mark.column + 1,
	}
	if len(raw.anchor) > 0 {
		ev.Anchor = string(raw.anchor)
	}
	if len(raw.tag) > 0 {
		ev.Tag = string(raw.tag)
	}
	if len(raw.value) > 0 {
		ev.Value = string(raw.value)
	}
	switch raw.typ {
	case yaml_STREAM_START_EVENT:
		ev.Type = StreamStartEvent
	case yaml_STREAM_END_EVENT:
		ev.Type = StreamEndEvent
	case yaml_DOCUMENT_START_EVENT:
		ev.Type = DocumentStartEvent
	case yaml_DOCUMENT_END_EVENT:
		ev.Type = DocumentEndEvent
	case yaml_ALIAS_EVENT:
		ev.Type = AliasEvent
	case yaml_SCALAR_EVENT:
		ev.Type = ScalarEvent
		switch raw.scalar_style() {
		case yaml_PLAIN_SCALAR_STYLE:
			ev.ScalarStyle = PlainScalarStyle
		case yaml_SINGLE_QUOTED_SCALAR_STYLE:
			ev.ScalarStyle = SingleQuotedScalarStyle
		case yaml_DOUBLE_QUOTED_SCALAR_STYLE:
			ev.ScalarStyle = DoubleQuotedScalarStyle
		case yaml_LITERAL_SCALAR_STYLE:
			ev.ScalarStyle = LiteralScalarStyle
		case yaml_FOLDED_SCALAR_STYLE:
			ev.ScalarStyle = FoldedScalarStyle
		}
	case yaml_SEQUENCE_START_EVENT:
		ev.Type = SequenceStartEvent
		ev.FlowStyle = raw.sequence_style()&yaml_FLOW_SEQUENCE_STYLE != 0
	case yaml_SEQUENCE_END_EVENT:
		ev.Type = SequenceEndEvent
	case yaml_MAPPING_START_EVENT:
		ev.Type = MappingStartEvent
		ev.FlowStyle = raw.mapping_style()&yaml_FLOW_MAPPING_STYLE != 0
	case yaml_MAPPING_END_EVENT:
		ev.Type = MappingEndEvent
	default:
		ev.Type = NoEvent
	}
	yaml_event_delete(&raw)
	return ev, nil
}

func (sp *Parser) formatError() error {
	var where string
	var line int
	if sp.p.context_mark.line != 0 {
		line = sp.p.context_mark.line
		if sp.p.error == yaml_SCANNER_ERROR {
			line++
		}
	} else if sp.p.problem_mark.line != 0 {
		line = sp.p.problem_mark.line
		if sp.p.error == yaml_SCANNER_ERROR {
			line++
		}
	}
	if line != 0 {
		where = "line " + strconv.Itoa(line) + ": "
	}
	msg := sp.p.problem
	if msg == "" {
		msg = "unknown problem parsing YAML content"
	}
	return fmt.Errorf("yaml: %s%s", where, msg)
}
