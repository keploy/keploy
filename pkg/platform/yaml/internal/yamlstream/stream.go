package yamlstream

import (
	"errors"
	"fmt"
	"io"
	"strconv"
)

// ErrScalarTooLarge is returned when a scalar exceeds the active
// SetMaxScalarBytes bound.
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

// RawEvent is a zero-string-copy pull-parsed YAML event exposing the raw byte
// slices produced by the scanner. Callers that only inspect keys/numbers or
// selectively materialize strings avoid per-token string allocations.
type RawEvent struct {
	Type        EventType
	Anchor      []byte
	Tag         []byte
	Value       []byte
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

// NewParserBytes initializes a streaming pull-event YAML parser over data.
func NewParserBytes(data []byte) *Parser {
	sp := &Parser{}
	yaml_parser_reset_bytes(&sp.p, data)
	return sp
}

// ResetBytes resets sp to parse data from the beginning, reusing internal
// parser buffers without reallocating them on every document.
func (sp *Parser) ResetBytes(data []byte) {
	yaml_parser_reset_bytes(&sp.p, data)
}

// ReleaseInput clears the parser's reference to its last input slice so a
// pooled parser never pins a caller's document buffer or oversized scratch
// buffers.
func (sp *Parser) ReleaseInput() {
	sp.p.input_bytes = nil
	sp.p.input_pos = 0
	sp.p.input_reader = nil
	if cap(sp.p.tokens) > 256 {
		sp.p.tokens = nil
	} else if cap(sp.p.tokens) > 0 {
		clear(sp.p.tokens[:cap(sp.p.tokens)])
		sp.p.tokens = sp.p.tokens[:0]
	}
	sp.p.tokens_head = 0
	if cap(sp.p.raw_buffer) > 64<<10 {
		sp.p.raw_buffer = nil
	} else {
		sp.p.raw_buffer = sp.p.raw_buffer[:0]
	}
	if cap(sp.p.buffer) > 64<<10 {
		sp.p.buffer = nil
	} else {
		sp.p.buffer = sp.p.buffer[:0]
	}
	sp.p.comments = nil
	sp.p.head_comment = nil
	sp.p.line_comment = nil
	sp.p.foot_comment = nil
	sp.p.tail_comment = nil
	sp.p.stem_comment = nil
	sp.p.tag_directives = nil
	sp.p.simple_keys_by_tok = nil
}

// Close releases parser buffers.
func (sp *Parser) Close() {
	yaml_parser_delete(&sp.p)
}

// SetMaxScalarBytes bounds the size of any single buffered scalar (including
// whitespace and line-break buffers). Passing <= 0 disables the bound.
func (sp *Parser) SetMaxScalarBytes(maxBytes int64) {
	sp.p.max_scalar_bytes = maxBytes
}

// NextEventRaw pulls the next YAML event into out without converting its byte
// slices into strings.
func (sp *Parser) NextEventRaw(out *RawEvent) error {
	var raw yaml_event_t
	if !yaml_parser_parse(&sp.p, &raw) || sp.p.error != yaml_NO_ERROR {
		if sp.p.scalar_limit_exceeded {
			return ErrScalarTooLarge
		}
		return sp.formatError()
	}
	*out = RawEvent{
		Anchor:     raw.anchor,
		Tag:        raw.tag,
		Value:      raw.value,
		StartIndex: raw.start_mark.index,
		EndIndex:   raw.end_mark.index,
		Line:       raw.start_mark.line + 1,
		Column:     raw.start_mark.column + 1,
	}
	switch raw.typ {
	case yaml_STREAM_START_EVENT:
		out.Type = StreamStartEvent
	case yaml_STREAM_END_EVENT:
		out.Type = StreamEndEvent
	case yaml_DOCUMENT_START_EVENT:
		out.Type = DocumentStartEvent
	case yaml_DOCUMENT_END_EVENT:
		out.Type = DocumentEndEvent
	case yaml_ALIAS_EVENT:
		out.Type = AliasEvent
		// libyaml stores the alias target name in raw.anchor, not raw.value.
		out.Value = raw.anchor
	case yaml_SCALAR_EVENT:
		out.Type = ScalarEvent
		switch raw.scalar_style() {
		case yaml_PLAIN_SCALAR_STYLE:
			out.ScalarStyle = PlainScalarStyle
		case yaml_SINGLE_QUOTED_SCALAR_STYLE:
			out.ScalarStyle = SingleQuotedScalarStyle
		case yaml_DOUBLE_QUOTED_SCALAR_STYLE:
			out.ScalarStyle = DoubleQuotedScalarStyle
		case yaml_LITERAL_SCALAR_STYLE:
			out.ScalarStyle = LiteralScalarStyle
		case yaml_FOLDED_SCALAR_STYLE:
			out.ScalarStyle = FoldedScalarStyle
		}
	case yaml_SEQUENCE_START_EVENT:
		out.Type = SequenceStartEvent
		out.FlowStyle = raw.sequence_style()&yaml_FLOW_SEQUENCE_STYLE != 0
	case yaml_SEQUENCE_END_EVENT:
		out.Type = SequenceEndEvent
	case yaml_MAPPING_START_EVENT:
		out.Type = MappingStartEvent
		out.FlowStyle = raw.mapping_style()&yaml_FLOW_MAPPING_STYLE != 0
	case yaml_MAPPING_END_EVENT:
		out.Type = MappingEndEvent
	default:
		out.Type = NoEvent
	}
	yaml_event_delete(&raw)
	return nil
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
		// libyaml stores the alias target name in raw.anchor, not raw.value.
		ev.Value = ev.Anchor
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
